"""Offline, reproducible component comparisons; never calls real providers."""
import argparse
import datetime
import hashlib
import json
from pathlib import Path
import re
import statistics
import subprocess

ROOT = Path(__file__).resolve().parents[2]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    out = args.output or ROOT / "output" / "performance" / datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
    out.mkdir(parents=True, exist_ok=False)
    sources = list((ROOT / "backend/internal/service").glob("*scan*.go"))
    sources += [ROOT / "backend/internal/service/gateway_anthropic_passthrough.go"]
    sources += list((ROOT / "backend/internal/service").glob("gateway_request*.go"))
    sources += [ROOT / "backend/go.mod", ROOT / "backend/go.sum", ROOT / "backend/internal/pkg/gatewaytiming/timing.go", ROOT / "backend/internal/config/config.go"]
    sources += list((ROOT / "backend/internal/repository").glob("http_upstream*.go"))
    sources += [Path(__file__)]
    hashes = {str(p.relative_to(ROOT)): hashlib.sha256(p.read_bytes()).hexdigest() for p in sources}
    (out / "source-sha256.json").write_text(json.dumps(hashes, indent=2), encoding="utf-8")
    base = ["docker", "run", "--rm", "--network", "none", "-e", "GATEWAY_LOCAL_PERF=1", "-e", "GOMAXPROCS=2",
            "-v", f"{(ROOT / 'backend').as_posix()}:/src:ro", "-v", "ai-gateway-test-gomod:/go/pkg/mod",
            "-v", "ai-gateway-test-gobuild:/root/.cache/go-build", "-w", "/src", "golang:1.27.4-alpine"]
    jobs = {
        "environment": ["sh", "-c", "go version; uname -a; cat /proc/cpuinfo | head -25"],
        "parity": ["go", "test", "-tags", "unit", "./internal/service", "-run", "TestSSEUsageScanParity|TestOpenAIReasoningScanEquivalent|TestParseGatewayRequestMatchesLegacy|TestParseGatewayRequestValidatedMatchesValidatingPath", "-count=1", "-timeout=120s", "-v"],
        "microbench": ["go", "test", "-tags", "unit", "./internal/service", "-run", "^$", "-bench", "^(BenchmarkSSEUsageScan|BenchmarkOpenAIReasoningValidation|BenchmarkParseGatewayRequestScan)$", "-benchmem", "-benchtime=200ms", "-count=5", "-timeout=240s"],
        "pool": ["go", "test", "-tags", "unit", "./internal/repository", "-run", "^TestLocalPoolPerformance$", "-count=1", "-timeout=120s", "-v"],
    }
    for name, command in jobs.items():
        print(f"Running {name}", flush=True)
        with (out / f"{name}.log").open("w", encoding="utf-8") as log:
            result = subprocess.run(base + command, stdout=log, stderr=subprocess.STDOUT, text=True)
        if result.returncode:
            raise SystemExit(f"{name} failed ({result.returncode}); inspect {out / (name + '.log')}")
    benches = {}
    for line in (out / "microbench.log").read_text().splitlines():
        match = re.match(r"(Benchmark\S+)-\d+\s+\d+\s+([\d.]+) ns/op.*?([\d.]+) B/op\s+([\d.]+) allocs/op", line)
        if match:
            benches.setdefault(match[1], []).append([float(v) for v in match.groups()[1:]])
    if not benches or any(len(values) != 5 for values in benches.values()):
        raise SystemExit("Incomplete microbench output")
    medians = {name: {"ns_op": statistics.median(v[0] for v in rows), "B_op": statistics.median(v[1] for v in rows), "allocs_op": statistics.median(v[2] for v in rows), "raw": rows} for name, rows in benches.items()}
    comparisons = []
    for name, values in medians.items():
        suffix = name.rsplit("/", 1)[-1]
        target = {"baseline": "optimized", "Legacy": "RootWalk", "legacy": "scan"}.get(suffix)
        if target:
            other = name.rsplit("/", 1)[0] + "/" + target
            new = medians[other]
            comparisons.append({"case": name.rsplit("/", 1)[0], "baseline_ns": values["ns_op"], "current_ns": new["ns_op"], "reduction_percent": 100*(1-new["ns_op"]/values["ns_op"])})
    pool = [json.loads(line.split("PERF_RESULT ", 1)[1]) for line in (out / "pool.log").read_text().splitlines() if "PERF_RESULT " in line]
    if len(pool) != 18 or any(row["errors"] for row in pool):
        raise SystemExit("Incomplete or failed pool results")
    report = {"scope": "offline component comparison, not full gateway or real provider TTFT", "GOMAXPROCS": 2, "benchmarks": medians, "comparisons": comparisons, "pool": pool}
    (out / "summary.json").write_text(json.dumps(report, indent=2), encoding="utf-8")
    lines = ["# 本地性能对照结果", "", "网络禁用；合成请求、函数级微基准及 HTTPUpstream 本地 HTTP/1.1 SSE 负载。不是完整网关端到端或真实供应商测试。", "", "## 解析微基准", "", "五次中位数；负下降率表示回退。主解析比较使用含校验 scan，scan_validated 仅单列原始结果，不混作等价收益。", "", "| 场景 | 旧版 ns/op | 当前 ns/op | 下降 |", "|---|---:|---:|---:|"]
    for row in comparisons:
        lines.append(f"| {row['case']} | {row['baseline_ns']:.1f} | {row['current_ns']:.1f} | {row['reduction_percent']:.2f}% |")
    lines += ["", "## 连接池负载", "", "每格三轮、每轮192次；轮换新旧顺序。稳定/变化为串行，并行为8个闭环worker；不模拟固定到达率。首次连接计入，无预热。服务端首次数据前等待2ms，末尾再等待1ms。首数据是响应体首字节，不是模型token。", "", "| 场景/模式 | TCP连接数（三轮） | 复用率 | 首数据 P50 ms | 各轮 P99 中位数 ms | 连接获取 P99 ms | 请求/s |", "|---|---|---:|---:|---:|---:|---:|"]
    for scenario in ("stable", "changing", "parallel"):
        for mode in ("legacy", "independent"):
            rows = [r for r in pool if r["scenario"] == scenario and r["mode"] == mode]
            median = lambda key: statistics.median(r[key] for r in rows)
            lines.append(f"| {scenario}/{mode} | {','.join(str(r['connections']) for r in rows)} | {100*median('reused')/192:.2f}% | {median('first_data_p50_ms'):.3f} | {median('first_data_p99_ms'):.3f} | {median('connection_wait_p99_ms'):.3f} | {median('requests_per_second'):.1f} |")
    lines += ["", "所有负载请求错误数为0；逐轮数值和微基准分配量见 summary.json。连接获取包含新建连接耗时，不能当作纯排队时间。", "", "尚未覆盖完整鉴权/调度/计费、HTTP/2、TLS指纹性能、多账号真实缓存收益、CPU/内存长稳态及线上P99。短测中未报错不代表生产错误率为零。"]
    (out / "README.md").write_text("\n".join(lines)+"\n", encoding="utf-8")
    print(f"Completed: {out}", flush=True)


if __name__ == "__main__":
    main()
