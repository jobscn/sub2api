#!/usr/bin/env python3
"""Read-only Linux sampler. Outputs one NDJSON object per sample to stdout."""
import argparse
import datetime
import hashlib
import os
import signal
import stat
import json
import pathlib
import re
import subprocess
import sys
import time

ap = argparse.ArgumentParser(description=__doc__)
ap.add_argument("--duration", type=int, default=1200, help="seconds, 1–1800")
ap.add_argument("--interval", type=float, default=1, help="sample cadence, 1–60 seconds")
ap.add_argument("--app", default=None)
ap.add_argument("--db", default=None)
ap.add_argument("--proxy", default=None)
ap.add_argument("--host-only", action="store_true")
ap.add_argument("--ring", action="store_true", help="temporary 2 MiB server-side secondary rolling log")
ap.add_argument("--clean", action="store_true", help="remove only this user's sampler rolling log files")
a = ap.parse_args()
if not 1 <= a.duration <= 1800 or not 1 <= a.interval <= 60:
    ap.error("duration must be 1–1800; interval must be 1–60")
names = {"app": a.app, "db": a.db, "proxy": a.proxy}
if not all(n is None or re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", n) for n in names.values()):
    ap.error("invalid Docker container name")
cgroot = pathlib.Path("/sys/fs/cgroup")
ring_dir = pathlib.Path("/tmp") / ("sub2api-io-" + str(os.geteuid()))
ring_names = ("sample.ndjson", "sample.prev.ndjson")
ring_limit = 1024**2
ring = None
ring_written = 0
header_line = ""
ring_lock = None

def open_ring_dir():
    import fcntl
    ring_dir.mkdir(mode=0o700, exist_ok=True)
    info = ring_dir.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077:
        raise PermissionError("unsafe sampler directory")
    lockfd = os.open(ring_dir / "lock", os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
    lockstat = os.fstat(lockfd)
    if not stat.S_ISREG(lockstat.st_mode) or lockstat.st_uid != os.geteuid() or lockstat.st_nlink != 1:
        os.close(lockfd)
        raise PermissionError("unsafe sampler lock")
    fcntl.flock(lockfd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    return lockfd

def prune_ring(all_files=False):
    for name in ring_names:
        f = ring_dir / name
        try:
            st = f.lstat()
            if stat.S_ISREG(st.st_mode) and st.st_uid == os.geteuid() and st.st_nlink == 1 and (
                    all_files or time.time() - st.st_mtime >= 86400):
                f.unlink()
        except FileNotFoundError:
            continue

def start_ring():
    global ring, ring_written
    if ring is not None:
        ring.close()
        old = ring_dir / ring_names[0]
        old.replace(ring_dir / ring_names[1])
    fd = os.open(ring_dir / ring_names[0], os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    ring = os.fdopen(fd, "w", encoding="ascii", buffering=1)
    ring.write(header_line)
    ring_written = len(header_line)

def read(p):
    try:
        with pathlib.Path(p).open("r", encoding="ascii", errors="replace") as f:
            return f.read(65536)
    except OSError:
        return ""

def fields(s, keys):
    out = {}
    for l in s.splitlines():
        ss = l.replace(":", " ").split()
        if len(ss) > 1 and ss[0] in keys and ss[1].isdigit():
            out[ss[0]] = int(ss[1])
    return out

def pressure(path):
    out = {}
    for line in read(path).splitlines():
        head, *rest = line.split()
        if head in ("some", "full"):
            out[head] = {}
            for item in rest:
                k, v = item.split("=", 1)
                out[head][k] = float(v) if "." in v else int(v)
    return out

def blkio():
    out = {}
    for line in read("/proc/diskstats").splitlines():
        p = line.split()
        if len(p) >= 14 and not p[2].startswith(("loop", "ram", "sr")):
            out[p[2]] = [int(p[i]) for i in (3, 5, 6, 7, 9, 10, 11, 12, 13)]
    return out

def lookup():
    if a.host_only:
        return {}
    explicit = {role: name for role, name in names.items() if name}
    try:
        if len(explicit) < len(names):
            listing = subprocess.run(["docker", "ps", "--format", "{{.Names}} {{.Image}}"],
                                     capture_output=True, text=True, timeout=0.6, check=False)
            kinds = {"app": r"(?:^|/)sub2api(?::|@|$)", "db": r"(?:^|/)postgres(?:ql)?(?::|@|$)",
                     "proxy": r"(?:^|/)openresty(?::|@|$)"}
            for role, pattern in kinds.items():
                matches = [name for name, image in (l.split(maxsplit=1) for l in listing.stdout.splitlines()
                           if len(l.split(maxsplit=1)) == 2) if re.search(pattern, image, re.I)]
                if role not in explicit and len(matches) == 1:
                    explicit[role] = matches[0]
        if not explicit:
            return {}
        p = subprocess.run(["docker", "inspect", "--type", "container", "--format", "{{.Name}} {{.State.Pid}}",
                            *explicit.values()], capture_output=True, text=True, timeout=0.6, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return {}
    by_name = {}
    for line in p.stdout.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[1].isdigit() and int(parts[1]) > 0:
            by_name[parts[0].lstrip("/")] = parts[1]
    result = {}
    for role, name in explicit.items():
        pid = by_name.get(name)
        if not pid:
            continue
        ctl = next((l[3:] for l in read(f"/proc/{pid}/cgroup").splitlines() if l.startswith("0::/")), "")
        path = cgroot / ctl.lstrip("/") if ctl and ".." not in ctl.split("/") else None
        result[role] = (pid, path)
    return result


def cgroup_io(path):
    result = {}
    for line in read(path).splitlines():
        device, *raw = line.split()
        result[device] = {k: int(v) for k, v in (p.split("=", 1) for p in raw)
                          if k in ("rbytes", "wbytes", "rios", "wios") and v.isdigit()}
    return result

def process(pid, group):
    out = {}
    if not pathlib.Path(f"/proc/{pid}").is_dir():
        return {"present": False}
    out["main_pid_io"] = fields(read(f"/proc/{pid}/io"), {"read_bytes","write_bytes"})
    out["main_pid_mem_kib"] = fields(read(f"/proc/{pid}/status"), {"VmRSS","RssAnon","RssFile"})
    if group is not None:
        v = read(group / "memory.current").strip()
        if v.isdigit():
            out["memory_current_bytes"] = int(v)
        out["memory_stat"] = fields(read(group / "memory.stat"), {
            "anon","file","pgfault","pgmajfault","workingset_refault_file",
            "workingset_refault_anon","pgscan","pgsteal"})
        out["memory_events"] = fields(read(group / "memory.events"), {"low","high","max","oom","oom_kill"})
        out["io"] = cgroup_io(group / "io.stat")
    return out

def emit(record):
    global ring_written
    line = json.dumps(record, separators=(",", ":"), ensure_ascii=True) + "\n"
    if len(line) > 12288:
        record["disk"] = {}
        record["bounded"] = True
        line = json.dumps(record, separators=(",", ":"), ensure_ascii=True) + "\n"
    if a.ring:
        if ring_written + len(line) > ring_limit:
            start_ring()
        ring.write(line)
        ring_written += len(line)
    else:
        sys.stdout.write(line)
        sys.stdout.flush()

def alarm(_sig, _frame):
    raise TimeoutError("sampler wall budget reached")

if a.clean or a.ring:
    ring_lock = open_ring_dir()
    prune_ring(all_files=a.clean)
    if a.clean:
        sys.exit(0)
    if any((ring_dir / n).exists() for n in ring_names):
        ap.error("a previous ring exists; save it first, then use --clean or wait for next-run expiry")

start = time.monotonic()
signal.signal(signal.SIGALRM, alarm)
signal.alarm(a.duration + 3)
boot_raw = read("/proc/sys/kernel/random/boot_id").strip()
header = {"schema": 1, "interval_s": a.interval, "duration_s": a.duration,
          "boot_id": hashlib.sha256(boot_raw.encode()).hexdigest()[:16] if boot_raw else "",
          "diskstats_columns": ["read_ios","read_sectors_512B","read_ms","write_ios","write_sectors_512B",
                               "write_ms","in_flight","io_ms","weighted_io_ms"],
          "units": "host mem and main PID mem in KiB; counters cumulative; elapsed is monotonic"}
if a.ring:
    header_line = json.dumps(header, separators=(",", ":")) + "\n"
    start_ring()
    print(str(ring_dir), file=sys.stderr)
else:
    emit(header)
pids = lookup()
skipped = 0
due = start
try:
    while True:
        t = time.monotonic()
        elapsed = t - start
        if elapsed >= a.duration:
            break
        host = {"utc": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="milliseconds"),
                "elapsed_s": round(elapsed, 3), "skipped_intervals": skipped,
                "mem_kib": fields(read("/proc/meminfo"), {"MemTotal","MemAvailable","Cached","SwapFree"}),
                "vm": fields(read("/proc/vmstat"), {"pswpin","pswpout","pgmajfault","workingset_refault_file",
                    "pgscan_kswapd","pgscan_direct","pgsteal_kswapd","pgsteal_direct","oom_kill"}),
                "psi_memory": pressure("/proc/pressure/memory"),
                "psi_io": pressure("/proc/pressure/io"), "disk": blkio(), "roles": {}}
        for role, (pid, group) in pids.items():
            if time.monotonic() - t > 0.025:
                host["role_partial"] = True
                break
            host["roles"][role] = process(pid, group)
        host["sample_ms"] = round((time.monotonic()-t)*1000, 3)
        emit(host)
        due = max(due + a.interval, t + a.interval)
        now = time.monotonic()
        if now > due or now - t > 0.05:
            dropped = max(1, int(max(0.0, now - due) // a.interval)+1)
            skipped += dropped
            due = max(due + dropped * a.interval, now + a.interval)
        time.sleep(max(0, min(due, start+a.duration)-now))
except (BrokenPipeError, KeyboardInterrupt, TimeoutError):
    pass
finally:
    signal.alarm(0)
    if ring is not None:
        ring.close()
