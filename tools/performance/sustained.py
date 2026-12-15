"""Bounded closed-loop load and container resource observation."""
import concurrent.futures,json,math,statistics,threading,time

def run(probe,sample,out,duration=60,workers=8,max_requests=2000,cooldown=0):
    stop=threading.Event(); lock=threading.Lock(); rows=[]; resources=[]; errors=[]
    start=time.monotonic(); counter=0
    def monitor():
        while not stop.is_set():
            try:
                row=sample();row['elapsed_seconds']=round(time.monotonic()-start,3);row['phase']='load'
                resources.append(row)
                with (out/'resources.jsonl').open('a',encoding='utf-8') as f:f.write(json.dumps(row)+'\n')
            except Exception as exc: errors.append(type(exc).__name__)
            stop.wait(5)
    def worker():
        nonlocal counter
        while time.monotonic()-start<duration and not stop.is_set():
            with lock:
                if counter>=max_requests:return
                i=counter;counter+=1
            row=probe(i);row['load_elapsed_seconds']=round(time.monotonic()-start,3)
            with lock:
                rows.append(row)
                with (out/'sustained-requests.jsonl').open('a',encoding='utf-8') as f:f.write(json.dumps(row)+'\n')
                if row['error']:stop.set()
            # Per-worker pacing bounds the synthetic load; not open-loop arrival rate.
            stop.wait(.25)
    monitor_thread=threading.Thread(target=monitor);monitor_thread.start()
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
            list(pool.map(lambda _:worker(),range(workers)))
    finally:
        stop.set();monitor_thread.join(timeout=40)
    elapsed=time.monotonic()-start
    recovery_start=time.monotonic()
    recovery=[]
    while time.monotonic()-recovery_start<cooldown:
        try:
            row=sample();row['phase']='recovery';row['elapsed_seconds']=round(time.monotonic()-start,3)
            recovery.append(row)
            with (out/'resources.jsonl').open('a',encoding='utf-8') as f:f.write(json.dumps(row)+'\n')
        except Exception as exc:errors.append(type(exc).__name__)
        time.sleep(min(5,max(0,cooldown-(time.monotonic()-recovery_start))))
    values=sorted(r['client_text_ttft_ms'] for r in rows if r['error'] is None)
    summary={'duration_seconds':elapsed,'recovery_seconds':time.monotonic()-recovery_start,'recovery_samples':len(recovery),'workers':workers,'max_requests':max_requests,'requests':len(rows),'errors':sum(bool(r['error']) for r in rows),'requests_per_second':len(rows)/elapsed,'resource_samples':len(resources),'sampling_errors':errors,'reached_cap':len(rows)>=max_requests,'first_text_p50_ms':statistics.median(values) if values else None,'first_text_p99_ms':values[math.ceil(len(values)*.99)-1] if values else None}
    (out/'sustained-summary.json').write_text(json.dumps(summary,indent=2),encoding='utf-8')
    if monitor_thread.is_alive() or errors or len(resources)<2 or (cooldown>0 and not recovery):raise RuntimeError('resource_sampling_incomplete')
    return rows,summary
