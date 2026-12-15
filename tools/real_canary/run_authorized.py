"""Single authorized 3-call recording run. Do not rerun against the same budget."""
import importlib.util,json,os,time,uuid,http.client
from pathlib import Path
import sys
sys.path.insert(0,str(Path(__file__).resolve().parents[1]/"sse_capture"))
import capture
ROOT=Path(__file__).resolve().parents[2]
spec=importlib.util.spec_from_file_location('helper',ROOT.parent/'tests/prefix-canary-20261210/run.py');h=importlib.util.module_from_spec(spec);spec.loader.exec_module(h)
tag='ssecapture_'+uuid.uuid4().hex[:8];out=ROOT/'output/real-canary/e452b91f0dac45dea5f22a8216d535c0'
with (out/'execution.lock').open('x') as lock:lock.write(tag)
fixtures=json.loads((out/'requests.json').read_text())
(out/'client').mkdir();h.DB=tag;h.REDIS=tag+'-redis';h.pg_user=h.docker('exec',h.PG,'printenv','POSTGRES_USER')
created=[];made=False;report={'model':'deepseek-v4-flash','call_limit':24,'output_token_limit_each':128,'budget_cny':1,'status':'starting'}
try:
 source=json.loads(h.docker('inspect','sub2api-dev'))[0];env=dict(os.environ)
 for item in source['Config']['Env']:
  k,_,v=item.partition('=');env[k]=v
 db=h.docker('exec',h.PG,'printenv','POSTGRES_DB')
 cred=json.loads(h.sql("SELECT credentials FROM accounts WHERE id=2 AND platform='deepseek' AND type='apikey' AND status='active'",db))
 assert cred['base_url'].startswith('https://api.deepseek.com') and cred.get('api_key')
 h.sql('CREATE DATABASE "'+tag+'"','postgres');made=True
 dump=h.docker('exec',h.PG,'pg_dump','-U',h.pg_user,'-d',db,'--no-owner','--no-privileges');h.docker('exec','-i',h.PG,'psql','-v','ON_ERROR_STOP=1','-U',h.pg_user,'-d',tag,stdin=dump);del dump
 h.sql("UPDATE accounts SET schedulable=false,credentials='{}'::jsonb")
 proxy=tag+'-proxy';access='capture-'+uuid.uuid4().hex
 fixture=json.dumps({'base_url':'http://'+proxy+':18991','api_key':access})
 h.sql(f"UPDATE accounts SET credentials='{fixture}'::jsonb,extra='{{}}'::jsonb,schedulable=true,concurrency=1,proxy_id=NULL WHERE id=2")
 group=int(h.sql('SELECT group_id FROM account_groups WHERE account_id=2 ORDER BY group_id LIMIT 1'));uid=int(h.sql("SELECT id FROM users WHERE status='active' AND deleted_at IS NULL ORDER BY id LIMIT 1"))
 key='sk-capture-'+uuid.uuid4().hex;kid=int(h.sql(f"INSERT INTO api_keys(user_id,key,name,group_id,status) VALUES({uid},'{key}','sse-isolated',{group},'active') RETURNING id"));h.sql(f'UPDATE users SET balance=100 WHERE id={uid}')
 h.docker('run','-d','--name',h.REDIS,'--network',h.NETWORK,'redis:8-alpine');created.append(h.REDIS)
 penv=dict(os.environ,SSE_UPSTREAM_KEY=cred['api_key'],SSE_CAPTURE_TOKEN=access,SSE_MODEL=report['model'])
 h.docker('run','-d','--name',proxy,'--network',h.NETWORK,'-e','SSE_UPSTREAM_KEY','-e','SSE_CAPTURE_TOKEN','-v',str(ROOT/'tools/sse_capture')+':/code:ro','-v',str(ROOT/'tools/real_canary/egress.py')+':/egress.py:ro','-v',str(out)+':/out','python:3.11-slim-bookworm','python','/egress.py',env=penv);created.append(proxy)
 env.update(DATABASE_DBNAME=tag,DATABASE_HOST=h.PG,REDIS_HOST=h.REDIS,REDIS_PASSWORD='',REDIS_USERNAME='',REDIS_DB='0',AUTO_SETUP='false',SKIP_SETUP='true',HTTP_PROXY='',HTTPS_PROXY='',ALL_PROXY='',NO_PROXY='*',GATEWAY_MAX_ACCOUNT_SWITCHES='0')
 app=tag+'-app';args=['run','-d','--name',app,'--network',h.NETWORK,'-p','127.0.0.1:18290:8080']
 for k in sorted({x.partition('=')[0] for x in source['Config']['Env']}|{'SKIP_SETUP','GATEWAY_MAX_ACCOUNT_SWITCHES'}):args+=['-e',k]
 h.docker(*(args+['deploy-sub2api:latest']),env=env);created.append(app);h.health(18290)
 report['cases']=[]
 report['image_id']=source['Image']
 for fixture in fixtures:
  name=f"f{fixture['family']}-r{fixture['repeat']}";body=fixture['body']
  assert body['max_tokens']==128 and len(json.dumps(body,separators=(',',':')).encode())<8000
  conn=http.client.HTTPConnection('127.0.0.1',18290,timeout=25)
  started=time.monotonic()
  try:
   conn.request('POST','/v1/chat/completions',json.dumps(body),{'Authorization':'Bearer '+key,'Content-Type':'application/json'})
   response=conn.getresponse();header_ms=(time.monotonic()-started)*1000
   path=out/'client'/(name+'.sse');meta=capture.consume(response,path)
  finally:conn.close()
  observed=capture.inspect(path)
  # Match first nonempty text event to the read chunk that completed its SSE frame.
  data=path.read_bytes();cursor=0;first=None
  for frame in data.split(b'\n\n'):
   cursor+=len(frame)+2
   if frame.startswith(b'data: {'):
    event=json.loads(frame[6:])
    if any(x.get('delta',{}).get('content') for x in event.get('choices',[])):
     chunk=next((c for c in meta['read_chunks'] if c['offset']+c['size']>=cursor),None)
     if chunk:first=header_ms+chunk['elapsed_ms']
     break
  row={'case':name,'family':fixture['family'],'repeat':fixture['repeat'],'phase':fixture['phase'],'meta_status':meta['status'],'http_status':meta['http_status'],'first_text_ms':first,'total_ms':(time.monotonic()-started)*1000,'inspection':observed}
  report['cases'].append(row);(out/'progress.json').write_text(json.dumps(report,indent=2))
  print(json.dumps({'case':name,'status':meta['http_status'],'done':observed['done'],'ttft_ms':first}),flush=True)
  if meta['status']!='complete' or meta['http_status']!=200 or not observed['done'] or not observed['usage'] or first is None:raise RuntimeError('capture_incomplete_stop')
  u=observed['usage'][-1]
  if u['completion_tokens']>128 or u['prompt_tokens']>8000:raise RuntimeError('unexpected_token_budget_stop')
  time.sleep(1)
 time.sleep(2)
 report['usage_db']=json.loads(h.sql(f"SELECT coalesce(json_agg(t),'[]') FROM (SELECT model,input_tokens,output_tokens,cache_read_tokens,actual_cost FROM usage_logs WHERE api_key_id={kid})t"))
 report['status']='completed'
except Exception as exc:
 report.update(status='stopped',error_type=type(exc).__name__);print('Stopped: '+type(exc).__name__,flush=True)
finally:
 cleanup={}
 for name in reversed(created):
  try:h.docker('rm','-f',name);cleanup[name]='removed'
  except Exception:cleanup[name]='failed'
 if made:
  try:h.sql('DROP DATABASE "'+tag+'" WITH (FORCE)','postgres');cleanup['database']='removed'
  except Exception:cleanup['database']='failed'
 report['cleanup']=cleanup;(out/'report.json').write_text(json.dumps(report,indent=2),encoding='utf-8');print(str(out),flush=True)
if report['status']!='completed' or any(v!='removed' for v in cleanup.values()):raise SystemExit(1)
