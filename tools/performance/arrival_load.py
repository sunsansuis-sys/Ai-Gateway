"""Bounded open-loop arrivals; overload at generator is recorded, never hidden."""
import concurrent.futures,json,math,time

def run(probe,out,rate=20,duration=30):
 rows=[];pending=set();dropped=0;start=time.monotonic();planned=rate*duration
 def task(i,due):
  began=time.monotonic();row=probe(i)
  row.update(sequence=i,scheduled_seconds=due-start,start_lag_ms=(began-due)*1000,scheduled_elapsed_ms=(time.monotonic()-due)*1000)
  return row
 with concurrent.futures.ThreadPoolExecutor(max_workers=32) as pool:
  for i in range(planned):
   due=start+i/rate;time.sleep(max(0,due-time.monotonic()))
   done={f for f in pending if f.done()};pending-=done
   for f in done:rows.append(f.result())
   if len(pending)>=32:dropped+=1;continue
   pending.add(pool.submit(task,i,due))
  for f in concurrent.futures.as_completed(pending):rows.append(f.result())
 elapsed=time.monotonic()-start
 (out/'arrival-requests.json').write_text(json.dumps(rows,indent=2))
 vals=sorted(r['client_text_ttft_ms'] for r in rows if not r['error']);lags=sorted(r['start_lag_ms'] for r in rows)
 percentile=lambda v,p:v[math.ceil(p*len(v))-1] if v else None
 summary={'rate_per_second':rate,'scheduled_duration_seconds':duration,'planned':planned,'sent':len(rows),'generator_dropped':dropped,'drain_inclusive_seconds':elapsed,'errors':sum(bool(r['error']) for r in rows),'first_text_p50_ms':percentile(vals,.5),'first_text_p99_ms':percentile(vals,.99),'generator_lag_p99_ms':percentile(lags,.99)}
 (out/'arrival-summary.json').write_text(json.dumps(summary,indent=2));return rows,summary
