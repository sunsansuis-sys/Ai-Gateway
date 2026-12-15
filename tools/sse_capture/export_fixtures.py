"""Offline export of the three authorized synthetic recordings; never calls APIs."""
import hashlib,json,re
from pathlib import Path
ROOT=Path(__file__).resolve().parents[2]
DEST=ROOT/'backend/internal/service/testdata/sse_real_deepseek'
SOURCES=[ROOT/'output/sse-capture'/r/'upstream' for r in ('ssecapture_3361c2d4','ssecapture_38cd4912')]
def main():
 DEST.mkdir(parents=True,exist_ok=True);manifest=[]
 for source in SOURCES:
  for p in sorted(source.glob('*.sse')):
   case=p.name.split('-')[0];raw=p.read_bytes();text=raw.decode('utf-8')
   events=[json.loads(line[6:]) for line in text.splitlines() if line.startswith('data: {')]
   allowed={'id','object','created','model','system_fingerprint','choices','usage'}
   assert events and all(set(e)<=allowed for e in events)
   ids={e['id'] for e in events};fingerprints={e.get('system_fingerprint') for e in events}
   redacted=re.sub(r'("id"\s*:\s*)"[^"\\]*"',lambda m:m[1]+json.dumps('sample-'+case),text)
   redacted=re.sub(r'("created"\s*:\s*)\d+',r'\g<1>0',redacted)
   redacted=re.sub(r'("system_fingerprint"\s*:\s*)"[^"\\]*"',r'\1"redacted"',redacted)
   assert all(v not in redacted for v in ids|{x for x in fingerprints if x})
   data=redacted.encode('utf-8');(DEST/(case+'.sse')).write_bytes(data)
   usage=[e['usage'] for e in events if e.get('usage')][-1]
   output=''.join(choice.get('delta',{}).get('content','') for e in events for choice in e.get('choices',[]))
   manifest.append({'name':case,'source_sha256':hashlib.sha256(raw).hexdigest(),'fixture_sha256':hashlib.sha256(data).hexdigest(),'input_tokens':usage['prompt_tokens'],'output_tokens':usage['completion_tokens'],'cached_tokens':usage['prompt_cache_hit_tokens'],'data_events':len(events)+1,'text':output})
 assert len(manifest)==3
 (DEST/'manifest.json').write_text(json.dumps(manifest,ensure_ascii=False,indent=2)+'\n',encoding='utf-8')
 print('Exported 3 sanitized synthetic recordings')
if __name__=='__main__':main()
