"""Read-only status for the existing daily 09:00 China time patrol. Python 3.11+."""
from datetime import datetime, timezone, timedelta
import json
from pathlib import Path
import tomllib

CST = timezone(timedelta(hours=8))
ROOT = Path(__file__).resolve().parents[2] / 'output/issue-patrol/scheduled'
ID_FILE = Path(__file__).with_name('automation-id.local')
AUTOMATION_ID = ID_FILE.read_text(encoding='utf-8-sig').strip() if ID_FILE.is_file() else ''
CONFIG = Path.home() / '.codex/automations' / AUTOMATION_ID / 'automation.toml' if AUTOMATION_ID else None


def inspect_run(root=ROOT, config=CONFIG, now=None):
    now = (now or datetime.now(CST)).astimezone(CST)
    settings = tomllib.loads(config.read_text(encoding='utf-8-sig')) if config and config.is_file() else {}
    status = settings.get('status', 'UNKNOWN')
    daily = settings.get('rrule') == 'FREQ=DAILY;BYHOUR=9;BYMINUTE=0;BYSECOND=0'
    last = root / 'last-run.json'
    run = json.loads(last.read_text(encoding='utf-8')) if last.is_file() else {}
    try:
        stamp = Path(run.get('output', '')).name.split('-')[0]
        started = datetime.strptime(stamp, '%Y%m%dT%H%M%SZ').replace(tzinfo=timezone.utc).astimezone(CST)
    except (ValueError, TypeError):
        started = None
    due = now.replace(hour=9, minute=0, second=0, microsecond=0)
    if now < due:
        due -= timedelta(days=1)
    # A manual run can satisfy freshness. There is no proof of scheduler origin here.
    stale = None
    if status == 'ACTIVE' and daily:
        stale = started is None or started < due or bool(run.get('offline'))
    return dict(automation=status, expected_schedule=daily, lock_present=(root / 'scheduled.lock').exists(),
                last_start=started.isoformat() if started else None, last_result=run.get('status'),
                last_offline=run.get('offline'), missing_recent_run=stale)


if __name__ == '__main__':
    print(json.dumps(inspect_run(), indent=2))
