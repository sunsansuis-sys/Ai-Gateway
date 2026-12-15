"""Bounded synthetic SSE recorder. Real calls require an explicit CLI flag."""
import hmac
import argparse,hashlib,http.client,json,os,socket,threading,time,uuid
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

CASES={
 'text':[{'role':'user','content':'Reply with exactly: SSE sample OK'}],
 'unicode':[{'role':'user','content':'Return a short JSON object containing Chinese text, a newline escape and a quoted word. Use only synthetic content.'}],
 'multi_turn':[{'role':'user','content':'Remember the synthetic number 17.'},{'role':'assistant','content':'The synthetic number is 17.'},{'role':'user','content':'Return that number and nothing else.'}],
}
MAX_BYTES=2*1024*1024

def validate(body):
 if not isinstance(body,dict) or body.get('stream') is not True:raise ValueError('stream_required')
 messages=body.get('messages')
 if isinstance(messages,list):messages=[{k:v for k,v in m.items() if not (k=='reasoning_content' and m.get('role')=='assistant' and v in ('',' '))} if isinstance(m,dict) else m for m in messages]
 case=next((k for k,v in CASES.items() if messages==v),None)
 if body.get('thinking',{'type':'disabled'})!={'type':'disabled'}:raise ValueError('thinking_disabled_required')
 if os.environ.get('SSE_MODEL') and body.get('model')!=os.environ['SSE_MODEL']:raise ValueError('model_not_authorized')
 if not case or set(body)-{'model','messages','stream','stream_options','max_tokens','temperature','thinking'}:raise ValueError('synthetic_fixture_required')
 n=body.get('max_tokens');model=body.get('model')
 if type(n) is not int or not 1<=n<=256 or not isinstance(model,str) or not model:raise ValueError('bounded_request_required')
 return case

def consume(response,path,forward=None):
 start=time.monotonic();size=0;parts=[];status='complete';digest=hashlib.sha256()
 try:
  with path.open('xb') as f:
   while True:
    if time.monotonic()-start>60:raise TimeoutError('duration_limit')
    chunk=response.read1(4096)
    if not chunk:break
    size+=len(chunk)
    if size>MAX_BYTES:raise ValueError('byte_limit')
    f.write(chunk);digest.update(chunk);parts.append({'offset':size-len(chunk),'size':len(chunk),'elapsed_ms':round((time.monotonic()-start)*1000,3)})
    if forward:forward(chunk)
 except Exception as exc:status=type(exc).__name__
 meta={'status':status,'http_status':response.status,'bytes':min(size,MAX_BYTES),'sha256':digest.hexdigest(),'read_chunks':parts}
 path.with_suffix('.json').write_text(json.dumps(meta,indent=2),encoding='utf-8')
 return meta

def events(data):
 # SSE framing is independent of TCP/read chunk boundaries.
 data=data.decode('utf-8').replace('\r\n','\n').replace('\r','\n')
 blocks=data.split('\n\n');out=[]
 for block in blocks[:-1]:
  lines=[line[5:].lstrip(' ') for line in block.split('\n') if line.startswith('data:')]
  if lines:out.append('\n'.join(lines))
 return out,blocks[-1]

def inspect(path):
 values,tail=events(path.read_bytes());usage=[];errors=0;invalid=0
 for value in values:
  if value=='[DONE]':continue
  try:
   obj=json.loads(value)
   if isinstance(obj,dict):
    if obj.get('usage') is not None:usage.append(obj['usage'])
    errors+=bool(obj.get('error'))
  except ValueError:invalid+=1
 return {'events':len(values),'done':'[DONE]' in values,'usage':usage,'error_events':errors,'invalid_json_events':invalid,'trailing_incomplete_frame':bool(tail.strip())}

def make_handler(out,target,key,limit,access_token=None):
 lock=threading.Lock();state={'used':0}
 class Handler(BaseHTTPRequestHandler):
  def log_message(self,*args):pass
  def do_POST(self):
   if access_token and not hmac.compare_digest(self.headers.get("Authorization",""),"Bearer "+access_token):self.send_error(401);return
   if self.path not in ('/chat/completions','/v1/chat/completions'):self.send_error(404);return
   try:
    length=int(self.headers.get('Content-Length','0'))
    if not 0<length<=16384:raise ValueError()
    raw=self.rfile.read(length);case=validate(json.loads(raw))
   except Exception:self.send_error(400,'fixture_rejected');return
   with lock:
    if state['used']>=limit:self.send_error(429,'capture_budget_exhausted');return
    state['used']+=1
    with (out/'attempts.jsonl').open('a',encoding='utf-8') as ledger:ledger.write(json.dumps({'number':state['used'],'case':case,'model':json.loads(raw)['model']})+'\n');ledger.flush();os.fsync(ledger.fileno())
   url=urlsplit(target);cls=http.client.HTTPSConnection if url.scheme=='https' else http.client.HTTPConnection
   conn=cls(url.hostname,url.port,timeout=20)
   try:
    conn.request('POST',url.path,raw,{'Authorization':'Bearer '+key,'Content-Type':'application/json','Accept':'text/event-stream'})
    response=conn.getresponse()
    self.send_response(response.status);self.send_header('Content-Type',response.getheader('Content-Type','text/event-stream'));self.end_headers()
    def send(chunk):self.wfile.write(chunk);self.wfile.flush()
    consume(response,out/(case+'-'+uuid.uuid4().hex+'.sse'),send)
   except Exception:
    self.close_connection=True
   finally:conn.close()
 return Handler

def main():
 p=argparse.ArgumentParser();sub=p.add_subparsers(dest='mode',required=True)
 for mode in ('proxy','client'):
  a=sub.add_parser(mode);a.add_argument('--out',type=Path,required=True);a.add_argument('--allow-real-calls',action='store_true')
 proxy=sub.choices['proxy'];proxy.add_argument('--bind',choices=('127.0.0.1','0.0.0.0'),default='127.0.0.1');proxy.add_argument('--port',type=int,default=18991);proxy.add_argument('--max-requests',type=int,default=3)
 client=sub.choices['client'];client.add_argument('--gateway',default='http://127.0.0.1:18080');client.add_argument('--model',required=True);client.add_argument('--case',choices=CASES,default='text')
 check=sub.add_parser('inspect');check.add_argument('file',type=Path)
 compare=sub.add_parser('compare');compare.add_argument('upstream',type=Path);compare.add_argument('client',type=Path)
 args=p.parse_args()
 if args.mode=='inspect':print(json.dumps(inspect(args.file),ensure_ascii=False,indent=2));return
 if args.mode=='compare':
  u,_=events(args.upstream.read_bytes());c,_=events(args.client.read_bytes());print(json.dumps({'same_data_events':u==c,'upstream':inspect(args.upstream),'client':inspect(args.client)},ensure_ascii=False,indent=2));return
 if not args.allow_real_calls:p.error('explicit --allow-real-calls required; credentials stay in environment')
 args.out.mkdir(parents=True,exist_ok=False)
 if args.mode=='proxy':
  if not 1<=args.max_requests<=10:p.error('max-requests must be 1..10')
  key=os.environ.get('SSE_UPSTREAM_KEY')
  if not key:p.error('SSE_UPSTREAM_KEY missing')
  token=os.environ.get('SSE_CAPTURE_TOKEN')
  if args.bind!='127.0.0.1' and not token:p.error('non-loopback bind requires SSE_CAPTURE_TOKEN')
  server=ThreadingHTTPServer((args.bind,args.port),make_handler(args.out,'https://api.deepseek.com/chat/completions',key,args.max_requests,token))
  server.serve_forever()
 else:
  url=urlsplit(args.gateway)
  if url.scheme!='http' or url.hostname not in ('127.0.0.1','localhost') or url.username or url.password:p.error('only local gateway allowed')
  key=os.environ.get('SSE_GATEWAY_KEY')
  if not key:p.error('SSE_GATEWAY_KEY missing')
  conn=http.client.HTTPConnection(url.hostname,url.port or 80,timeout=20)
  try:
   body={'model':args.model,'messages':CASES[args.case],'stream':True,'stream_options':{'include_usage':True},'max_tokens':256,'temperature':0}
   conn.request('POST','/v1/chat/completions',json.dumps(body),{'Authorization':'Bearer '+key,'Content-Type':'application/json'})
   meta=consume(conn.getresponse(),args.out/(args.case+'.sse'));print(json.dumps(meta))
  finally:conn.close()
if __name__=='__main__':main()
