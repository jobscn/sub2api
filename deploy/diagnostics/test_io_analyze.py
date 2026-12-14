#!/usr/bin/env python3
"""Deterministic offline analyzer tests; no network or fixture writes."""
import datetime
import importlib.util
import io
import json
import pathlib
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "analyzer", pathlib.Path(__file__).with_name("sub2api-io-analyze.py")
)
a = importlib.util.module_from_spec(spec)
spec.loader.exec_module(a)
EPOCH = datetime.datetime(2026, 12, 14, tzinfo=datetime.timezone.utc)


def sample(n, *, low=False, db=False):
    pressure_vm = max(n - 4, 0) * (1000 if low else 0)
    busy_n = max(n - 4, 0) if low or db else 0
    if not low:
        avail = 800 * 1024
    else:
        avail = (110 if n > 4 else 760) * 1024
    qs = {
        "app": {"io": {"8:0": {"rbytes": n * a.MIB}}},
        "db": {"io": {"8:0": {"rbytes": (1 + n) * a.MIB + (10 * a.MIB * busy_n if db else 0)}}},
        "proxy": {"io": {"8:0": {"rbytes": n * a.MIB}}},
    }
    return dict(utc=(EPOCH + datetime.timedelta(seconds=n)).isoformat(), elapsed_s=n,
                mem_kib={"MemTotal": 1931 * 1024, "MemAvailable": avail},
                vm={"workingset_refault_file": pressure_vm, "pgmajfault": pressure_vm, "oom_kill": 0},
                psi_io={"some": {"total": busy_n * 500000}},
                disk={"sda": [busy_n * 400, busy_n * 65536, busy_n * 900, 0, 0, 0, 0, busy_n * 850, 0],
                      "sda1": [busy_n * 400, busy_n * 65536, busy_n * 900, 0, 0, 0, 0, busy_n * 850, 0]},
                roles=qs)


def parse(items, *, header=True):
    prefix = [{"schema": 1, "interval_s": 1, "diskstats_columns": list(a.DISK)}] if header else []
    packed = "\n".join(x if isinstance(x, str) else json.dumps(x) for x in prefix+items)
    with patch("builtins.open", return_value=io.StringIO(packed)):
        samples, warn = a.read_trace(["ignored"])
    rows, loss = a.analyze(samples)
    return samples, warn, rows, loss


class Analyze(unittest.TestCase):
    def test_low_memory_refault_matches_high_disk(self):
        s, w, r, l = parse([sample(n, low=True) for n in range(8)])
        hit, db, threshold = a.evidence(r)
        self.assertIsNotNone(hit)
        self.assertEqual(hit[:2], ("2026-12-14T00:00:04.000+00:00", "sda"))
        self.assertIsNone(db)
        self.assertGreaterEqual(threshold, 64)
        self.assertIn("支持内存压力参与", a.render(s, w, r, l))

    def test_roles_need_common_device_and_not_host_total(self):
        s, w, r, l = parse([sample(n, db=True) for n in range(8)])
        hit, db, _ = a.evidence(r)
        self.assertIsNone(hit)
        self.assertEqual(db[1:3], ("db", "8:0"))
        rendered = a.render(s, w, r, l)
        self.assertIn("不等于占宿主机全部", rendered)
        self.assertIn("400 IOPS", rendered)
        self.assertNotIn("800 IOPS", rendered)
        for row in r:
            row["role_io"]["proxy"].clear()
        self.assertIsNone(a.evidence(r)[1])

    def test_malformed_headerless_gap_and_reset(self):
        seq = [sample(0), '"cut', sample(1), sample(20), sample(21)]
        new = sample(22)
        new["vm"]["oom_kill"] = 2
        last = sample(23)
        s, w, r, l = parse(seq + [new, last], header=False)
        self.assertEqual((w["headers"], w["malformed"]), (0, 1))
        self.assertEqual(l, {"gaps": 1, "resets": 1})
        self.assertEqual(len(r), 3)
        self.assertIn("OOM kill 计数增加 2", a.render(s, w, r, l))

    def test_missing_or_short_evidence_is_not_causal(self):
        s, w, r, l = parse([sample(n, low=True) for n in (4, 5, 6)])
        self.assertIn("证据不足", a.render(s, w, r, l))
        self.assertIsNone(a.diff(7, 3))
        self.assertIsNone(a.diff(None, 3))
        self.assertEqual(a.diff(7, 10), 3)

    def test_boot_and_reconnect_markers_split_even_if_timestamps_continue(self):
        seq = [sample(n) for n in range(5)]
        for x, boot, segment in zip(seq, ("A","A","B","B","B"), ("x","x","x","x","y")):
            x.update(boot_id=boot, segment=segment)
        _, _, rows, loss = parse(seq)
        self.assertEqual(len(rows), 2)
        self.assertEqual(loss["resets"], 2)

    def test_multi_files_continuity(self):
        with patch("builtins.open", side_effect=[io.StringIO(json.dumps(sample(0))),
                                                 io.StringIO(json.dumps(sample(1)))]):
            s, _ = a.read_trace(["one", "two"])
        r, l = a.analyze(s)
        self.assertEqual(len(r), 1)
        self.assertEqual(l, {"gaps": 0, "resets": 0})


if __name__ == "__main__":
    unittest.main()
