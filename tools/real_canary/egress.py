"""Allowlisted 24-attempt real-canary egress; no arbitrary prompts or models."""
import hashlib,json,os,sys
from pathlib import Path
from http.server import ThreadingHTTPServer
sys.path.insert(0,'/code')
import capture
out=Path('/out');fixtures=json.loads((out/'requests.json').read_text())
allowed={json.dumps(r['body'],sort_keys=True,separators=(',',':')):f"f{r['family']}-r{r['repeat']}" for r in fixtures}
def validate(body):
 key=json.dumps(body,sort_keys=True,separators=(',',':'))
 if key not in allowed:raise ValueError('not_allowlisted')
 if len(key.encode())>8000 or body['max_tokens']!=128 or body['thinking']!={'type':'disabled'}:raise ValueError('budget')
 return allowed[key]
capture.validate=validate
upstream=out/'upstream';upstream.mkdir(exist_ok=False)
ThreadingHTTPServer(('0.0.0.0',18991),capture.make_handler(upstream,'https://api.deepseek.com/chat/completions',os.environ['SSE_UPSTREAM_KEY'],24,os.environ['SSE_CAPTURE_TOKEN'])).serve_forever()
