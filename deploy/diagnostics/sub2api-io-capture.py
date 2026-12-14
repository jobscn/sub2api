#!/usr/bin/env python3
"""Run the bounded Linux read-only sampler over SSH, keeping the log on this computer."""
import argparse
import datetime
import json
import os
import pathlib
import queue
import re
import subprocess
import sys
import tempfile
import threading
import time

LIMIT = 8 * 1024 * 1024
MAX_LINE = 16384
SSH_IDLE = 16
STOP = object()
NAME = re.compile(r"sample-\d{8}T\d{6}Z-[A-Za-z0-9_\-]+\.jsonl")

def utc():
    return datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="milliseconds")

def prune(directory):
    for item in directory.iterdir():
        try:
            if NAME.fullmatch(item.name) and not item.is_symlink() and item.is_file() and time.time()-item.stat().st_mtime>=86400:
                item.unlink()
        except OSError:
            continue

def reader(pipe, q, done):
    try:
        while not done.is_set():
            line = pipe.readline(MAX_LINE+1)
            if not line or len(line) > MAX_LINE:
                break
            while not done.is_set():
                try:
                    q.put(line, timeout=0.2)
                    break
                except queue.Full:
                    continue
    finally:
        try:
            q.put(STOP, timeout=0.3)
        except queue.Full:
            pass

def close_process(p):
    if p.poll() is None:
        p.terminate()
        try:
            p.wait(timeout=2)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait(timeout=3)

def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("target", nargs="?", help="existing SSH alias (do not pass a key)")
    ap.add_argument("--duration", type=int, default=1200, help="1–1800 s on the local clock")
    ap.add_argument("--interval", type=float, default=1, help="1–60 seconds")
    ap.add_argument("--output-dir", type=pathlib.Path, default=pathlib.Path(tempfile.gettempdir())/"sub2api-io")
    ap.add_argument("--clean-expired", action="store_true")
    ap.add_argument("--app")
    ap.add_argument("--db")
    ap.add_argument("--proxy")
    args = ap.parse_args()
    if not 1<=args.duration<=1800 or not 1<=args.interval<=60:
        ap.error("duration 1–1800, interval 1–60")
    args.output_dir.mkdir(parents=True, exist_ok=True)
    prune(args.output_dir)
    if args.clean_expired:
        return 0
    if not args.target or not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.@-]*",args.target):
        ap.error("provide an existing SSH alias")
    extra = []
    for n in ("app","db","proxy"):
        item=getattr(args,n)
        if item is not None:
            if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]*",item):
                ap.error("invalid container name")
            extra.extend(("--"+n,item))
    source = pathlib.Path(__file__).with_name("sub2api-io-sample.py").read_bytes()
    if len(source)>32768:
        ap.error("unexpected sampler size")
    mark = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    fd,name=tempfile.mkstemp(prefix="sample-"+mark+"-",suffix=".jsonl",dir=args.output_dir)
    print("Local capture:",name,flush=True)
    stop = time.monotonic()+args.duration
    samples=0
    segment=0
    written=0
    boot=""
    with os.fdopen(fd,"wb",buffering=0) as f:
        def emit(row):
            nonlocal written
            data=(json.dumps(row,separators=(",",":"),ensure_ascii=True)+"\n").encode("ascii")
            if written+len(data)>LIMIT:
                raise OverflowError("local log reached 8 MiB")
            f.write(data)
            written+=len(data)
        emit({"event":"capture_started","utc":utc(),"duration_s":args.duration})
        try:
            while time.monotonic()<stop:
                remaining=max(1,min(1800,int(stop-time.monotonic()+0.999)))
                segment+=1
                q=queue.Queue(maxsize=64)
                done=threading.Event()
                cmd=["ssh","-T","-o","BatchMode=yes","-o","StrictHostKeyChecking=yes","-o","UpdateHostKeys=no",
                     "-o","ConnectTimeout=5","-o","ServerAliveInterval=5","-o","ServerAliveCountMax=2",
                     args.target,"python3","-u","-","--duration",str(remaining),"--interval",str(args.interval),*extra]
                p=subprocess.Popen(cmd,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL)
                try:
                    t=threading.Thread(target=reader,args=(p.stdout,q,done),daemon=True)
                    t.start()
                    try:
                        p.stdin.write(source)
                    except BrokenPipeError:
                        pass
                    try:
                        p.stdin.close()
                    except BrokenPipeError:
                        pass
                    idle=time.monotonic()
                    while time.monotonic()<stop:
                        try:
                            data=q.get(timeout=min(1,max(0.001,stop-time.monotonic())))
                        except queue.Empty:
                            if time.monotonic()-idle>=max(SSH_IDLE,args.interval+5):
                                break
                            continue
                        if data is STOP:
                            break
                        try:
                            row=json.loads(data)
                        except (ValueError,UnicodeError):
                            continue
                        if not isinstance(row,dict):
                            continue
                        if row.get("schema")==1:
                            old=boot
                            boot=row.get("boot_id","")
                            if old and boot and old!=boot:
                                emit({"event":"new_boot","utc":utc(),"segment":segment})
                        elif isinstance(row.get("elapsed_s"),(int,float)) and isinstance(row.get("mem_kib"),dict):
                            samples+=1
                        else:
                            continue
                        idle=time.monotonic()
                        row["segment"]=segment
                        emit(row)
                finally:
                    done.set()
                    close_process(p)
                    p.stdout.close()
                if time.monotonic()<stop:
                    emit({"event":"ssh_disconnected","utc":utc(),"segment":segment})
                    time.sleep(min(2,max(0,stop-time.monotonic())))
        except (KeyboardInterrupt,OverflowError) as exc:
            print(exc,file=sys.stderr)
        if written < LIMIT-512:
            emit({"event":"capture_ended","utc":utc(),"samples":samples})
    print("Samples saved:",samples,flush=True)
    return 0 if samples else 2

if __name__=="__main__":
    sys.exit(main())
