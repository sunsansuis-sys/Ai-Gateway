import importlib.util,json,os,uuid,time,concurrent.futures,statistics
from pathlib import Path
import argparse,subprocess
from sustained import run as run_sustained
parser=argparse.ArgumentParser()
parser.add_argument("--sustained-seconds",type=int,default=0)
parser.add_argument("--recovery-seconds",type=int,default=0)
parser.add_argument("--smoke-max-workers",type=int,choices=(8,16),default=16)
parser.add_argument("--diagnose",action="store_true")
parser.add_argument("--arrival-rate",type=int,default=0)
parser.add_argument("--accounts",type=int,choices=(1,2),default=1)
parser.add_argument("--scenario",choices=("normal","failover","unequal","timeout","cut","recover"),default="normal")
opts=parser.parse_args()
if opts.scenario!="normal" and opts.accounts!=2:parser.error("scenario requires --accounts 2")
if not 0<=opts.arrival_rate<=100:parser.error("arrival rate must be 0..100")
if not 0 <= opts.recovery_seconds <= 300: parser.error("recovery must be 0..300 seconds")
if not 0 <= opts.sustained_seconds <= 600: parser.error("duration must be 0..600 seconds")
ROOT=Path(__file__).resolve().parents[2]
spec=importlib.util.spec_from_file_location('helpers',ROOT.parent/'tests/prefix-canary-20261210/run.py');h=importlib.util.module_from_spec(spec);spec.loader.exec_module(h)
tag='loadqa_'+uuid.uuid4().hex[:8];out=ROOT.parent/'tests'/tag;out.mkdir()
h.HERE=out;h.DB=tag;h.REDIS=tag+'-redis';h.APPS={'on':(tag+'-app',18290)};h.MODEL='gpt-4o-mini';h.pg_user=h.docker('exec',h.PG,'printenv','POSTGRES_USER')
import gateway_probe
gateway_probe.APPS=h.APPS;gateway_probe.MODEL=h.MODEL;gateway_probe.RUN=h.RUN;h.probe=gateway_probe.probe
created=[];made=False;results={'status':'starting'}
try:
 source=json.loads(h.docker('inspect','sub2api-dev'))[0];env=dict(os.environ)
 for item in source['Config']['Env']:
  k,_,v=item.partition('=');env[k]=v
 print('source-ready',flush=True)
 db=h.docker('exec',h.PG,'printenv','POSTGRES_DB')
 h.sql('CREATE DATABASE "'+tag+'"','postgres');made=True
 dump=h.docker('exec',h.PG,'pg_dump','-U',h.pg_user,'-d',db,'--no-owner','--no-privileges')
 h.docker('exec','-i',h.PG,'psql','-v','ON_ERROR_STOP=1','-U',h.pg_user,'-d',tag,stdin=dump)
 del dump
 # Only the disposable clone is modified. Remove all upstream credentials there.
 h.sql("UPDATE accounts SET schedulable=false,credentials='{}'::jsonb")
 print('clone-ready',flush=True)
 aid=int(h.sql("SELECT id FROM accounts WHERE platform='openai' AND type='apikey' AND deleted_at IS NULL ORDER BY id LIMIT 1"))
 aids=[aid]
 if opts.accounts==2:
  aids=[int(x) for x in h.sql("SELECT id FROM accounts WHERE platform='openai' AND type='apikey' AND deleted_at IS NULL ORDER BY id LIMIT 2").splitlines()]
  assert len(aids)==2
 group=int(h.sql(f'SELECT group_id FROM account_groups WHERE account_id={aid} LIMIT 1'))
 uid=int(h.sql("SELECT id FROM users WHERE status='active' AND deleted_at IS NULL ORDER BY id LIMIT 1"))
 print('fixtures-ready',flush=True)
 mock=tag+'-mock';creds=json.dumps({'base_url':'http://'+mock+':18990','api_key':'local-only'})
 h.sql(f"UPDATE accounts SET credentials='{creds}'::jsonb,status='active',schedulable=true,concurrency=8,proxy_id=NULL WHERE id={aid}")
 for account in aids:
  h.sql(f"UPDATE accounts SET credentials='{creds}'::jsonb,extra='{{}}'::jsonb,status='active',schedulable=true,concurrency=8,priority=50,load_factor=NULL,rate_multiplier=1,proxy_id=NULL,expires_at=NULL,rate_limit_reset_at=NULL,overload_until=NULL,temp_unschedulable_until=NULL,last_used_at=NULL WHERE id={account}")
  h.sql(f"INSERT INTO account_groups(account_id,group_id) VALUES({account},{group}) ON CONFLICT DO NOTHING")
 if opts.scenario!='normal':
  for index,account in enumerate(aids):
   local_key={'failover':'local-fail','timeout':'local-timeout','cut':'local-cut','recover':'local-recover'}.get(opts.scenario,'local-a') if index==0 else 'local-b'
   capacity=1 if opts.scenario=='unequal' and index==0 else 8
   priority=0 if opts.scenario in ('failover','timeout','cut','recover') and index==0 else 50
   fixture=json.dumps({'base_url':'http://'+mock+':18990','api_key':local_key})
   h.sql(f"UPDATE accounts SET credentials='{fixture}'::jsonb,concurrency={capacity},priority={priority} WHERE id={account}")
 results['scenario']=opts.scenario
 results['test_accounts']=aids
 h.sql(f"UPDATE users SET balance=100,concurrency=32 WHERE id={uid}")
 key='sk-local-'+uuid.uuid4().hex
 kid=int(h.sql(f"INSERT INTO api_keys(user_id,key,name,group_id,status) VALUES({uid},'{key}','isolated-load',{group},'active') RETURNING id"))
 for name,image,args in [(h.REDIS,'redis:8-alpine',[]),(mock,'python:3.11-slim-bookworm',['python','/mock.py'])]:
  cmd=['run','-d','--name',name,'--network',h.NETWORK]
  if name==mock:cmd+=['-e','MOCK_BIND=0.0.0.0','-e','MOCK_DELAY='+('0.15' if opts.diagnose or opts.scenario=='unequal' else '0.01'),'-v',str(ROOT/'tools/performance/mock_upstream.py')+':/mock.py:ro']
  h.docker(*(cmd+[image]+args));created.append(name)
 env.update(DATABASE_DBNAME=tag,DATABASE_HOST=h.PG,REDIS_HOST=h.REDIS,REDIS_PASSWORD='',REDIS_USERNAME='',REDIS_DB='0',AUTO_SETUP='false',SKIP_SETUP='true',HTTP_PROXY='',HTTPS_PROXY='',ALL_PROXY='',NO_PROXY='*',GATEWAY_ACCOUNT_AIMD_ENABLED='false',GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING='true')
 env.setdefault('GATEWAY_MAX_ACCOUNT_SWITCHES','2')
 if opts.scenario in ('failover','timeout','cut','recover'):env['GATEWAY_MAX_ACCOUNT_SWITCHES']='2'
 if opts.scenario=='timeout':env.update(GATEWAY_RESPONSE_HEADER_TIMEOUT='1',GATEWAY_OPENAI_RESPONSE_HEADER_TIMEOUT='1')
 args=['run','-d','--name',h.APPS['on'][0],'--network',h.NETWORK,'-p','127.0.0.1:18290:8080']
 names={x.partition('=')[0] for x in source['Config']['Env']}|{'SKIP_SETUP','GATEWAY_ACCOUNT_AIMD_ENABLED','GATEWAY_MAX_ACCOUNT_SWITCHES'} | ({'GATEWAY_RESPONSE_HEADER_TIMEOUT','GATEWAY_OPENAI_RESPONSE_HEADER_TIMEOUT'} if opts.scenario=='timeout' else set())
 for k in sorted(names):args+=['-e',k]
 print('services-ready',flush=True)
 h.docker(*(args+['deploy-sub2api:latest']),env=env);created.append(h.APPS['on'][0]);h.health(18290)
 denied=h.probe('on',0,0,'invalid-local-key');assert denied['http_status'] in (401,403)
 rows=[];stages=[]
 plan=[(1,12)] if opts.scenario in ('timeout','cut','recover') else [(1,1),(1,24),(4,48),(8,64),(16,64)]
 if opts.scenario=='recover':plan=[(1,1),(1,20)]
 for concurrency,count in plan:
  if concurrency>opts.smoke_max_workers:continue
  start=time.perf_counter()
  with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
   batch=list(pool.map(lambda i:h.probe('on',i+len(rows) if opts.scenario=='recover' else 0,i,key),range(count)))
  rows+=batch
  stage={'concurrency':concurrency,'requests':count,'seconds':time.perf_counter()-start,'errors':sum(r['error'] is not None for r in batch)};stages.append(stage)
  (out/'requests.json').write_text(json.dumps(rows,indent=2));print(json.dumps(stage),flush=True)
  if opts.scenario=='recover' and len(rows)==1:
   h.docker('exec',mock,'touch','/tmp/recovered');results['recovery_trigger']='mock starts returning healthy responses; gateway unchanged'
  if stage['errors'] and not opts.diagnose and opts.scenario!='cut':raise RuntimeError('request_failed')
 if opts.arrival_rate:
  from arrival_load import run as arrival_run
  batch,summary=arrival_run(lambda i:h.probe('on',i,i,key),out,rate=opts.arrival_rate,duration=30)
  rows+=batch;results['arrival']=summary
  print(json.dumps(summary),flush=True)
 if opts.sustained_seconds:
  def sample():
   name=h.APPS['on'][0]
   proc=subprocess.run(['docker','stats','--no-stream','--format','{{json .}}',name],capture_output=True,text=True,timeout=15,check=True)
   raw=json.loads(proc.stdout)
   metrics={k:raw[k] for k in ('CPUPerc','MemUsage','MemPerc','PIDs','NetIO','BlockIO')}
   proc=subprocess.run(['docker','exec',name,'sh','-c',"awk 'FNR>1 {n[$4]++} END {for(s in n) print s,n[s]}' /proc/net/tcp /proc/net/tcp6"],capture_output=True,text=True,timeout=15,check=True)
   metrics['tcp_states']={line.split()[0]:int(line.split()[1]) for line in proc.stdout.splitlines()}
   proc=subprocess.run(['docker','exec',name,'sh','-c',"cat /proc/net/tcp /proc/net/tcp6"],capture_output=True,text=True,timeout=15,check=True)
   from collections import Counter
   destinations=Counter()
   for line in proc.stdout.splitlines():
    cols=line.split()
    if len(cols)<4 or cols[0]=='sl':continue
    try:port=int(cols[2].split(':')[-1],16)
    except ValueError:continue
    role={5432:'postgres',6379:'redis',18990:'mock_upstream'}.get(port,'other_or_inbound')
    destinations[role+'/'+cols[3]]+=1
   metrics['connections_by_remote_port_state']=dict(destinations)
   return metrics
  batch,summary=run_sustained(lambda i:h.probe('on',i+len(rows) if opts.scenario=='recover' else 0,i,key),sample,out,duration=opts.sustained_seconds,max_requests=20000,cooldown=opts.recovery_seconds)
  rows+=batch;results['sustained']=summary
  if summary['errors']:raise RuntimeError('sustained_requests_failed')
  print(json.dumps(summary),flush=True)
 time.sleep(3)
 usage=json.loads(h.sql(f"SELECT coalesce(json_agg(t),'[]') FROM (SELECT request_id,account_id,input_tokens,output_tokens,actual_cost FROM usage_logs WHERE api_key_id={kid})t"))
 balance=h.sql(f'SELECT balance FROM users WHERE id={uid}')
 results.update(status='completed',stages=stages,usage=usage,balance=balance,auth_denied=denied['http_status'],expected_account=aid)
 if opts.scenario=='cut':
  results['partial_stream_usage']=usage
  results['partial_stream_observed']=all(r['error'] is not None and r['client_text_ttft_ms'] is not None for r in rows)
 else:
  assert len({r['request_id'] for r in usage})==len(usage)==sum(r['error'] is None for r in rows) and all(r['account_id'] in aids and r['input_tokens']==20 and r['output_tokens']==1 for r in usage)
 from decimal import Decimal
 assert Decimal('100')-Decimal(balance)==sum(Decimal(str(r['actual_cost'])) for r in usage)
 results['billing_verified']=True
 results['account_runtime_state']=h.sql('SELECT json_agg(t) FROM (SELECT id,status,schedulable,overload_until,temp_unschedulable_until FROM accounts WHERE id IN ('+','.join(map(str,aids))+'))t')
except Exception as e:
 results.update(status='failed',error_type=type(e).__name__);print('Failed: '+type(e).__name__,flush=True)
finally:
 if 'mock' in locals() and mock in created:
  try:
   captured=subprocess.run(['docker','logs',mock],capture_output=True,text=True,timeout=15)
   counters=[json.loads(line) for line in captured.stdout.splitlines() if line.startswith('{')]
   (out/'mock-counters.json').write_text(json.dumps(counters[-1] if counters else {},indent=2))
  except Exception:results['mock_capture_failed']=True
 if h.APPS['on'][0] in created:
  try:
   import re
   captured=subprocess.run(['docker','logs',h.APPS['on'][0]],capture_output=True,text=True,encoding='utf-8',errors='replace',timeout=15)
   events=[]
   for line in (captured.stdout+'\n'+captured.stderr).splitlines():
    event=next((e for e in ('openai.account_wait_queue_full','openai_chat_completions.attempt_timing') if e in line),None)
    if not event:continue
    pos=line.find('{')
    try:obj=json.loads(line[pos:])
    except ValueError:continue
    allow=('request_id','client_request_id','account_id','max_waiting','account_slot_wait_ms','http_connection_wait_ms','outcome')
    events.append({'event':event,**{k:obj[k] for k in allow if k in obj}})
   (out/'admission-events.json').write_text(json.dumps(events,indent=2))
  except Exception:results['diagnostic_capture_failed']=True
 (out/'results.json').write_text(json.dumps(results,indent=2))
 cleanup={}
 for name in reversed(created):
  try:h.docker('rm','-f',name);cleanup[name]='removed'
  except Exception:cleanup[name]='failed'
 if made:
  try:h.sql('DROP DATABASE "'+tag+'" WITH (FORCE)','postgres');cleanup['database']='removed'
  except Exception:cleanup['database']='failed'
 (out/'cleanup.json').write_text(json.dumps(cleanup,indent=2));print(str(out),flush=True)

if results.get('status') != 'completed' or not results.get('billing_verified') or any(v != 'removed' for v in cleanup.values()):
 raise SystemExit(1)
