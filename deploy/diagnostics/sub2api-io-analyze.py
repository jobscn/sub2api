#!/usr/bin/env python3
"""Summarize the Sub2API Linux sampler's numeric NDJSON, offline."""
import argparse
import datetime
import json
import math
import re
import statistics
import sys

MIB = 1024 ** 2
DISK = ("read_ios", "read_sectors_512B", "read_ms", "write_ios",
        "write_sectors_512B", "write_ms", "in_flight", "io_ms", "weighted_io_ms")
ROLES = ("app", "db", "proxy")
ROLE_LABELS = {"app": "Sub2API", "db": "PostgreSQL", "proxy": "反向代理"}


def obj(value):
    return value if isinstance(value, dict) else {}


def number(value):
    if type(value) is int and 0 <= value <= 2**64 - 1:
        return value
    if type(value) is float and 0 <= value < 1e20 and math.isfinite(value):
        return value
    return None


def diff(old, new):
    old, new = number(old), number(new)
    return new - old if old is not None and new is not None and new >= old else None


def pairs(a, b):
    return ((k, v, b[k]) for k, v in a.items() if k in b)


def timestamp(value):
    if not isinstance(value, str):
        return None
    try:
        date = datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    if date.tzinfo is None:
        return None
    return date.astimezone(datetime.timezone.utc).isoformat(timespec="milliseconds")


def read_trace(paths):
    samples, warnings = [], {"malformed": 0, "headers": 0, "duplicates": 0}
    columns, cadence, boundary = DISK, None, False
    metadata_boot, metadata_segment = None, None
    def marker(value):
        return value if type(value) in (int, str) else None
    for path in paths:
        with open(path, encoding="utf-8") as stream:
            for line in stream:
                try:
                    item = obj(json.loads(line))
                except (ValueError, RecursionError):
                    warnings["malformed"] += 1
                    continue
                if "schema" in item:
                    if type(item["schema"]) is not int or item["schema"] != 1:
                        raise ValueError("不支持的采样格式版本")
                    declared = item.get("diskstats_columns")
                    if declared != list(DISK):
                        if not (isinstance(declared, list) and all(isinstance(c, str) for c in declared)
                                and set(DISK).issubset(declared) and len(declared) == len(set(declared))):
                            raise ValueError("无法识别磁盘计数列")
                    columns = tuple(declared)
                    cadence = number(item.get("interval_s")) or None
                    metadata_boot = marker(item.get("boot_id"))
                    metadata_segment = marker(item.get("segment"))
                    boundary = bool(samples)
                    warnings["headers"] += 1
                    continue
                if item.get("event") in ("capture_started", "capture_ended", "ssh_disconnected", "new_boot") and "elapsed_s" not in item:
                    if samples and item["event"] in ("ssh_disconnected", "new_boot"):
                        boundary = True
                    continue
                if "utc" not in item and "elapsed_s" not in item:
                    # A future summary/footer is not a sample.
                    if not ("type" in item or "summary" in item):
                        warnings["malformed"] += 1
                    continue
                elapsed, utc = number(item.get("elapsed_s")), timestamp(item.get("utc"))
                if elapsed is None or utc is None:
                    warnings["malformed"] += 1
                    continue
                boot = marker(item.get("boot_id", metadata_boot))
                segment = marker(item.get("segment", metadata_segment))
                previous = samples[-1] if samples else None
                identity = (boot, segment)
                prior_identity = (previous["boot_marker"], previous["segment_marker"]) if previous else (None, None)
                transition = any(x != y and x is not None and y is not None for x, y in zip(identity, prior_identity))
                if previous and not transition and (previous["elapsed_s"], previous["utc"]) == (elapsed, utc):
                    warnings["duplicates"] += 1
                    # A new segment header followed by a repeated boundary sample is seamless.
                    boundary = False
                    continue
                # Keep only the enumerated numeric schema. Later logic does not emit arbitrary strings.
                sample = {k: item[k] for k in ("mem_kib", "vm", "psi_memory", "psi_io", "disk", "roles",
                                              "sample_ms", "skipped_intervals") if k in item}
                sample.update(utc=utc, elapsed_s=elapsed, columns=columns, cadence=cadence,
                              boundary=boundary or transition, boot_marker=boot, segment_marker=segment)
                boundary = False
                samples.append(sample)
    return samples, warnings


def role_io(a, b):
    """One matching device and one scope, never sum cgroup or PID layers."""
    x, y = obj(a.get("io")), obj(b.get("io"))
    out = {}
    for dev, before, after in pairs(x, y):
        if not re.fullmatch(r"[0-9]+:[0-9]+", dev):
            continue
        v = diff(obj(before).get("rbytes"), obj(after).get("rbytes"))
        if v is not None:
            out[dev] = v
    return out


def pressure(a, b, name, dt):
    old = obj(obj(a.get(name)).get("some")).get("total")
    new = obj(obj(b.get(name)).get("some")).get("total")
    v = diff(old, new)
    return min(100, v / dt / 10000) if v is not None else None


def host_disk(a, b, dt):
    """Compute each device independently: a parent/partition or stacked pair can represent the same I/O."""
    if a["columns"] != b["columns"]:
        return {}
    out = {}
    for dev, old, new in pairs(obj(a.get("disk")), obj(b.get("disk"))):
        if not re.fullmatch(r"[A-Za-z0-9_.-]{1,40}", dev) or not isinstance(old, list) or not isinstance(new, list):
            continue
        x, y = [dict(zip(a["columns"], v)) for v in (old, new)]
        counters = {k: diff(x.get(k), y.get(k)) for k in DISK if k != "in_flight"}
        if any(counters[k] is None for k in ("read_ios", "read_sectors_512B", "io_ms")):
            continue
        out[dev] = {
            "iops": counters["read_ios"] / dt,
            "mib_s": counters["read_sectors_512B"] * 512 / dt / MIB,
            "busy": min(100, counters["io_ms"] / dt / 10),
        }
    return out


def analyze(samples):
    positive = [b["elapsed_s"] - a["elapsed_s"] for a, b in zip(samples, samples[1:])
                if b["elapsed_s"] > a["elapsed_s"] and not b["boundary"]]
    inferred = statistics.median(positive) if positive else 1
    intervals, skipped, resets = [], 0, 0
    segment = 0
    last_reported_skips = None
    for a, b in zip(samples, samples[1:]):
        dt = b["elapsed_s"] - a["elapsed_s"]
        cadence = b["cadence"] or inferred
        skip_count = number(b.get("skipped_intervals"))
        gap = (dt > max(cadence * 1.75, cadence + 0.5))
        # Reports emitted by different sampler versions can use an interval count or a cumulative count.
        # Time gaps are always checked independently; counter increments provide extra evidence.
        gap = gap or (skip_count is not None and skip_count > 0 and skip_count != last_reported_skips)
        last_reported_skips = skip_count
        if b["boundary"] or dt <= 0 or b["utc"] < a["utc"]:
            segment += 1
            resets += 1
            continue
        if gap:
            segment += 1
            skipped += 1
            continue
        before, after = obj(a.get("vm")), obj(b.get("vm"))
        vm = {k: diff(before.get(k), after.get(k)) for k in ("workingset_refault_file", "pgmajfault", "oom_kill", "pswpin", "pswpout")}
        if any(number(before.get(k)) is not None and number(after.get(k)) is not None and v is None for k, v in vm.items()):
            segment += 1
            resets += 1
            continue
        ar, br = obj(a.get("roles")), obj(b.get("roles"))
        cgroup = {}
        for k in ROLES:
            prev, nxt = obj(ar.get(k)), obj(br.get(k))
            identity_changed = any(prev.get(key) != nxt.get(key) for key in
                                   ("pid", "main_pid", "pid_start_ticks", "generation", "cgroup_generation")
                                   if key in prev and key in nxt)
            cgroup[k] = {} if identity_changed else role_io(prev, nxt)
        app_a, app_b = obj(ar.get("app")), obj(br.get("app"))
        def app_anon(r):
            n = number(obj(r.get("memory_stat")).get("anon"))
            if n is not None:
                return n
            n = number(obj(r.get("main_pid_mem_kib")).get("RssAnon"))
            return n * 1024 if n is not None else None
        anon_a, anon_b = app_anon(app_a), app_anon(app_b)
        am, bm = obj(a.get("mem_kib")), obj(b.get("mem_kib"))
        avail_a, avail_b = number(am.get("MemAvailable")), number(bm.get("MemAvailable"))
        total = number(bm.get("MemTotal"))
        intervals.append(dict(t=b["utc"], start=a["utc"], dt=dt, segment=segment,
                              memory_psi=pressure(a, b, "psi_memory", dt),
                              io_psi=pressure(a, b, "psi_io", dt),
                              disks=host_disk(a, b, dt), vm=vm,
                              avail_start=avail_a, avail=avail_b, total=total,
                              anonymous_start=anon_a, anonymous=anon_b,
                              role_io=cgroup))
    return intervals, {"gaps": skipped, "resets": resets}


def sustained(rows, predicate):
    """First run of >=3 aligned intervals totaling >=3s; one spike cannot qualify."""
    seq = []
    for r in rows:
        if seq and r["segment"] != seq[-1]["segment"]:
            seq = []
        if not predicate(r):
            seq = []
            continue
        seq.append(r)
        if len(seq) >= 3 and sum(x["dt"] for x in seq) >= 3:
            return seq
    return []


def evidence(rows):
    refaults = [r["vm"]["workingset_refault_file"] / r["dt"] for r in rows
                if r["vm"]["workingset_refault_file"] is not None]
    # Robust floors reduce sensitivity to idle noise; these are diagnostic markers, not alarms.
    refault_floor = max(64, 3 * statistics.median(refaults)) if refaults else 64
    devs = sorted({dev for r in rows for dev in r["disks"]})
    aligned = []
    for dev in devs:
        def qualifies(r):
            v, d = r["vm"], r["disks"].get(dev, {})
            low = r["avail"] is not None and r["total"] and r["avail"] <= max(128 * 1024, 0.12 * r["total"])
            read = d.get("busy", 0) >= 70 and (d.get("iops", 0) >= 100 or d.get("mib_s", 0) >= 8)
            refault = v["workingset_refault_file"] is not None and v["workingset_refault_file"] / r["dt"] >= refault_floor
            return low and read and refault
        run = sustained(rows, qualifies)
        if run:
            aligned.append((run[0]["start"], dev, run[-1]["t"]))
    role_evidence = []
    for role in ("db", "proxy"):
        role_devs = sorted({dev for r in rows for dev in r["role_io"][role]})
        for dev in role_devs:
            def qualifies(r):
                group = r["role_io"]
                if any(dev not in group[k] for k in ROLES):
                    return False
                n = group[role][dev]
                total = sum(group[k][dev] for k in ROLES)
                peers = any(d["busy"] >= 70 and (d["iops"] >= 100 or d["mib_s"] >= 8)
                            for d in r["disks"].values())
                return peers and total > 0 and n >= 4 * MIB * r["dt"] and n / total >= 0.7
            run = sustained(rows, qualifies)
            if run:
                role_evidence.append((run[0]["start"], role, dev, run[-1]["t"]))
    return min(aligned, default=None), min(role_evidence, default=None), refault_floor


def render(samples, warnings, rows, loss):
    label = "## Sub2API I/O 离线分析"
    if not samples:
        return label + "\n\n没有有效采样。"
    note = "（没有采样头，按 schema 1 的固定磁盘列顺序解读）" if not warnings["headers"] else ""
    lines = [label, "",
             "- 时段（UTC）：%s 至 %s；有效样本 %d，连续区间 %d。%s" %
             (samples[0]["utc"], samples[-1]["utc"], len(samples), len(rows), note)]
    if warnings["malformed"] or warnings["duplicates"] or loss["gaps"] or loss["resets"]:
        lines.append("- 已排除间隔过大/漏采 %d 处、重启/时间倒退/计数器重置 %d 处、坏行 %d 条、重复样本 %d 条；不跨缺口算速率。" %
                     (loss["gaps"], loss["resets"], warnings["malformed"], warnings["duplicates"]))
    mem = [(number(obj(s.get("mem_kib")).get("MemAvailable")), s["utc"]) for s in samples]
    mem = [v for v in mem if v[0] is not None]
    if mem:
        n, t = min(mem)
        lines.append("- 主机可用内存最低 %.0f MiB（%s）。" % (n / 1024, t))
    app = []
    for s in samples:
        data = obj(obj(s.get("roles")).get("app"))
        rss = number(obj(data.get("main_pid_mem_kib")).get("VmRSS"))
        if rss is not None:
            app.append((rss, s["utc"]))
    if app:
        n, t = max(app)
        lines.append("- Sub2API 主进程 RSS 峰值 %.0f MiB（%s）；不等同于 Go 活跃堆或容器总内存。" % (n / 1024, t))
    if rows:
        disks = [(d["busy"], d["iops"], d["mib_s"], dev, r["t"]) for r in rows for dev, d in r["disks"].items()]
        if disks:
            util, iops, bandwidth, dev, t = max(disks)
            lines.append("- 单设备最忙：%s %0.1f%%，同窗读 %.0f IOPS / %.1f MiB/s（%s）；设备不相加。" %
                         (dev, util, iops, bandwidth, t))
        counts = [r["vm"]["oom_kill"] for r in rows if r["vm"]["oom_kill"] is not None]
        if any(counts):
            lines.append("- 采样区间看到系统 OOM kill 计数增加 %d；这些数字不指认被杀进程。" % sum(counts))
        swap = [[r["vm"][k] for r in rows if r["vm"][k] is not None] for k in ("pswpin", "pswpout")]
        if all(swap):
            lines.append("- 有效区间 Swap 换入/换出累计 %d / %d 页。" % tuple(map(sum, swap)))
        for name, title in (("memory_psi", "内存"), ("io_psi", "I/O")):
            vals = [r[name] for r in rows if r[name] is not None]
            if vals:
                lines.append("- %s PSI some 单区间最高 %.1f%%。" % (title, max(vals)))
    aligned, dominant, floor = evidence(rows)
    if aligned:
        start, device, stop = aligned
        lines.append("- 首段低可用内存、文件页重读和高读盘重合：%s 至 %s（%s，重读阈值 %.0f 页/秒）。支持内存压力参与，但不能据此判定是哪一个进程或谁先触发。" %
                     (start, stop, device, floor))
    if dominant:
        start, role, dev, stop = dominant
        lines.append("- 首段 %s 在已监测的三个容器中占该 cgroup 设备读字节的主要份额（≥70%%）：%s 至 %s（设备 %s）。不等于占宿主机全部 I/O，也不证明是根因。" %
                     (ROLE_LABELS[role], start, stop, dev))
    if not aligned and not dominant:
        lines.append("- 证据不足：未捕获持续重合的内存/重读/磁盘信号，也没有足够的容器同设备数据指认主要读方。")
    lines += ["", "注：速率按单调时钟和累计计数差计算。主机磁盘层与容器/进程层不相加；缺失或重置不是零，采样窗口之外不能归因。"]
    return "\n".join(lines)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("path", nargs="+", help="sampler JSONL paths from oldest to newest")
    args = ap.parse_args(argv)
    try:
        samples, warnings = read_trace(args.path)
        rows, loss = analyze(samples)
        print(render(samples, warnings, rows, loss))
        return 0 if samples else 2
    except (OSError, ValueError) as err:
        print("无法分析：" + (err.strerror if isinstance(err, OSError) else str(err)), file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
