"""Self-contained mock SSE providers and open-loop load client. Internal network only."""
import csv
import http.client
import json
import math
import os
import threading
import time
import uuid
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

OUT = Path('/results')
MODELS = {2: 'deepseek-flash', 8: 'deepseek-v4.1-flash'}
TOKENS = {'Bearer ' + os.environ['TOKEN' + str(i)]: i for i in MODELS}
LOCK = threading.Lock()
routes = {}
smoke = os.environ['MODE'] not in ('long', 'resources')
# seconds, offered requests per second, provider returning HTTP 503
plan = [('baseline', 900, 2, 0), ('ramp4', 600, 4, 0), ('ramp8', 600, 8, 0),
        ('ramp12', 600, 12, 0), ('sustain', 7200, 4, 0),
        ('fail2', 300, 3, 2), ('recover2', 600, 3, 0),
        ('fail8', 300, 3, 8), ('recover8', 600, 3, 0),
        ('soak', 28800, 2, 0), ('idle', 900, 0, 0)]
if os.environ['MODE'] == 'smoke':
    plan = [(name, 55 if name.startswith('recover') else 5 if rate else 3, max(rate, 5) if rate else 0, fail)
            for name, seconds, rate, fail in plan]
elif os.environ['MODE'] == 'resources':
    plan = [('warmup', 300, 2, 0), ('soak', 28800, 2, 0), ('idle', 900, 0, 0)]
elif os.environ['MODE'] in ('rapid2', 'rapid8'):
    a = int(os.environ['MODE'][-1])
    b = 10 - a
    plan = [('baseline', 5, 5, 0), (f'fail{a}', 5, 5, a), (f'recover{a}', 5, 5, 0),
            (f'fail{b}', 5, 5, b), (f'recover{b}', 15, 5, 0), ('idle', 3, 0, 0)]


class Mock(BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'

    def log_message(self, *args):
        pass

    def do_POST(self):
        aid = TOKENS.get(self.headers.get('Authorization'))
        if not aid or self.path != '/v1/chat/completions':
            return self.send_error(403)
        data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if data['model'] != MODELS[aid] or not data.get('stream') or not data.get('stream_options', {}).get('include_usage'):
            return self.send_error(400)
        case = data['messages'][0]['content'].split()[-1]
        bad = case.startswith(str(aid) + '-')
        with LOCK:
            if case in routes:
                routes[case].append(-aid if bad else aid)
        self.send_response(503 if bad else 200)
        self.send_header('x-request-id', 'local-' + case)
        if bad:
            msg = b'{"error":{"type":"api_error","code":"unavailable","message":"synthetic unavailable"}}'
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(msg)))
            self.end_headers()
            self.wfile.write(msg)
            return
        time.sleep(.04)
        self.send_header('Content-Type', 'text/event-stream')
        self.send_header('Transfer-Encoding', 'chunked')
        self.end_headers()
        usage = dict(prompt_tokens=1200, completion_tokens=10, total_tokens=1210)
        if aid == 2:
            usage.update(prompt_cache_hit_tokens=1024, prompt_cache_miss_tokens=176)
        else:
            usage['prompt_tokens_details'] = {'cached_tokens': 1024}

        def emit(payload):
            raw = b'data: ' + payload + b'\n\n'
            self.wfile.write(b'%x\r\n' % len(raw) + raw + b'\r\n')

        base = dict(id='chatcmpl-' + case, object='chat.completion.chunk', model=MODELS[aid])
        for char in 'OK':
            emit(json.dumps(dict(base, choices=[dict(index=0, delta={'content': char}, finish_reason=None)])).encode())
            time.sleep(.08)
        emit(json.dumps(dict(base, choices=[dict(index=0, delta={}, finish_reason='stop')])).encode())
        emit(json.dumps(dict(base, choices=[], usage=usage)).encode())
        emit(b'[DONE]')
        self.wfile.write(b'0\r\n\r\n')


def request(case, family):
    prefix = f'Synthetic {family} ' + 'a synthetic sensor reports stable pressure. ' * 110
    body = dict(model='deepseek-v4-flash', messages=[dict(role='user', content=prefix + case)],
                stream=True, stream_options={'include_usage': True}, max_tokens=64)
    start = time.monotonic()
    conn = http.client.HTTPConnection('gateway', 8080, timeout=7)
    text, error, ttft = '', '', None
    stop = done = usage = False
    with LOCK:
        routes[case] = []
    try:
        conn.request('POST', '/v1/chat/completions', json.dumps(body).encode(),
                     {'Authorization': 'Bearer ' + os.environ['CLIENT_KEY'], 'Content-Type': 'application/json',
                      'X-Client-Request-ID': str(uuid.uuid4())})
        res = conn.getresponse()
        if res.status != 200:
            error = 'HTTP_' + str(res.status)
            res.read(8192)
        elif 'text/event-stream' not in res.getheader('Content-Type', ''):
            error = 'media_type'
        else:
            for line in res:
                if not line.startswith(b'data:'):
                    continue
                payload = line[5:].strip()
                if payload == b'[DONE]':
                    done = True
                    res.read()
                    break
                obj = json.loads(payload)
                for choice in obj.get('choices', []):
                    delta = (choice.get('delta') or {}).get('content')
                    if delta:
                        if ttft is None:
                            ttft = round((time.monotonic() - start) * 1000, 2)
                        text += delta
                    stop |= choice.get('finish_reason') == 'stop'
                if obj.get('usage'):
                    u = obj['usage']
                    cached = (u.get('prompt_tokens_details') or {}).get('cached_tokens', u.get('prompt_cache_hit_tokens'))
                    usage = (u.get('prompt_tokens'), u.get('completion_tokens'), cached) == (1200, 10, 1024)
            if not (text == 'OK' and done and stop and usage):
                error = 'invalid_sse'
    except Exception as exc:
        error = type(exc).__name__
    finally:
        conn.close()
        with LOCK:
            path = routes.pop(case)
    if not error and path not in ([2], [8], [-2, 8], [-8, 2]):
        error = 'unexpected_route'
    return error, ttft, round((time.monotonic() - start) * 1000, 2), path


def pct(values):
    values = sorted(values)
    return [values[math.ceil(len(values)*p/100)-1] for p in (50, 95, 99)] if values else []


def run():
    server = ThreadingHTTPServer(('0.0.0.0', 18991), Mock)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    start = time.monotonic()
    state = dict(started=time.time(), plan=plan, phases={}, status='running')
    active = {}
    next_update = start
    recent = []
    with (OUT/'requests.csv').open('w', newline='') as log, ThreadPoolExecutor(24) as pool:
        writer = csv.writer(log)
        writer.writerow(['phase', 'seq', 'elapsed_s', 'error', 'ttft_ms', 'total_ms', 'route'])

        def record(seq, outcome):
            error, ttft, total, path = outcome
            writer.writerow([name, seq, round(time.monotonic()-start, 3), error, ttft, total, '/'.join(map(str, path))])
            recent.append(bool(error))
            del recent[:-100]
            if error:
                stats['errors'][error] += 1
            else:
                stats['success'] += 1
                stats['providers'][path[-1]] += 1
                stats['switches'] += int(len(path) == 2)
                first.append(ttft)
                full.append(total)
            stats['injected'] += sum(a < 0 for a in path)

        def update():
            log.flush()
            state.update(elapsed=round(time.monotonic()-start, 2), phase=name, heartbeat=time.time())
            stats.update(ttft=pct(first), latency=pct(full), elapsed=round(time.monotonic()-t0, 2))
            temp = OUT/'progress.tmp'
            temp.write_text(json.dumps(state, indent=2))
            temp.replace(OUT/'progress.json')

        for name, seconds, rate, fault in plan:
            stats = dict(success=0, errors=Counter(), providers=Counter(), switches=0, injected=0, target=seconds*rate)
            state['phases'][name] = stats
            first, full = [], []
            t0, seq = time.monotonic(), 0
            while True:
                now = time.monotonic()
                for future in list(active):
                    if future.done():
                        record(active.pop(future), future.result())
                if now >= next_update:
                    if (OUT/'STOP').exists() or (len(recent) >= 30 and sum(recent) >= 10):
                        state['status'] = 'stopped' if (OUT/'STOP').exists() else 'error_budget'
                    update()
                    next_update = now + (1 if smoke else 10)
                if state['status'] != 'running':
                    break
                if seq < seconds*rate and now >= t0 + seq/rate:
                    if len(active) >= 24 or now - t0 - seq/rate > 1:
                        record(seq, ('load_drop', None, None, []))
                    else:
                        case = f'{fault}-{name}-{seq}'
                        active[pool.submit(request, case, f'{name}-{seq % 64}')] = seq
                    seq += 1
                    continue
                if now >= t0 + seconds and not active:
                    break
                time.sleep(.01 if rate else .25)
            for future, seq in active.items():
                record(seq, future.result())
            update()
            if state['status'] != 'running':
                return
        state['status'] = 'finished'
        update()


if __name__ == '__main__':
    run()
