"""Host supervisor for the local, isolated gateway endurance test."""
import argparse
import ctypes
import hashlib
import json
import os
import re
import secrets
import shutil
import subprocess
import time
import traceback
from datetime import datetime
from pathlib import Path

HERE = Path(__file__).resolve().parent
parser = argparse.ArgumentParser()
parser.add_argument('mode', choices=['smoke', 'rapid2', 'rapid8', 'resources', 'long'])

parser.add_argument('binary', type=Path)
args = parser.parse_args()
binary = args.binary.resolve(strict=True)
smoke = args.mode not in ('long', 'resources')
tag = 'soak-' + args.mode + '-' + secrets.token_hex(5)
label = 'local.gateway.soak=' + tag
out = binary.parent/tag
out.mkdir()
containers = {}
meta = dict(run=tag, mode=args.mode, pid=os.getpid(), start=time.time(), status='starting', containers=containers,
            sha256=hashlib.file_digest(binary.open('rb'), 'sha256').hexdigest())
net = None
print(out, flush=True)


def save():
    tmp = out/'run.tmp'
    tmp.write_text(json.dumps(meta, indent=2))
    tmp.replace(out/'run.json')


def stage(name):
    print(datetime.now().isoformat(timespec='seconds'), name, flush=True)
    meta.update(stage=name, updated=time.time())
    save()


client = ['docker']



def docker(*cmd, stdin=None, env=None, timeout=40):
    def invoke(prefix, arguments):
        return subprocess.run([*prefix, *arguments], input=stdin, capture_output=True, text=True, encoding='utf-8',
                              errors='replace', timeout=timeout, env=env)

    try:
        p = invoke(client, cmd)
    except subprocess.TimeoutExpired:
        # Only replay monitoring reads. Never retry creation, seeding or removal.
        if (os.name != 'nt' or client != ['docker'] or not net or 'edge' not in containers
                or cmd[0] not in ('exec', 'inspect') or (stdin and not stdin.lstrip().upper().startswith('SELECT'))):
            raise
        fallback = ['wsl.exe', '-d', 'docker-desktop', '-e',
                    '/mnt/host/wsl/docker-desktop/cli-tools/usr/bin/docker',
                    '-H', 'unix:///run/guest-services/docker.proxy.sock']
        owner = subprocess.run([*fallback, 'network', 'inspect', '-f',
                                '{{index .Labels "local.gateway.soak"}} {{.Internal}}', net],
                               capture_output=True, text=True, encoding='utf-8', errors='replace', timeout=12)
        if owner.returncode or owner.stdout.strip() != tag + ' true':
            raise
        client[:] = fallback
        meta['client_switched_at'] = time.time()
        print('Local CLI timed out, verified the same private network via Docker Desktop WSL', flush=True)
        p = invoke(client, cmd)
    if p.returncode:
        # Do not include fixture SQL, credentials or container environment in outputs.
        msg = p.stderr[:550] if not stdin else p.stderr.split('\n')[0][:160]
        for value in keys.values():
            msg = msg.replace(value, '[redacted]')
        raise RuntimeError(cmd[0] + ' ' + msg)
    return p.stdout.strip()


keys = {k: secrets.token_hex(32) for k in ('TOKEN2','TOKEN8','CLIENT_KEY','PG','JWT','TOTP')}
keys['CLIENT_KEY'] = 'sk-qa-' + keys['CLIENT_KEY']


def launch(role, image, ram, cpus, env, mounts=(), command=()):
    params = ['run', '--pull', 'never', '-d', '--name', tag+'-'+role, '--label', label,
              '--network', tag, '--network-alias', role, '--memory', ram, '--cpus', cpus,
              '--log-opt', 'max-size=8m', '--log-opt', 'max-file=2', '--pids-limit', '256']
    for mount in mounts:
        params.extend(['-v', mount])
    for key in env:
        params.extend(['-e', key])
    cid = docker(*params, image, *command, env=dict(os.environ, **env))
    if not re.fullmatch('[0-9a-f]{64}', cid):
        raise RuntimeError('Unexpected docker run output')
    containers[role] = cid
    save()


def inside(role, *cmd, **kwargs):
    return docker('exec', containers[role], *cmd, **kwargs)


def sql(statement):
    return docker('exec', '-i', containers['pg'], 'psql', '-XqAt', '-v', 'ON_ERROR_STOP=1',
                  '-U', 'soak', '-d', 'soak', stdin=statement)


def ready(role):
    for _ in range(90):
        try:
            if role == 'pg':
                inside(role, 'pg_isready', '-h', '127.0.0.1', '-U', 'soak')
            else:
                inside(role, 'wget', '-T', '2', '-qO-', 'http://127.0.0.1:8080/health')
            return
        except RuntimeError:
            if docker('inspect', '-f', '{{.State.Running}}', containers[role]) != 'true':
                break
            time.sleep(1)
    msg = docker('logs', '--tail', '10', containers[role])
    for value in keys.values():
        msg = msg.replace(value, '[redacted]')
    raise RuntimeError(role + ' startup failed ' + msg[-1300:])


def setup():
    global net
    stage('internal network')
    net = docker('network', 'create', '--internal', '--label', label, tag)
    meta['network'] = net
    if docker('network', 'inspect', '-f', '{{.Internal}}', net) != 'true':
        raise RuntimeError('network isolation')
    stage('empty storage')
    launch('pg', 'postgres:18-alpine', '1100m', '1.5',
           dict(POSTGRES_DB='soak', POSTGRES_USER='soak', POSTGRES_PASSWORD=keys['PG']))
    launch('kv', 'redis:8-alpine', '384m', '0.75', {},
           command=['redis-server', '--save', '', '--appendonly', 'no'])
    ready('pg')
    stage('migrations')
    env = dict(DATABASE_DBNAME='soak', DATABASE_HOST='pg', DATABASE_PORT='5432', DATABASE_USER='soak',
               DATABASE_PASSWORD=keys['PG'], DATABASE_SSLMODE='disable', REDIS_HOST='kv', REDIS_DB='1',
               REDIS_PASSWORD='', SKIP_SETUP='true', AUTO_SETUP='false', SERVER_PORT='8080',
               JWT_SECRET=keys['JWT'], TOTP_ENCRYPTION_KEY=keys['TOTP'], SERVER_HOST='0.0.0.0',
               RUN_MODE='standard', SERVER_MODE='release', TZ='Asia/Shanghai', LOG_LEVEL='warn',
               LOG_FORMAT='json', NO_PROXY='*', GOMAXPROCS='2', GOMEMLIMIT='900MiB',
               GATEWAY_ACCOUNT_AIMD_ENABLED='true', GATEWAY_ACCOUNT_AIMD_CONCURRENCY_COOLDOWN='true',
               GATEWAY_ACCOUNT_AIMD_INCREASE_INTERVAL_MS='3000', GATEWAY_ACCOUNT_AIMD_DECREASE_COOLDOWN_MS='1500',
               GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING='true', GATEWAY_MAX_ACCOUNT_SWITCHES='1',
               GATEWAY_PREFIX_AFFINITY_ENABLED='true', SECURITY_URL_ALLOWLIST_ENABLED='false',
               SECURITY_URL_ALLOWLIST_ALLOW_INSECURE_HTTP='true', SECURITY_URL_ALLOWLIST_ALLOW_PRIVATE_HOSTS='true')
    launch('gateway', 'deploy-sub2api:dual-20261213', '1400m', '2', env, [str(binary)+':/app/sub2api:ro'])
    ready('gateway')
    if inside('gateway', 'sha256sum', '/app/sub2api').split()[0] != meta['sha256']:
        raise RuntimeError('binary mismatch')
    stage('synthetic accounts')
    sql(f"""INSERT INTO settings(key,value) VALUES ('openai_advanced_scheduler_enabled','true')
               ON CONFLICT(key) DO UPDATE SET value='true';
            INSERT INTO groups(id,name,platform) VALUES(71,'dual-test','openai');
            INSERT INTO users(id,email,password_hash,balance,concurrency) VALUES(71,'qa@example.invalid','disabled',10000,32);
            INSERT INTO api_keys(id,user_id,key,name,group_id,status) VALUES(1,71,'{keys['CLIENT_KEY']}','qa',71,'active');
            INSERT INTO channels(id,name,billing_model_source) VALUES(71,'dual-test','upstream');
            INSERT INTO channel_groups(channel_id,group_id) VALUES(71,71);
            INSERT INTO channel_model_pricing
            (channel_id,platform,models,billing_mode,input_price,output_price,cache_read_price) VALUES
            (71,'openai','["deepseek-flash","deepseek-v4.1-flash"]','token',0.00000015,0.00000060,0.000000003);""")
    for aid, model in [(2, 'deepseek-flash'), (8, 'deepseek-v4.1-flash')]:
        creds = json.dumps(dict(base_url='http://edge:18991', api_key=keys['TOKEN'+str(aid)],
                                model_mapping={'deepseek-v4-flash': model}, openai_capabilities=['chat_completions']))
        sql(f"""INSERT INTO accounts(id,name,platform,type,status,schedulable,credentials,extra,concurrency,priority)
                 VALUES({aid},'qa-{aid}','openai','apikey','active',true,'{creds}','{{"openai_responses_mode":"force_chat_completions"}}',8,50);
                 INSERT INTO account_groups(account_id,group_id) VALUES({aid},71);""")
    docker('restart', containers['gateway'])
    ready('gateway')
    meta['status'] = 'running'
    stage('start load')
    launch('edge', 'python:3.11-slim-bookworm', '512m', '1.5',
           dict(MODE=args.mode, TOKEN2=keys['TOKEN2'], TOKEN8=keys['TOKEN8'], CLIENT_KEY=keys['CLIENT_KEY']),
           [str(HERE/'driver.py')+':/driver.py:ro', str(out)+':/results'], ['python', '-I', '-u', '/driver.py'])


def sample(state):
    raw = inside('gateway', 'sh', '-c', """grep VmRSS /proc/1/status; ls /proc/1/fd | wc -l;
        awk '$4=="01"{n++} END{print n+0}' /proc/net/tcp /proc/net/tcp6;
        cat /sys/fs/cgroup/memory.current; grep '^usage_usec ' /sys/fs/cgroup/cpu.stat;
        df -Pk /app | tail -1""").splitlines()
    pg = sql("""SELECT pg_database_size(current_database()),(SELECT count(*) FROM pg_stat_activity WHERE datname='soak'),
                 coalesce((SELECT goroutine_count FROM ops_system_metrics WHERE goroutine_count IS NOT NULL ORDER BY id DESC LIMIT 1),0),
                 (SELECT count(*) FROM usage_logs WHERE api_key_id=1);""")
    db, sessions, go, usage = map(int, pg.split('|'))
    redis = dict(line.split(':', 1) for line in inside('kv', 'redis-cli', 'info').splitlines() if ':' in line)
    row = dict(t=time.time(), phase=state['phase'], elapsed=state['elapsed'], rss_kib=int(raw[0].split()[1]),
               fd=int(raw[1]), established=int(raw[2]), memory=int(raw[3]), cpu_us=int(raw[4].split()[1]),
               disk_free_kib=int(raw[5].split()[3]), pg_bytes=db, pg_sessions=sessions, goroutines=go,
               usage=usage, redis_bytes=int(redis['used_memory']), redis_clients=int(redis['connected_clients']))
    with (out/'resources.jsonl').open('a') as fp:
        print(json.dumps(row), file=fp)
    meta['last_sample'] = row
    if row['disk_free_kib'] < 5*1024**2 or min(shutil.disk_usage(d).free for d in {out.anchor, 'C:/'}) < 6*1024**3:
        raise RuntimeError('storage reserve')
    if row['memory'] > 1280*1024**2 or row['redis_bytes'] > 320*1024**2 or row['fd'] > 5000:
        raise RuntimeError('resource limit')
    result = docker('inspect', '-f', '{{.State.Running}} {{.RestartCount}} {{.State.OOMKilled}}',
                    *[containers[k] for k in ('pg','gateway','kv')])
    if result.splitlines() != ['true 0 false']*3:
        raise RuntimeError('container restart or OOM')
    save()


def power():
    if os.name != 'nt':
        return
    status = (ctypes.c_ubyte * 12)()
    k = ctypes.windll.kernel32
    if not k.GetSystemPowerStatus(ctypes.byref(status)) or status[0] != 1:
        raise RuntimeError('AC power unavailable')
    if not k.SetThreadExecutionState(0x80000001):
        raise RuntimeError('failed to prevent automatic sleep')
    meta['ac_awake'] = True


def monitor():
    deadline = time.monotonic() + (240 if smoke else 43200)
    due = 0
    failures = 0
    started = time.monotonic()
    phase = ''
    while time.monotonic() < deadline:
        power()
        if (out/'STOP').exists():
            raise RuntimeError('operator stop')
        progress = out/'progress.json'
        if progress.exists():
            state = json.loads(progress.read_text())
            if time.time()-progress.stat().st_mtime > 100:
                raise RuntimeError('stale load heartbeat')
            if state['phase'] != phase:
                stage(state['phase'])
                phase = state['phase']
            if time.monotonic() >= due or state['status'] != 'running':
                sampled_at = time.monotonic()
                try:
                    sample(state)
                    failures = 0
                except (RuntimeError, subprocess.TimeoutExpired) as exc:
                    if str(exc) in ('storage reserve', 'resource limit', 'container restart or OOM') or failures >= 2:
                        raise
                    failures += 1
                    print('retry sample', failures, type(exc).__name__, flush=True)
                    time.sleep(3)
                    continue
                due = sampled_at + (9 if smoke else 60)
            if state['status'] != 'running':
                return state
        elif time.monotonic()-started > 90 or docker('inspect', '-f', '{{.State.Running}}', containers['edge']) != 'true':
            raise RuntimeError('driver startup')
        time.sleep(1 if smoke else 10)
    raise RuntimeError('deadline')


def audit(state):
    stage('reconciliation')
    time.sleep(3)
    counts = sql("""SELECT count(*), count(distinct request_id), count(*) FILTER(WHERE account_id=2),
                  count(*) FILTER(WHERE account_id=8),
                  count(*) FILTER(WHERE input_tokens!=176 OR cache_read_tokens!=1024 OR output_tokens!=10 OR actual_cost<=0),
                  coalesce(sum(round(actual_cost,8)),0)=(SELECT 10000-balance FROM users WHERE id=71)
                  FROM usage_logs WHERE api_key_id=1;""")
    meta['audit'] = dict(zip(['logs','distinct','aid2','aid8','invalid','balanced'], counts.split('|')))
    meta['status'] = state['status']
    save()
    if not smoke:
        rows = sql(f"""SELECT row_to_json(t) FROM (
            SELECT extract(epoch from created_at)::bigint ts, cpu_usage_percent cpu,
            memory_used_mb mem, memory_total_mb mem_limit, goroutine_count goroutines,
            db_ok, redis_ok, db_conn_active, db_conn_idle, db_conn_waiting, redis_conn_total,
            redis_conn_idle, concurrency_queue_depth FROM ops_system_metrics
            WHERE window_minutes=1 AND created_at >= to_timestamp({float(state['started'])})
            AND created_at <= to_timestamp({float(state['heartbeat'])}) ORDER BY created_at,id)t""")
        if rows:
            (out/'ops.jsonl').write_text(rows + '\n', encoding='utf-8')


def cleanup():
    failed = []
    for role, cid in reversed(list(containers.items())):
        try:
            owner = docker('inspect', '-f', '{{index .Config.Labels "local.gateway.soak"}}', cid)
            if owner != tag:
                raise RuntimeError('container ownership')
            docker('rm', '-f', '-v', cid)
        except Exception:
            failed.append(role)
    if net:
        try:
            if docker('network','inspect','-f','{{index .Labels "local.gateway.soak"}}',net) != tag:
                raise RuntimeError('network ownership')
            docker('network','rm',net)
        except Exception:
            failed.append('network')
    meta['cleanup_failed'] = failed


try:
    power()
    setup()
    audit(monitor())
except BaseException as exc:
    (out/'STOP').touch()
    meta.update(status='aborted', reason=str(exc)[:1500])
    traceback.print_exc()
finally:
    if meta.get('ac_awake'):
        ctypes.windll.kernel32.SetThreadExecutionState(0x80000000)
        meta['ac_awake'] = False
    cleanup()
    meta['end'] = time.time()
    save()
    print(meta['status'], meta.get('audit'), meta['cleanup_failed'], flush=True)
    from report import render
    verdict = render(out)
    print('PASS' if verdict == '通过' else 'CHECK REPORT', flush=True)
    if verdict != '通过':
        raise SystemExit(1)

