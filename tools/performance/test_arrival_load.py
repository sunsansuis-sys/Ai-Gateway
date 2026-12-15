import tempfile,time,unittest
from pathlib import Path
from arrival_load import run
class ArrivalTests(unittest.TestCase):
 def test_scheduled_requests_are_accounted(self):
  with tempfile.TemporaryDirectory() as d:
   rows,s=run(lambda i:{'error':None,'client_text_ttft_ms':1},Path(d),rate=5,duration=1)
   self.assertEqual(s['planned'],s['sent']+s['generator_dropped'])
   self.assertEqual(s['sent'],5)
   self.assertEqual(sorted(r['sequence'] for r in rows),list(range(5)))
 def test_generator_overload_is_not_hidden(self):
  def slow(i):
   time.sleep(.15);return {'error':None,'client_text_ttft_ms':150}
  with tempfile.TemporaryDirectory() as d:
   _,s=run(slow,Path(d),rate=1000,duration=1)
   self.assertGreater(s['generator_dropped'],0)
   self.assertEqual(s['planned'],s['sent']+s['generator_dropped'])
if __name__=='__main__':unittest.main()
