import http.client,json,tempfile,threading,unittest
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
import capture

class CaptureTests(unittest.TestCase):
 def test_framing_and_incomplete_tail(self):
  e,tail=capture.events(b': keepalive\r\ndata: {"a":\r\ndata: 1}\r\n\r\ndata: [DONE]\n\ndata: unfinished')
  self.assertEqual(e,['{"a":\n1}','[DONE]']);self.assertEqual(tail,'data: unfinished')
 def test_reject_nonfixture_and_unbounded(self):
  for b in ({'messages':[{'role':'user','content':'private'}],'stream':True,'max_tokens':256,'model':'test'}, {'messages':capture.CASES['text'],'stream':True,'max_tokens':999,'model':'test'}):
   with self.assertRaises(ValueError):capture.validate(b)
 def test_two_leg_recording_budget_and_no_header_storage(self):
  payload=b'data: {"choices":[{"delta":{"content":"hello"}}]}\n\ndata: {"usage":{"prompt_tokens":20,"completion_tokens":1}}\n\ndata: [DONE]\n\n'
  class Upstream(BaseHTTPRequestHandler):
   def log_message(self,*a):pass
   def do_POST(self):
    self.rfile.read(int(self.headers['Content-Length']))
    self.send_response(200);self.send_header('Content-Type','text/event-stream');self.end_headers()
    for n in range(0,len(payload),7):self.wfile.write(payload[n:n+7]);self.wfile.flush()
  with tempfile.TemporaryDirectory() as d:
   out=Path(d);server=ThreadingHTTPServer(('127.0.0.1',0),Upstream)
   threading.Thread(target=server.serve_forever,daemon=True).start()
   proxy=ThreadingHTTPServer(('127.0.0.1',0),capture.make_handler(out,f'http://127.0.0.1:{server.server_port}/chat/completions','secret-never-write',1))
   threading.Thread(target=proxy.serve_forever,daemon=True).start()
   try:
    def request():
     c=http.client.HTTPConnection('127.0.0.1',proxy.server_port,timeout=2)
     c.request('POST','/v1/chat/completions',json.dumps({'model':'test','messages':capture.CASES['text'],'stream':True,'max_tokens':32}))
     return c,c.getresponse()
    c,res=request();meta=capture.consume(res,out/'client.sse');c.close()
    self.assertEqual(meta['status'],'complete');self.assertTrue(capture.inspect(out/'client.sse')['done'])
    c,res=request();self.assertEqual(res.status,429);res.read();c.close()
   finally:
    proxy.shutdown();proxy.server_close();server.shutdown();server.server_close()
   upstream=next(out.glob('text-*.sse'))
   self.assertEqual(upstream.read_bytes(),payload);self.assertEqual((out/'client.sse').read_bytes(),payload)
   for f in out.iterdir():self.assertNotIn(b'secret-never-write',f.read_bytes())
if __name__=='__main__':unittest.main()
