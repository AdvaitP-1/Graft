"""Read loopback Go metrics from manager network namespaces in the single-node lab."""

import subprocess
from pathlib import Path

METRICS = {
    "go_gc_heap_live_bytes": "live_heap_bytes",
    "go_gc_cycles_total_gc_cycles_total": "collections",
    "go_goroutines": "goroutines",
    "process_resident_memory_bytes": "rss_bytes",
}


def parse_metrics(text):
    sample = {}
    for line in text.splitlines():
        name, _, value = line.partition(" ")
        if name in METRICS:
            sample[METRICS[name]] = int(float(value))
    missing = set(METRICS.values()) - sample.keys()
    if missing:
        raise ValueError(f"missing manager metrics: {sorted(missing)}")
    return sample


def manager_metrics(replicas):
    by_pod = {key.split("/")[1].replace("-", "_"): key for key in replicas}
    samples = {}
    for pid in subprocess.check_output(["pgrep", "-x", "manager"], text=True, timeout=5).split():
        cgroup = Path("/proc", pid, "cgroup").read_text()
        key = next((key for uid, key in by_pod.items() if f"-pod{uid}.slice/" in cgroup), None)
        if key is None:
            continue
        if key in samples:
            raise RuntimeError(f"multiple manager processes for {key}")
        text = subprocess.check_output([
            "nsenter", "-t", pid, "-n", "curl", "-fsS", "--noproxy", "*",
            "http://127.0.0.1:8080/metrics",
        ], text=True, timeout=5)
        samples[key] = parse_metrics(text)
    if samples.keys() != replicas.keys():
        raise RuntimeError("manager processes do not match kubelet samples")
    return samples
