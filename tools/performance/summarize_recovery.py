"""Summarize load/recovery separately without treating memory retention as a leak."""
import argparse,json,re,statistics
from pathlib import Path

def memory_mib(text):
    number,unit=re.fullmatch(r'([\d.]+)([A-Za-z]+)',text.split('/')[0].strip()).groups()
    return float(number)*{'B':1/1048576,'KiB':1/1024,'MiB':1,'GiB':1024,'kB':1000/1048576,'MB':1000000/1048576,'GB':1000000000/1048576}[unit]

def summarize(path):
    results=json.loads((path/'results.json').read_text())
    cleanup=json.loads((path/'cleanup.json').read_text())
    rows=[json.loads(line) for line in (path/'resources.jsonl').read_text().splitlines()]
    report={'status':results['status'],'billing_verified':results.get('billing_verified',False),'cleanup_ok':all(x=='removed' for x in cleanup.values()),'load':results.get('sustained'),'phases':{}}
    for phase in ('load','recovery'):
        group=[r for r in rows if r.get('phase','load')==phase]
        if not group:continue
        cpu=[float(r['CPUPerc'].rstrip('%')) for r in group];mem=[memory_mib(r['MemUsage']) for r in group];conn=[r['tcp_states'].get('01',0) for r in group]
        report['phases'][phase]={'samples':len(group),'cpu_median_percent':statistics.median(cpu),'cpu_max_percent':max(cpu),'memory_first_mib':mem[0],'memory_last_mib':mem[-1],'memory_max_mib':max(mem),'established_first':conn[0],'established_last':conn[-1],'established_max':max(conn)}
    (path/'recovery-report.json').write_text(json.dumps(report,indent=2),encoding='utf-8')
    lines=['# 持续负载与停载恢复','','采集临时网关容器资源；本地模拟上游、8个闭环worker，每请求完成后等待250ms。','', '|阶段|采样数|CPU中位数%|内存首→末 MiB|ESTABLISHED首→末|','|---|---:|---:|---:|---:|']
    for phase,s in report['phases'].items():lines.append(f"|{phase}|{s['samples']}|{s['cpu_median_percent']:.2f}|{s['memory_first_mib']:.2f} → {s['memory_last_mib']:.2f}|{s['established_first']} → {s['established_last']}|")
    lines+=['','完整逐请求数据、采样与费用在同目录JSON/JSONL中。停载期间无新增压测请求，网关后台任务继续运行。内存保留可能来自堆与缓存，不直接等于泄漏；连接数覆盖数据库、Redis及上下游，不能归因为单一连接池。','', '这是一轮短时恢复观察，不证明长期无泄漏、容量上限或真实模型性能。需多轮同配置与更长窗口进一步确认。']
    (path/'README.md').write_text('\n'.join(lines),encoding='utf-8')
    return report
if __name__=='__main__':
    p=argparse.ArgumentParser();p.add_argument('directory',type=Path);args=p.parse_args();print(json.dumps(summarize(args.directory),indent=2))
