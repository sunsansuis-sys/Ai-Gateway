"""Generate synthetic real-canary fixtures offline. Makes no network calls."""
import hashlib,json,random,uuid
from pathlib import Path
ROOT=Path(__file__).resolve().parents[2]
def prepare():
 run=uuid.uuid4().hex
 out=ROOT/'output/real-canary'/run;out.mkdir(parents=True,exist_ok=False)
 rows=[]
 # Separate early nonces prevent one family prewarming another family's prefix.
 for family in range(6):
  prefix=f'Synthetic evaluation {run} family {family}.\n'
  prefix+=''.join(f'Record {i:03d}: The synthetic station reports stable temperature and normal pressure.\n' for i in range(75))
  for repeat in range(4):
   body={'model':'deepseek-v4-flash','messages':[{'role':'user','content':prefix+f'\nTrial {repeat}. Reply only OK.'}],'stream':True,'stream_options':{'include_usage':True},'max_tokens':128,'thinking':{'type':'disabled'}}
   raw=json.dumps(body,separators=(',',':')).encode()
   assert len(raw)<=8000
   rows.append({'family':family,'repeat':repeat,'phase':'first_observed' if repeat==0 else 'repeat','body':body,'request_sha256':hashlib.sha256(raw).hexdigest()})
 # Preserve within-family order while interleaving families reproducibly.
 rng=random.Random(20261211);ordered=[]
 for repeat in range(4):
  group=[r for r in rows if r['repeat']==repeat];rng.shuffle(group);ordered.extend(group)
 (out/'requests.json').write_text(json.dumps(ordered,indent=2),encoding='utf-8')
 plan={'status':'prepared_not_executed','run':run,'real_account_id':2,'model':'deepseek-v4-flash','max_upstream_calls_including_retries':24,'max_output_tokens_each':128,'max_request_bytes_each':8000,'concurrency':1,'budget_cny_proposed':1,'families':6,'observations_per_family':4,'comparison':'first-observed versus repeated-prefix; not optimization A/B','scope':'single-account official API; no multi-account affinity claim','stop_conditions':['budget would be exceeded','authentication or quota error','two consecutive failed requests','usage missing or request deadline exceeded'],'next_step':'confirm new call budget, then recheck pricing and execute with independent forwarding ledger'}
 (out/'plan.json').write_text(json.dumps(plan,indent=2),encoding='utf-8');print(out)
if __name__=='__main__':prepare()
