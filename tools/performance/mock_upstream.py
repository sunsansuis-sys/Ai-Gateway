# 完整网关压测的本地模拟上游，兼容 OpenAI Chat 流式响应；不访问外网。
import json,time,os,uuid,threading
lock=threading.Lock()
active={}
peaks={}
counts={}
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
class Handler(BaseHTTPRequestHandler):
 def log_message(self,*args): pass
 def do_POST(self):
  label={'Bearer local-a':'a','Bearer local-b':'b','Bearer local-fail':'fault','Bearer local-timeout':'timeout','Bearer local-cut':'cut','Bearer local-recover':'recover'}.get(self.headers.get('Authorization'),'other')
  with lock:
   active[label]=active.get(label,0)+1;peaks[label]=max(peaks.get(label,0),active[label]);counts[label]=counts.get(label,0)+1
  try:self.handle_post()
  finally:
   with lock:
    active[label]-=1
    print(json.dumps({'event':'mock_counters','counts':counts,'peaks':peaks,'active':active}),flush=True)
 def handle_post(self):
  size=int(self.headers.get('Content-Length','0'))
  if size>2*1024*1024: self.send_error(413); return
  try: body=json.loads(self.rfile.read(size))
  except (ValueError,TypeError): self.send_error(400); return
  if self.path!='/v1/chat/completions': self.send_error(404); return
  credential=self.headers.get('Authorization')
  if credential=='Bearer local-timeout':time.sleep(3)
  if credential=='Bearer local-fail' or (credential=='Bearer local-recover' and not os.path.exists('/tmp/recovered')):
   self.send_response(503);self.send_header('Content-Type','application/json');self.end_headers();self.wfile.write(b'{"error":{"type":"api_error","message":"synthetic unavailable"}}');return
  self.send_response(200);
  if credential=='Bearer local-cut':self.send_header('Content-Length','100000')
  self.send_header('Content-Type','text/event-stream');self.end_headers()
  stream_id='chatcmpl-'+uuid.uuid4().hex
  for chunk in [{'choices':[{'index':0,'delta':{'role':'assistant','content':'hello'},'finish_reason':None}]},{'choices':[{'index':0,'delta':{},'finish_reason':'stop'}],'usage':{'prompt_tokens':20,'completion_tokens':1,'total_tokens':21}}]:
   chunk.update(id=stream_id,object='chat.completion.chunk',created=int(time.time()),model=body.get('model','local-perf'))
   time.sleep(float(os.environ.get('MOCK_DELAY','0.01')));self.wfile.write(('data: '+json.dumps(chunk)+'\n\n').encode());self.wfile.flush()
   if credential=='Bearer local-cut':self.close_connection=True;return
  self.wfile.write(b'data: [DONE]\n\n');self.wfile.flush()
if __name__=='__main__':
 ThreadingHTTPServer((os.environ.get('MOCK_BIND','127.0.0.1'),18990),Handler).serve_forever()
