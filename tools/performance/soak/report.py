"""Rebuild a local acceptance report without Docker or API credentials."""
import csv
import json
import math
import statistics
import sys
from datetime import datetime, timezone, timedelta
from pathlib import Path


def stamp(ts):
    return datetime.fromtimestamp(ts, timezone(timedelta(hours=8))).strftime('%Y-%m-%d %H:%M:%S')


def render(path):
    run = json.loads((path/'run.json').read_text())
    progress = path/'progress.json'
    if not progress.exists():
        return '未启动负载'
    state = json.loads(progress.read_text())
    phases = state['phases']
    long = run['mode'] in ('resources', 'long')
    lines = ['# 本地双渠道网关' + ('长稳验收' if long else '短测'), '',
             f"测试编号 {run['run']}，网关 SHA256 为 {run['sha256']}。",
             f"北京时间 {stamp(state['started'])} 至 {stamp(state['heartbeat'])}，负载及观察共 {state['elapsed']:.1f} 秒。",
             '使用真实网关、PostgreSQL 和 Redis，两个本地模拟上游在约 40 ms 后发送首段文本。'
             '缓存命中由固定用量样本提供。结果仅反映本机模拟条件。', '',
             '|阶段|目标 RPS|秒|成功 / 计划|错误|TTFT P50 / P95 / P99 ms|全程 P99 ms|渠道 2 / 8|切换成功 / 注入|',
             '|---|---:|---:|---:|---:|---:|---:|---:|---:|']
    if run['mode'] == 'resources':
        lines[0] = '# 双渠道资源监控专项复验'
    checks = {}
    plan = {name: (secs, rate, fault) for name, secs, rate, fault in state['plan']}
    ok = sum(s['success'] for s in phases.values())
    target = sum(secs*rate for secs, rate, _ in plan.values())
    errors = sum(sum(s['errors'].values()) for s in phases.values())
    completed = (state['status'] == 'finished' and set(phases) == set(plan))
    if run.get('reason'):
        lines.insert(2, '主机控制器曾中断，负载完成情况按独立驱动与逐请求记录核实。详见 run.json。')
    if run.get('recovered'):
        lines.insert(3, '在负载结束后另行恢复对账及资源清理。原始控制器状态保存在 original-run.json。')
    checks['完整运行，计划请求均有记录，实际时长偏差在 2% 或 2 秒以内'] = (
        completed and ok + errors == target and all(
            abs(s['elapsed']-plan[k][0]) <= max(2, plan[k][0]*.02) and
            s['success'] + sum(s['errors'].values()) == s['target'] for k,s in phases.items()))
    checks['各负载阶段成功率至少 99.9%，无压测端丢弃，无损坏的 SSE'] = all(
        s['success'] >= .999*s['target'] and not set(s['errors']).intersection({'load_drop','invalid_sse','unexpected_route'})
        for s in phases.values()) and completed
    checks['各负载阶段首文本 P99 ≤ 500 ms，全程 P99 ≤ 1500 ms'] = completed and all(
        not s['target'] or (s['success'] and s['ttft'][2] <= 500 and s['latency'][2] <= 1500)
        for s in phases.values())
    for name, s in phases.items():
        _, rate, fault = plan[name]
        a, b = [s['providers'].get(i, 0) for i in ('2','8')]
        tt = ' / '.join(map(str, s['ttft'])) or '—'
        total = s['latency'][-1] if s['latency'] else '—'
        lines.append(f"|{name}|{rate}|{s['elapsed']}|{s['success']} / {s['target']}|{sum(s['errors'].values())}|"
                     f"{tt}|{total}|{a} / {b}|{s['switches']} / {s['injected']}|")
        if fault:
            resumed = phases.get(f'recover{fault}', {}).get('providers', {}).get(str(fault), 0)
            if run['mode'] == f'rapid{fault}':
                # A short recovery interval may still be inside the original cooldown.
                resumed = phases.get(f'fail{10-fault}', {}).get('providers', {}).get(str(fault), 0)
            checks[f'渠道 {fault} 故障确有触发，全部切换成功且恢复后重新接流'] = (
                s['injected'] > 0 and s['injected'] == s['switches'] and not s['errors'] and
                not s['providers'].get(str(fault)) and
                resumed > 0)
    lines += ['', f'成功 {ok}，错误 {errors}，计划共 {target} 次。负数路由表示该次上游尝试返回 503。']
    for k, s in phases.items():
        if s['errors']:
            lines.append(f"- {k} 错误明细 {s['errors']}")
    with (path/'requests.csv').open() as fp:
        requests = list(csv.DictReader(fp))
    checks['逐请求记录数、唯一序号与成功数一致'] = (len(requests) == target and
        len(set((r['phase'],r['seq']) for r in requests)) == target and sum(not r['error'] for r in requests) == ok)
    for field, name in [('ttft_ms','首文本'),('total_ms','完整响应')]:
        times = sorted(float(r[field]) for r in requests if not r['error'] and r[field])
        if times:
            quantiles = ' / '.join(str(times[math.ceil(len(times)*q/100)-1]) for q in (50,95,99))
            lines.append(f'- 全部成功请求的{name} P50 / P95 / P99 为 {quantiles} ms。')
    for aid in ('2','8'):
        recovery = [r for r in requests if r['phase'] == 'recover'+aid and r['elapsed_s']]
        resumed = next((r for r in recovery if r['route']==aid and not r['error']), None)
        if resumed:
            delay = float(resumed['elapsed_s'])-float(recovery[0]['elapsed_s'])
            lines.append(f'- 渠道 {aid} 在恢复阶段首次成功接流距该阶段首条完成记录约 {delay:.2f} 秒。')
    audit = run.get('audit', {})
    checks['用量记录唯一，两渠道数量、Token 和余额扣款一致'] = (
        audit.get('logs') == audit.get('distinct') == str(ok) and audit.get('balanced') == 't' and
        audit.get('invalid') == '0' and all(audit.get('aid'+i) == str(sum(s['providers'].get(i, 0)
        for s in phases.values())) for i in ('2','8')))
    lines += ['', '## 数据核对与资源变化', '', f"用量记录 {audit.get('logs')} 条，唯一请求 {audit.get('distinct')} 个，"
              f"Token 或费用异常 {audit.get('invalid')} 条，余额对账{'一致' if audit.get('balanced')=='t' else '未通过或未完成'}。"]
    if audit.get('total'):
        lines.append(f"模拟账单合计与余额扣减分别为 {audit['total']} 和 {audit['debit']}，均为测试数据。")
    ops = path/'ops.jsonl'
    if ops.exists():
        points = [json.loads(line) for line in ops.read_text().splitlines()]
        offset = sum(s['elapsed'] for k,s in phases.items() if k not in ('soak','idle'))
        steady = [r for r in points if 0 <= r['ts'] - state['started'] - offset < plan['soak'][0]]
        good = sum(bool(r['db_ok'] and r['redis_ok']) for r in points)
        lines += ['', '### 网关内置分钟指标', '',
                  f"覆盖 {stamp(points[0]['ts'])} 至 {stamp(points[-1]['ts'])}，共有 {len(points)} 个样本，"
                  f"其中 {good} 个样本的 PostgreSQL 和 Redis 均健康。容器内存与进程 RSS 的统计范围不同。", '',
                  '|指标|最小值|峰值|长稳首小时中位数|长稳末小时中位数|空载末值|',
                  '|---|---:|---:|---:|---:|---:|']
        if len(steady) >= 120:
            for key,title in [('mem','容器内存 MiB'),('goroutines','Go 协程'),
                              ('redis_conn_total','网关 Redis 连接池'),('cpu','容器 CPU %')]:
                values = [r[key] for r in points if r[key] is not None]
                a = statistics.median(r[key] for r in steady[:60] if r[key] is not None)
                b = statistics.median(r[key] for r in steady[-60:] if r[key] is not None)
                lines.append(f"|{title}|{min(values)}|{max(values)}|{a}|{b}|{values[-1]}|")
        lines += ['', '### 主机外部采样', '']
    sample_file = path/'resources.jsonl'
    rows = [json.loads(r) for r in sample_file.read_text().splitlines()] if sample_file.exists() else []
    stable = [r for r in rows if r['phase']=='soak']
    if rows:
        last = rows[-1]
        lines += ['', f"外部资源采样从 {stamp(rows[0]['t'])} 至 {stamp(last['t'])}。"
                  "下表的末个样本仅表示最后一次可用读数。"]
        if long and state['elapsed'] - last['elapsed'] > 150:
            lines.append('**外部采样未覆盖测试末段，缺失部分未插值。**')
        start_soak = sum(s['elapsed'] for k, s in phases.items() if k not in ('soak','idle'))
        end_soak = start_soak + plan.get('soak', (0,))[0]
        first_hour = [r for r in stable if start_soak <= r['elapsed'] < start_soak+3600]
        last_hour = [r for r in stable if end_soak-3600 <= r['elapsed'] <= end_soak]
        lines += ['', '|指标|首个样本|峰值|末个样本|长稳首小时中位数|长稳末小时中位数|',
                  '|---|---:|---:|---:|---:|---:|']
        for key, label, unit, budget in [
            ('rss_kib','网关 RSS MiB',1024,128), ('fd','文件描述符',1,64),
            ('established','TCP 已建立连接',1,64), ('goroutines','协程数',1,100),
            ('pg_sessions','数据库连接',1,30), ('redis_clients','Redis 客户端',1,64),
            ('redis_bytes','Redis MiB',1048576,None), ('pg_bytes','数据库 MiB',1048576,None)]:
            values = [r[key]/unit for r in rows]
            start = end = '—'
            if long and len(first_hour) >= 50:
                start = round(statistics.median(r[key]/unit for r in first_hour),2)
            if long and len(last_hour) >= 50:
                end = round(statistics.median(r[key]/unit for r in last_hour),2)
            if long and budget:
                checks[f'{label} 末小时中位数增量 ≤ {budget}'] = (
                    start != '—' and end != '—' and end-start <= budget and start > 0)
            lines.append(f'|{label}|{values[0]:.2f}|{max(values):.2f}|{values[-1]:.2f}|{start}|{end}|')
        cpu = [(b['cpu_us']-a['cpu_us'])/(b['t']-a['t'])/10000 for a,b in zip(rows,rows[1:]) if b['t']>a['t']]
        if cpu:
            lines += ['', f'网关采样区间 CPU 使用率峰值 {max(cpu):.2f}%（单核为 100%），共 {len(rows)} 个资源样本。']
    if long:
        checks['长稳资源样本不少于 440 个，采样间隔不超过 150 秒'] = len(stable)>=440 and (
            rows[0]['elapsed'] <= 150 and state['elapsed']-rows[-1]['elapsed'] <= 150) and all(
            b['t']-a['t']<150 for a,b in zip(rows,rows[1:]))
        first = [r for r in requests if r['phase']=='soak' and not r['error']]
        if first:
            def p99(items):
                return sorted(float(r['ttft_ms']) for r in items)[math.ceil(len(items)*.99)-1]
            a, b = p99(first[:7200]), p99(first[-7200:])
            lines += [f'长稳前后各 7200 条成功请求的 TTFT P99 分别为 {a} ms 和 {b} ms。']
            checks['长稳末段 TTFT P99 增量不超过 50 ms 或初段的 50%（取较大值）'] = b-a <= max(50, a*.5)
    if run['mode'] == 'resources':
        checks['长稳和空载阶段都完成采样'] = (len([r for r in rows if r['phase']=='idle']) >= 12
                                     and len(stable) >= 440)
        checks['内置监控连续且 PostgreSQL 与 Redis 均健康'] = (ops.exists() and len(points) >= 499
            and good == len(points) and all(0 < b['ts']-a['ts'] <= 90 for a,b in zip(points,points[1:])))
    checks['测试容器和内部网络清理完成'] = run.get('cleanup_failed') == []
    status = '通过' if all(checks.values()) else '未通过全部门槛' if completed else '未完成'
    if completed and run.get('recovered') and rows and state['elapsed'] - last['elapsed'] > 150:
        lines.insert(2, f"长稳阶段外部采样 {len(stable)} 个，最后约 {(state['elapsed']-last['elapsed'])/60:.1f} 分钟缺少外部资源记录（含空载观察）。"
                     "未用网关内置指标替代原定验收门槛。")
    lines.insert(2, f'**{status}**　以下门槛为本机实验设定。')
    lines += ['', '## 判定明细', ''] + [f"- {'通过' if v else '未达标或缺少证据'}　{k}" for k,v in checks.items()]
    (path/'report.md').write_text('\n'.join(lines)+'\n', encoding='utf-8')
    (path/'verdict.json').write_text(json.dumps(dict(status=status, checks=checks), ensure_ascii=False, indent=2), encoding='utf-8')
    return status


if __name__ == '__main__':
    print(render(Path(sys.argv[1])))

