"""Unit tests for the budget gate v2 (scripts/bench/rss_bench_v2.py). Stdlib only.

    python3 -m unittest discover -s scripts/bench -p 'test_*.py'

Two tests use real inputs and are skipped by default: XMUSTARD_BENCH_LIVE=1 runs the
frozen 501-file workload against the real API and core (two to three minutes) and checks
that v2 reproduces v1; XMUSTARD_FIXTURE_TEST=1 fetches the pinned parity fixtures into
XMUSTARD_FIXTURE_CACHE (or a temporary directory) and verifies them by hash.
"""

import collections
import copy
import errno
import http.server
import json
import os
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import types
import unittest
import unittest.mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import rss_bench as v1  # noqa: E402
import rss_bench_v2 as v2  # noqa: E402

REPO = os.path.abspath(os.path.join(HERE, "..", ".."))
REAL_LEDGER = v2.load_json(v2.LEDGER_PATH)
# The checks are tested against a pinned reference measurement (the darwin one they were
# designed with: RSS p50 only, nothing merged), so replacing the real reference with a
# CI-runner measurement changes no expectation here. test_real_reference checks the real one.
TEST_REFERENCE = {"scenario": "v1-workload", "base_commit": "0" * 40, "included": [], "merged_since": [],
                  "component_p50_mib": {"git_child": 0.2, "go_daemon": 18.8, "mcp_access": 20.7, "rust_core_per_call": 6.2,
                                        "rust_index_service": 0.0}}
LEDGER = dict(REAL_LEDGER, reference_measurement=TEST_REFERENCE)
FIXTURES = v2.load_json(v2.FIXTURES_PATH)
REGISTRY = v2.RoleRegistry(LEDGER["process_roles"])
HARNESS_PID = 900
MIB = 2**20


def ps(*rows):
    """Synthetic `ps -axo pid=,ppid=,rss=,comm=` text."""
    return "\n".join(f"{pid:>6} {ppid:>6} {rss:>8} {comm}" for pid, ppid, rss, comm in rows) + "\n"


class FakeProbe:
    """footprint_bytes is PSS on the default pss basis. A pid without stats exited before its
    probe; stats with resident_bytes and no footprint_bytes are a live process whose PSS
    could not be read."""
    name = "fake"
    basis = {"footprint": "fake footprint", "split": "fake split", "process_peak": "fake peak", "io": "fake io"}

    def __init__(self, stats=None, argv=None, gate_metric="pss"):
        self._stats, self._argv = stats or {}, argv or {}
        self.gate_metric = gate_metric
        self.calls = collections.Counter()

    def stats(self, pid):
        self.calls[pid] += 1
        return self._stats.get(pid)

    def argv1(self, pid):
        return self._argv.get(pid)


def roots(api=100, shims=(200,), agent=HARNESS_PID):
    r = [v2.Root("xmustard-api", api, "go_daemon", "owned")]
    r += [v2.Root(f"xmustard-mcp#{i + 1}", p, "mcp_access", "owned") for i, p in enumerate(shims)]
    if agent:
        r.append(v2.Root("bench-harness", agent, "agent:bench-harness", "agent"))
    return r


class ParseAndAttribution(unittest.TestCase):
    def test_parse_ps_like_v1(self):
        procs, children = v2.parse_ps(ps((1, 0, 10, "/sbin/launchd"), (100, 1, 2048, "/tmp/bin/xmustard-api")))
        self.assertEqual(procs[100], v2.Proc(100, 1, 2048, "xmustard-api"))
        self.assertEqual(children[1], [100])
        with self.assertRaises(ValueError):
            v2.parse_ps("garbage line\n")

    def test_owned_children_are_classified_by_role(self):
        text = ps((HARNESS_PID, 1, 30000, "python3"), (100, HARNESS_PID, 20000, "/b/xmustard-api"), (200, HARNESS_PID, 9000, "/b/xmustard-mcp"),
                  (101, 100, 15000, "/b/xmustard-core"), (102, 100, 4000, "/b/xmustard-core"), (103, 100, 3000, "/usr/bin/git"),
                  (104, 100, 1000, "/opt/x/strange-helper"), (105, 100, 22000, "(xmustard-core)"))
        procs, children = v2.parse_ps(text)
        missing, rows = v2.attribute(procs, children, roots(), REGISTRY, lambda pid: {102: "serve"}.get(pid))
        self.assertEqual(missing, [])
        self.assertEqual(rows[100][:2], ("go_daemon", "owned"))
        self.assertEqual(rows[200][:2], ("mcp_access", "owned"))
        self.assertEqual(rows[101][:2], ("rust_core_per_call", "owned"))
        self.assertEqual(rows[102][:2], ("rust_index_service", "owned"))
        self.assertEqual(rows[103][:2], ("git_child", "owned"))
        self.assertEqual(rows[104][:2], ("unclassified:strange-helper", "owned"))  # unknown counts, never silently dropped
        self.assertEqual(rows[105][:2], ("rust_core_per_call", "owned"))  # exited-but-unreaped macOS process
        self.assertEqual(rows[HARNESS_PID][1], "agent")
        tot = v2.snapshot_totals(procs, rows)
        self.assertEqual(tot["owned_kib"], 20000 + 9000 + 15000 + 4000 + 3000 + 1000 + 22000)
        self.assertEqual(tot["agents_kib"], {"bench-harness": 30000})

    def test_externals_are_separate_and_inherit_downward(self):
        text = ps((100, 1, 20000, "xmustard-api"), (110, 100, 1000, "/bin/sh"), (111, 110, 50000, "/usr/local/go/bin/go"),
                  (112, 111, 70000, "gopls"), (113, 110, 3000, "strange-tool"), (114, 100, 80000, "typescript-lang"))
        procs, children = v2.parse_ps(text)
        _, rows = v2.attribute(procs, children, roots(shims=(), agent=None), REGISTRY)
        self.assertEqual(rows[110][:2], ("runner_command", "external"))
        self.assertEqual(rows[111][:2], ("runner_command", "external"))
        self.assertEqual(rows[112][:2], ("lsp_server", "external"))  # the more specific external name is kept
        self.assertEqual(rows[113][:2], ("runner_command", "external"))  # below an external stays external
        self.assertEqual(rows[114][:2], ("lsp_server", "external"))  # Linux 15-byte comm truncation
        tot = v2.snapshot_totals(procs, rows)
        self.assertEqual(tot["owned_kib"], 20000)
        self.assertEqual(tot["tree_all_kib"], 20000 + 1000 + 50000 + 70000 + 3000 + 80000)
        self.assertEqual(tot["externals_kib"], {"runner_command": 54000, "lsp_server": 150000})

    def test_agent_launched_xmustard_binaries_count_but_the_agent_does_not(self):
        text = ps((HARNESS_PID, 1, 30000, "python3"), (100, HARNESS_PID, 20000, "xmustard-api"), (300, HARNESS_PID, 800, "/bin/ps"),
                  (301, HARNESS_PID, 2000, "/x/xmustard-hook"), (302, 301, 900, "git"), (303, HARNESS_PID, 90000, "go"),
                  (500, 1, 99999, "xmustard-api"))  # another session's API: not ours
        procs, children = v2.parse_ps(text)
        _, rows = v2.attribute(procs, children, roots(shims=()), REGISTRY)
        self.assertEqual(rows[301][:2], ("hook_client", "owned"))
        self.assertEqual(rows[302][:2], ("git_child", "owned"))
        for pid in (300, 303, 500):
            self.assertNotIn(pid, rows)
        self.assertEqual(v2.snapshot_totals(procs, rows)["owned_kib"], 20000 + 2000 + 900)

    def test_xmustard_binaries_below_an_external_count_again(self):
        # daemon -> agent CLI run by the runner -> shim and hook client; daemon -> sh -> core
        text = ps((100, 1, 20000, "xmustard-api"), (110, 100, 50000, "codex"), (111, 110, 12000, "/x/xmustard-mcp"),
                  (112, 110, 9000, "/x/xmustard-hook"), (113, 112, 700, "git"), (120, 100, 1000, "/bin/sh"),
                  (121, 120, 15000, "xmustard-core"), (122, 121, 4000, "node"))
        procs, children = v2.parse_ps(text)
        _, rows = v2.attribute(procs, children, roots(shims=(), agent=None), REGISTRY)
        self.assertEqual(rows[110][:2], ("runner_command", "external"))
        self.assertEqual(rows[111][:2], ("mcp_access", "owned"))
        self.assertEqual(rows[112][:2], ("hook_client", "owned"))
        self.assertEqual(rows[113][:2], ("git_child", "owned"))  # below the re-owned hook client
        self.assertEqual(rows[121][:2], ("rust_core_per_call", "owned"))
        self.assertEqual(rows[122][:2], ("runner_command", "external"))  # an external below it is external again
        tot = v2.snapshot_totals(procs, rows)
        self.assertEqual(tot["owned_kib"], 20000 + 12000 + 9000 + 700 + 15000)
        self.assertEqual(tot["externals_kib"], {"runner_command": 50000 + 1000 + 4000})

    def test_xmustard_agent_is_owned_and_the_scripted_model_is_external(self):
        text = ps((HARNESS_PID, 1, 30000, "python3"), (100, HARNESS_PID, 20000, "/b/xmustard-api"), (400, HARNESS_PID, 14000, "/b/xmustard-agent"),
                  (401, 400, 3000, "/bin/bash"), (402, 401, 25000, "python3"), (403, 401, 900, "git"), (404, 400, 800, "git"),
                  (405, 400, 13000, "xmustard-agent"), (500, HARNESS_PID, 9000, "/b/openaifake"), (501, 500, 100, "strange-tool"))
        procs, children = v2.parse_ps(text)
        regs = roots(shims=()) + [v2.Root("openaifake", 500, "scripted_model", "external")]
        missing, rows = v2.attribute(procs, children, regs, REGISTRY)
        self.assertEqual(missing, [])
        self.assertEqual(rows[400], ("xmustard-agent", "owned", "bench-harness>xmustard-agent"))
        for pid in (401, 402, 403):  # what the agent's bash tool runs, Git included
            self.assertEqual(rows[pid][:2], ("runner_command", "external"))
        self.assertEqual(rows[404][:2], ("git_child", "owned"))  # a Git child of the agent itself is not the runner's
        self.assertEqual(rows[405][:2], ("fork_pre_exec", "owned"))
        self.assertEqual((rows[500][:2], rows[501][:2]), (("scripted_model", "external"),) * 2)
        tot = v2.snapshot_totals(procs, rows)
        self.assertEqual(tot["owned_kib"], 20000 + 14000 + 800 + 13000)
        self.assertEqual(tot["externals_kib"], {"runner_command": 3000 + 25000 + 900, "scripted_model": 9100})
        self.assertEqual(tot["tree_all_kib"], tot["owned_kib"] + 28900 + 9100)
        # an external root that ends before the sampler does loses the snapshot, like any root
        self.assertEqual(v2.attribute(*v2.parse_ps(ps((100, 1, 20000, "xmustard-api"))), regs[:1] + regs[2:], REGISTRY)[0], ["openaifake"])

    def test_agent_samples_count_only_snapshots_that_held_the_agent(self):
        s = v2.SamplerV2(roots(shims=()), REGISTRY, FakeProbe(stats={100: {"footprint_bytes": MIB}, 400: {"footprint_bytes": 5 * MIB}}))
        idle = ((HARNESS_PID, 1, 30000, "python3"), (100, HARNESS_PID, 2048, "xmustard-api"))
        self.assertEqual(v2.agent_samples(s), 0)
        for t, extra in enumerate([(), ((400, HARNESS_PID, 8192, "xmustard-agent"),), ((400, HARNESS_PID, 8192, "xmustard-agent"),), ()]):
            s.ingest(1.0 + t / 10, "agent session", ps(*idle, *extra))
        self.assertEqual((v2.agent_samples(s), s.validity()), (2, []))  # the agent may come and go: it is not a root
        self.assertEqual((s.report()["gate"]["peak_mib"], s.report()["components"]["xmustard-agent"]["footprint_peak_mib"]), (6.0, 5.0))

    def test_forked_child_before_exec_is_named_and_counted(self):
        procs, children = v2.parse_ps(ps((100, 1, 30000, "xmustard-api"), (101, 100, 29000, "xmustard-api")))
        _, rows = v2.attribute(procs, children, roots(shims=(), agent=None), REGISTRY)
        self.assertEqual(rows[101][:2], ("fork_pre_exec", "owned"))
        tot = v2.snapshot_totals(procs, rows)
        self.assertEqual((tot["owned_kib"], tot["components_kib"]["go_daemon"]), (59000, 30000))

    def test_missing_root_is_reported(self):
        procs, children = v2.parse_ps(ps((100, 1, 20000, "xmustard-api")))
        missing, _ = v2.attribute(procs, children, roots(shims=(200,), agent=None), REGISTRY)
        self.assertEqual(missing, ["xmustard-mcp#1"])


class V1Equivalence(unittest.TestCase):
    """v2's summed ps-RSS is v1's total on the same snapshots (no externals present)."""

    SNAPSHOTS = [
        ps((1, 0, 5, "launchd"), (100, 1, 20000, "xmustard-api"), (200, 1, 9000, "xmustard-mcp"), (201, 1, 9100, "xmustard-mcp")),
        ps((1, 0, 5, "launchd"), (100, 1, 22000, "xmustard-api"), (200, 1, 9000, "xmustard-mcp"), (201, 1, 9100, "xmustard-mcp"),
           (101, 100, 21000, "xmustard-core"), (102, 100, 12000, "xmustard-core"), (103, 101, 700, "git")),
        ps((1, 0, 5, "launchd"), (100, 1, 30000, "xmustard-api"), (200, 1, 11000, "xmustard-mcp"), (201, 1, 9100, "xmustard-mcp"),
           (101, 100, 22448, "(xmustard-core)")),
        ps((1, 0, 5, "launchd"), (100, 1, 24000, "xmustard-api"), (201, 1, 9100, "xmustard-mcp")),  # a root lost
        "not a ps line\n",
    ]

    def test_same_peak_steps_and_validity_as_v1(self):
        steps = ["idle", "index", "capture", "lost", "broken"]
        v1roots = {"xmustard-api": 100, "xmustard-mcp#1": 200, "xmustard-mcp#2": 201}
        old = v1.Sampler(v1roots)
        new = v2.SamplerV2([v2.Root(k, p, "go_daemon" if "api" in k else "mcp_access", "owned") for k, p in v1roots.items()],
                           REGISTRY, FakeProbe())
        real_run = v1.subprocess.run
        try:
            for i, (text, step) in enumerate(zip(self.SNAPSHOTS, steps)):
                v1.CURRENT_STEP[0] = step
                v1.subprocess.run = lambda *a, _t=text, **k: subprocess.CompletedProcess(a, 0, _t, "")
                old.sample_once()
                new.ingest(1000.0 + i / 10, step, text)
        finally:
            v1.subprocess.run = real_run
            v1.CURRENT_STEP[0] = "setup"
        o, n = old.report(), new.report()
        self.assertEqual(o["peak_bytes"], n["rss"]["peak_bytes"])
        self.assertEqual(round(o["peak_bytes"] / 2**20, 1), n["tree_all_peak_mib"])
        self.assertEqual(o["peak_step"], n["rss"]["peak_step"])
        # no PSS was read (every process exited before its probe), so each counted its ps-RSS: here the gate is v1's number
        self.assertEqual((n["gate"]["peak_bytes"], n["gate"]["peak_step"]), (o["peak_bytes"], o["peak_step"]))
        self.assertEqual(o["samples"], n["samples"])
        self.assertEqual(o["lost_root_count"], n["lost_root_count"])
        self.assertEqual(o["ps_error_count"], n["ps_error_count"])
        self.assertEqual(len(old.validity()), len(new.validity()))


class V1WorkloadValidity(unittest.TestCase):
    CHECKS = [{"check": "fixture ok", "ok": True}, {"check": "helper-child limit held", "ok": False},
              {"check": "sampler valid: samples taken", "ok": False},
              {"check": "sampled xMustard-owned tree peak <= 100 MB (100,000,000 bytes)", "ok": False}]
    V1GATE = {"invalid_reasons": ["mandatory workload checks failed: ['helper-child limit held']"]}

    def srep(self, cores, forks):
        return {"components": {"rust_core_per_call": {"max_concurrent": cores}, "fork_pre_exec": {"max_concurrent": forks}}}

    def test_fork_children_do_not_break_the_admission_check(self):
        invalid, helper = v2.v1_workload_validity(self.V1GATE, self.CHECKS, {"cap": 4, "peak": 2}, self.srep(2, 3))
        self.assertEqual(invalid, [])
        self.assertTrue(helper["held"])

    def test_real_overrun_stays_invalid(self):
        invalid, helper = v2.v1_workload_validity(self.V1GATE, self.CHECKS, {"cap": 4, "peak": 2}, self.srep(5, 0))
        self.assertEqual(invalid, ["mandatory workload checks failed: ['helper-child limit held']"])
        self.assertFalse(helper["held"])
        invalid, _ = v2.v1_workload_validity(self.V1GATE, self.CHECKS, {"cap": 4, "peak": 5}, self.srep(1, 0))
        self.assertTrue(invalid)

    def test_other_failures_and_v1_validity_are_kept(self):
        checks = self.CHECKS + [{"check": "cold query finds symbol_070", "ok": False}]
        gate = {"invalid_reasons": ["3 ps errors", "workload incomplete (missing steps ['x'])", "mandatory workload checks failed: [...]"]}
        invalid, _ = v2.v1_workload_validity(gate, checks, {"cap": 4, "peak": 1}, self.srep(1, 1))
        self.assertEqual(invalid, ["3 ps errors", "workload incomplete (missing steps ['x'])",
                                   "mandatory workload checks failed: ['cold query finds symbol_070']"])


class SamplerMetrics(unittest.TestCase):
    def test_footprint_split_components_and_externals(self):
        mb = 2**20
        probe = FakeProbe(stats={
            100: {"footprint_bytes": 12 * mb, "lifetime_max_footprint_bytes": 30 * mb, "hwm_bytes": 25 * mb, "io_read_bytes": 5000,
                  "anon_bytes": 14 * mb, "file_bytes": 6 * mb},
            101: {"footprint_bytes": 4 * mb, "lifetime_max_footprint_bytes": 9 * mb, "anon_bytes": 10 * mb, "file_bytes": 2 * mb},
            110: {"footprint_bytes": 60 * mb, "anon_bytes": 50 * mb, "file_bytes": 30 * mb}})
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, probe)
        s.ingest(1.0, "idle", ps((100, 1, 20480, "xmustard-api")))
        s.ingest(1.1, "work", ps((100, 1, 20480, "xmustard-api"), (101, 100, 12288, "xmustard-core"), (110, 100, 81920, "gopls")))
        s.ingest(1.2, "idle", ps((100, 1, 18432, "xmustard-api")))
        r = s.report()
        self.assertEqual((r["gate"]["peak_mib"], r["gate"]["basis"]), (16.0, "pss"))  # PSS 12 + 4; the 80 MiB LSP server is external
        self.assertEqual(r["gate"]["peak_step"], "work")
        self.assertEqual((r["rss"]["peak_mib"], r["rss"]["peak_step"], r["gate"]["rss_at_peak_mib"]), (32.0, "work", 32.0))  # 20 + 12
        self.assertEqual(r["tree_all_peak_mib"], 112.0)
        self.assertEqual(r["footprint"]["tree_peak_mib"], 16.0)
        self.assertEqual(r["split_at_gate_peak"]["anon_mib"], 24.0)
        self.assertEqual(r["split_at_gate_peak"]["file_mib"], 8.0)
        self.assertTrue(r["split_at_gate_peak"]["complete"])
        self.assertEqual(r["externals"]["lsp_server"]["peak_mib"], 80.0)
        self.assertEqual(r["externals"]["lsp_server"]["footprint_peak_mib"], 60.0)
        self.assertNotIn("lsp_server", r["components"])
        d = r["components"]["go_daemon"]
        self.assertEqual((d["peak_mib"], d["p50_mib"], d["process_rss_peak_mib"], d["process_footprint_peak_mib"], d["io_read_bytes"]),
                         (20.0, 20.0, 25.0, 30.0, 5000))
        self.assertEqual((d["footprint_p50_mib"], r["components"]["rust_core_per_call"]["footprint_p50_mib"]), (12.0, 0.0))
        c = r["components"]["rust_core_per_call"]
        self.assertEqual((c["peak_mib"], c["p50_mib"], c["at_gate_peak_mib"], c["processes_seen"]), (12.0, 0.0, 12.0, 1))
        self.assertEqual(c["at_gate_peak_footprint_mib"], 4.0)
        self.assertEqual({p["pid"] for p in r["processes_at_gate_peak"]}, {100, 101, 110})
        self.assertEqual({p["pid"]: p.get("gate_bytes") for p in r["processes_at_gate_peak"]}, {100: 12 * MIB, 101: 4 * MIB, 110: None})
        self.assertEqual(s.validity(), [])

    def test_missing_probe_data_marks_footprint_partial(self):
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, FakeProbe(stats={}))
        s.ingest(1.0, "x", ps((100, 1, 2048, "xmustard-api"), (101, 100, 0, "<defunct>")))
        r = s.report()
        self.assertEqual(r["components"]["defunct"]["peak_mib"], 0.0)
        self.assertEqual(r["footprint"]["partial_samples"], 1)
        self.assertIsNone(r["footprint"]["tree_peak_mib"])
        self.assertFalse(r["split_at_gate_peak"]["complete"])
        # the gate never counts a missing PSS as 0: the exited API and defunct child count their ps-RSS (zero for the child)
        self.assertEqual((r["gate"]["peak_mib"], r["gate"]["at_peak_by_source_mib"]), (2.0, {"exited": 2.0}))
        self.assertEqual(s.validity(), [])

    def test_zero_samples_is_invalid(self):
        s = v2.SamplerV2(roots(), REGISTRY, FakeProbe())
        self.assertIn("zero samples", s.validity())

    def scripted(self, outputs, probe, interval=0.005):
        """A real sampler thread whose ps output comes from a script (the last repeats)."""
        seq = list(outputs)

        class Scripted(v2.SamplerV2):
            def read_ps(self):
                return 0, (seq.pop(0) if len(seq) > 1 else seq[0]), ""
        return Scripted(roots(shims=(), agent=None), REGISTRY, probe, interval=interval)

    def test_an_exception_mid_run_makes_the_run_invalid(self):
        class Boom(FakeProbe):
            def stats(self, pid):
                if pid == 101:
                    raise RuntimeError("probe broke")
                return None
        small = ps((100, 1, 20480, "xmustard-api"))
        big = ps((100, 1, 20480, "xmustard-api"), (101, 100, 92160, "xmustard-core"))  # a 90 MiB core appears
        s = self.scripted([small, small, big], Boom())
        s.start()
        time.sleep(0.2)
        s.stop()
        self.assertFalse(s.is_alive())
        self.assertTrue(any(p.startswith("sampler raised") for p in s.validity()), s.validity())
        gate = v2.evaluate_gate(s.report(), s.validity())
        self.assertEqual(gate["verdict"], "INVALID")
        self.assertIn("RuntimeError: probe broke", s.report()["sampler_exceptions"][0]["error"])

    def test_a_thread_that_ends_early_or_goes_stale_is_invalid(self):
        class Fatal(BaseException):
            pass

        class Dies(FakeProbe):
            def stats(self, pid):
                raise Fatal()
        s = self.scripted([ps((100, 1, 20480, "xmustard-api"))], Dies())
        old_hook = threading.excepthook
        threading.excepthook = lambda args: None
        try:
            s.start()
            s.join(2)
        finally:
            threading.excepthook = old_hook
        s.stop()
        self.assertIn("sampler thread ended before the workload did", s.validity())
        stale = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, FakeProbe())
        stale.ingest(time.time() - 60, "x", ps((100, 1, 20480, "xmustard-api")))
        stale.stop()  # never started: stop() only records the time
        self.assertTrue(any(p.startswith("no sample in the last") for p in stale.validity()), stale.validity())

    def test_non_utf8_process_names_do_not_break_sampling(self):
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, FakeProbe())
        raw = ps((100, 1, 20480, "xmustard-api")).encode() + b"   555      1     100 caf\xe9-tool\n"
        with self.assertRaises(UnicodeDecodeError):
            raw.decode()  # what text=True would have raised inside the sampler thread
        with unittest.mock.patch.object(v2.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, raw, b"")):
            code, out, _ = s.read_ps()
        self.assertEqual(code, 0)
        s.ingest(1.0, "x", out)
        self.assertEqual((s.validity(), s.report()["gate"]["peak_mib"]), ([], 20.0))
        with tempfile.NamedTemporaryFile(delete=False) as f:
            f.write(b"xmustard-core\0serve\0\xff\xfe\0")
        try:
            self.assertEqual(v2.LinuxProbe._read(f.name).split("\0")[1], "serve")
        finally:
            os.remove(f.name)


class PssGate(unittest.TestCase):
    """Owner decision G5.10 (2026-10-23): the verdict is summed PSS of the owned tree against
    the same 100,000,000-byte line; summed ps-RSS is reported beside it."""

    SHIMS = [(200, 1, 2048, "xmustard-mcp"), (201, 1, 2048, "xmustard-mcp")]

    def sample(self, rows, stats, metric="pss"):
        s = v2.SamplerV2(roots(shims=(200, 201), agent=None), REGISTRY, FakeProbe(stats=stats, gate_metric=metric))
        s.ingest(1.0, "work", ps(*rows))
        return s

    def test_rss_over_the_line_with_pss_under_it_passes(self):
        # the THP=always runner of 2026-10-23: summed ps-RSS 105.1 MiB, PSS 79.1 MiB
        rows = [(100, 1, 30720, "xmustard-api"), (200, 1, 13312, "xmustard-mcp"), (201, 1, 13312, "xmustard-mcp"),
                (101, 100, 24576, "xmustard-core"), (102, 100, 25702, "xmustard-core")]
        pss = {100: 28.0, 200: 8.0, 201: 8.0, 101: 18.0, 102: 17.1}
        s = self.sample(rows, {pid: {"footprint_bytes": int(m * MIB)} for pid, m in pss.items()})
        r = s.report()
        gate = v2.evaluate_gate(r, s.validity())
        self.assertEqual((gate["verdict"], gate["peak_mib"]), ("PASS", 79.1))
        self.assertEqual((r["rss"]["peak_mib"], r["gate"]["peak_mib"]), (105.1, 79.1))
        self.assertGreater(r["rss"]["peak_bytes"], v2.GATE_BYTES)
        self.assertEqual((gate["metric"], r["gate"]["basis"]), ("pss", "pss"))
        self.assertTrue(r["gate"]["metric"].startswith("PSS"), r["gate"]["metric"])
        self.assertTrue(r["rss"]["metric"].startswith("ps-RSS"), r["rss"]["metric"])

    def test_a_pss_sum_over_the_line_fails(self):
        rows = [(100, 1, 71680, "xmustard-api"), (200, 1, 51200, "xmustard-mcp"), (201, 1, 2048, "xmustard-mcp")]  # 120 MiB ps-RSS
        for total, verdict in ((v2.GATE_BYTES, "PASS"), (v2.GATE_BYTES + 1, "FAIL")):
            s = self.sample(rows, {100: {"footprint_bytes": 60_000_000}, 200: {"footprint_bytes": total - 61_000_000},
                                   201: {"footprint_bytes": 1_000_000}})
            r = s.report()
            self.assertEqual(r["gate"]["peak_bytes"], total)
            self.assertEqual(v2.evaluate_gate(r, s.validity())["verdict"], verdict)

    def test_a_missing_pss_reading_is_invalid(self):
        # alive (its status still maps memory) and its smaps_rollup gave no Pss: the gate cannot be read
        rows = [(100, 1, 20480, "xmustard-api")] + self.SHIMS
        s = self.sample(rows, {100: {"resident_bytes": 20 * MIB, "anon_bytes": 15 * MIB, "file_bytes": 5 * MIB},
                               200: {"footprint_bytes": MIB}, 201: {"footprint_bytes": MIB}})
        r = s.report()
        gate = v2.evaluate_gate(r, s.validity())
        self.assertEqual((gate["verdict"], gate["passed"]), ("INVALID", False))  # 22 MiB, far under the line: still not a PASS
        self.assertTrue(any(p.startswith("PSS unreadable") for p in s.validity()), s.validity())
        self.assertEqual(r["gate"]["process_samples_by_source"], {"pss": 2, "unreadable": 1})
        self.assertEqual(r["gate"]["unreadable"][0]["pid"], 100)

    def test_an_owned_process_that_exited_before_its_probe_counts_its_rss(self):
        # ps listed the cores, then they exited (no /proc entry, or a zombie whose status maps nothing) before their
        # probe: each counts its ps-RSS, an upper bound on its PSS; counting 0 would read low
        rows = [(100, 1, 20480, "xmustard-api")] + self.SHIMS + [
            (101, 100, 30720, "xmustard-core"), (102, 100, 10240, "xmustard-core"), (103, 100, 0, "git")]
        s = self.sample(rows, {100: {"footprint_bytes": 10 * MIB}, 200: {"footprint_bytes": MIB}, 201: {"footprint_bytes": MIB},
                               102: {"hwm_bytes": 12 * MIB}})  # 101 gone, 102 a zombie, 103 at RSS 0
        r = s.report()
        self.assertEqual(s.validity(), [])
        self.assertEqual(r["gate"]["peak_mib"], 52.0)
        self.assertEqual(r["gate"]["at_peak_by_source_mib"], {"exited": 40.0, "pss": 12.0})
        self.assertEqual(r["gate"]["process_samples_by_source"], {"exited": 3, "pss": 3})
        at_peak = {p["pid"]: p for p in r["processes_at_gate_peak"]}
        self.assertEqual((at_peak[101]["gate_source"], at_peak[101]["gate_bytes"]), ("exited", 30 * MIB))

    def test_the_gate_peak_is_the_pss_peak_sample(self):
        probe = FakeProbe(stats={100: {"footprint_bytes": 20 * MIB, "anon_bytes": 10 * MIB, "file_bytes": 50 * MIB},
                                 101: {"footprint_bytes": 10 * MIB, "anon_bytes": 5 * MIB, "file_bytes": 25 * MIB}})
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, probe)
        s.ingest(1.0, "index", ps((100, 1, 61440, "xmustard-api"), (101, 100, 30720, "xmustard-core")))  # ps-RSS 90, PSS 30
        probe._stats[100] = {"footprint_bytes": 45 * MIB, "anon_bytes": 40 * MIB, "file_bytes": 10 * MIB}
        s.ingest(1.1, "query", ps((100, 1, 51200, "xmustard-api")))  # ps-RSS 50, PSS 45
        r = s.report()
        self.assertEqual((r["gate"]["peak_mib"], r["gate"]["peak_step"], r["gate"]["rss_at_peak_mib"]), (45.0, "query", 50.0))
        self.assertEqual((r["rss"]["peak_mib"], r["rss"]["peak_step"]), (90.0, "index"))
        # the detail is the gated sample's
        self.assertEqual({p["pid"] for p in r["processes_at_gate_peak"]}, {100})
        self.assertEqual((r["split_at_gate_peak"]["anon_mib"], r["split_at_gate_peak"]["file_mib"]), (40.0, 10.0))
        d, c = r["components"]["go_daemon"], r["components"]["rust_core_per_call"]
        self.assertEqual((d["at_gate_peak_mib"], d["at_gate_peak_footprint_mib"], c["at_gate_peak_mib"]), (50.0, 45.0, 0.0))
        self.assertEqual((r["step_gate_peak_mib"], r["step_rss_peak_mib"]), ({"index": 30.0, "query": 45.0}, {"index": 90.0, "query": 50.0}))

    def test_a_platform_without_pss_gates_rss(self):
        # macOS has no PSS (phys_footprint is another metric): summed ps-RSS, never below PSS, stays its gate
        self.assertEqual((v2.LinuxProbe.gate_metric, v2.DarwinProbe.gate_metric, v2.NullProbe.gate_metric), ("pss", "rss", "rss"))
        rows = [(100, 1, 20480, "xmustard-api"), (200, 1, 13312, "xmustard-mcp"), (201, 1, 13312, "xmustard-mcp")]
        s = self.sample(rows, {100: {"footprint_bytes": 12 * MIB, "resident_bytes": 20 * MIB}}, metric="rss")
        r = s.report()
        self.assertEqual((r["gate"]["basis"], r["gate"]["peak_mib"], r["rss"]["peak_mib"]), ("rss", 46.0, 46.0))
        self.assertTrue(r["gate"]["metric"].startswith("ps-RSS"), r["gate"]["metric"])
        self.assertEqual(s.validity(), [])
        self.assertEqual(v2.evaluate_gate(r, [])["metric"], "rss")

    def test_one_probe_read_per_process_per_sample(self):
        # the gate adds arithmetic, not reads: each attributed process is probed once per 100 ms sample, as before
        probe = FakeProbe(stats={100: {"footprint_bytes": MIB}})
        s = v2.SamplerV2(roots(shims=(), agent=HARNESS_PID), REGISTRY, probe)
        snap = ps((HARNESS_PID, 1, 30000, "python3"), (100, HARNESS_PID, 20480, "xmustard-api"), (101, 100, 4096, "xmustard-core"),
                  (110, 100, 8192, "gopls"))
        for i in range(3):
            s.ingest(1.0 + i / 10, "x", snap)
        self.assertEqual(dict(probe.calls), {HARNESS_PID: 3, 100: 3, 101: 3, 110: 3})

    def test_linux_probe_tells_an_exited_process_from_an_unreadable_one(self):
        # smaps_rollup gave nothing twice: the probe reads the status again. Gone, or a zombie without VmRSS: it
        # exited after ps listed it (its ps-RSS counts). Still mapping memory: its PSS is unreadable, the run INVALID.
        # Once only: an exec between open and read; the second read sees the new image.
        alive = "Name:\txmustard-api\nState:\tS (sleeping)\nVmRSS:\t   20480 kB\nRssAnon:\t   15360 kB\nRssFile:\t    5120 kB\n"
        zombie = "Name:\txmustard-api\nState:\tZ (zombie)\n"
        rollup = "Rss:              20480 kB\nPss:              15360 kB\n"
        for status, rollups, source in (([alive, None], [None, None], "exited"), ([alive, zombie], [None, None], "exited"),
                                        ([alive, alive], [None, None], "unreadable"), ([alive], [None, rollup], "pss")):
            reads = {"status": status, "smaps_rollup": rollups, "io": [None]}
            fake = unittest.mock.Mock(side_effect=lambda path: reads[os.path.basename(path)].pop(0))
            with unittest.mock.patch.object(v2.LinuxProbe, "_read", fake):
                s = v2.SamplerV2([v2.Root("xmustard-api", 4242, "go_daemon", "owned")], REGISTRY, v2.LinuxProbe())
                s.ingest(1.0, "x", ps((4242, 1, 20480, "xmustard-api")))
            self.assertEqual(s.report()["gate"]["process_samples_by_source"], {source: 1}, (status, rollups))
            self.assertEqual(s.validity() == [], source != "unreadable", s.validity())
            self.assertEqual({k: len(v) for k, v in reads.items() if v and k != "io"}, {}, "every scripted read was made")
        self.assertEqual(s.report()["gate"]["peak_bytes"], 15360 * 1024)

    def test_linux_probe_read_only_treats_missing_process_as_gone(self):
        with unittest.mock.patch("builtins.open", side_effect=PermissionError(errno.EACCES, "denied")):
            with self.assertRaises(PermissionError):
                v2.LinuxProbe._read("/proc/1/smaps_rollup")
        for error in (FileNotFoundError(errno.ENOENT, "gone"), ProcessLookupError(errno.ESRCH, "gone")):
            with unittest.mock.patch("builtins.open", side_effect=error):
                self.assertIsNone(v2.LinuxProbe._read("/proc/1/status"))

    def test_linux_probe_permission_error_is_unreadable_not_exited(self):
        alive = "Name:\txmustard-api\nState:\tS (sleeping)\nVmRSS:\t20480 kB\n"

        def read(path):
            if path.endswith("/smaps_rollup"):
                raise PermissionError(errno.EACCES, "denied")
            if path.endswith("/status"):
                return alive
            return None
        with unittest.mock.patch.object(v2.LinuxProbe, "_read", side_effect=read):
            s = v2.SamplerV2([v2.Root("xmustard-api", 4242, "go_daemon", "owned")], REGISTRY, v2.LinuxProbe())
            s.ingest(1.0, "x", ps((4242, 1, 20480, "xmustard-api")))
        self.assertEqual(s.report()["gate"]["process_samples_by_source"], {"unreadable": 1})
        self.assertTrue(any(p.startswith("PSS unreadable") for p in s.validity()), s.validity())

    def test_zero_rss_owned_process_still_gets_a_pss_probe(self):
        probe = FakeProbe(stats={100: {"resident_bytes": 1}})
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, probe)
        s.ingest(1.0, "x", ps((100, 1, 0, "xmustard-api")))
        self.assertEqual(probe.calls[100], 1)
        self.assertEqual(s.report()["gate"]["process_samples_by_source"], {"unreadable": 1})
        self.assertTrue(s.validity())

    def test_the_core_runs_from_a_copy_only_this_run_maps(self):
        # PSS divides a file page among every process that maps it: a core another process runs from the same
        # file would make the tree read low
        with tempfile.TemporaryDirectory() as d:
            src, out = os.path.join(d, "xmustard-core"), os.path.join(d, "bin")
            with open(src, "wb") as f:
                f.write(b"\x7fELF core")
            os.chmod(src, 0o755)
            os.makedirs(out)
            dest = v2.private_copy(src, out)
            relay_src = os.path.join(d, "relay", "xmustard-core")
            os.makedirs(os.path.dirname(relay_src))
            shutil.copy2(src, relay_src)
            relay = v2.private_copy(relay_src, out, "relay")
            self.assertNotEqual(dest, relay)
            self.assertEqual((os.path.basename(dest), os.path.basename(relay)), ("xmustard-core", "xmustard-core"))
            self.assertTrue(os.path.isfile(dest) and os.path.isfile(relay))
            self.assertNotEqual(os.stat(dest).st_ino, os.stat(src).st_ino)
            self.assertEqual((v2.sha_file(dest), os.access(dest, os.X_OK)), (v2.sha_file(src), True))
            self.assertEqual(REGISTRY.classify(os.path.basename(dest)), ("rust_core_per_call", "owned"))
            self.assertEqual(REGISTRY.classify(os.path.basename(dest), "serve"), ("rust_index_service", "owned"))
            self.assertTrue(REGISTRY.is_owned_binary(os.path.basename(dest)))
            self.assertTrue(os.path.basename(dest).startswith("xmustard"))  # mirrors Go ownedProcessName
            relay_path = os.path.join(d, "relay", "xmustard-relay")
            with open(relay_path, "wb") as f:
                f.write(b"\x7fELF relay")
            os.chmod(relay_path, 0o755)
            relay_copy = v2.private_copy(relay_path, out, "relay")
            self.assertEqual(os.path.basename(relay_copy), "xmustard-relay")
            self.assertEqual(REGISTRY.classify(os.path.basename(relay_copy)), ("mcp_access", "owned"))
            self.assertTrue(REGISTRY.is_owned_binary(os.path.basename(relay_copy)))
            self.assertTrue(os.path.basename(relay_copy).startswith("xmustard"))  # mirrors Go ownedProcessName

    def test_cmd_run_provenance_uses_the_core_copy(self):
        with tempfile.TemporaryDirectory() as d:
            api, mcp, source_core = [os.path.join(d, name) for name in ("api", "mcp", "xmustard-core")]
            for path in (api, mcp, source_core):
                with open(path, "wb") as f:
                    f.write(path.encode())
            seen = {}

            def build(_source_root, bin_dir, _core_bin):
                os.makedirs(bin_dir)
                return api, mcp, source_core

            def provenance(_source_root, _api_bin, _mcp_bin, core, _scripts):
                seen["core"] = core
                return {"binaries_sha256": {}, "head": None}

            args = types.SimpleNamespace(workstream=None, baseline=None, core_worker=False, ledger="ledger", source_root=d,
                                         out=os.path.join(d, "out"), fixture_cache=d, core_bin=None, relay_bin=None,
                                         keep=False, rounds=1, repeat=1, require_parity_claim=False)
            with unittest.mock.patch.object(v2, "default_probe", return_value=FakeProbe()), \
                    unittest.mock.patch.object(v2, "load_json", side_effect=[LEDGER, FIXTURES]), \
                    unittest.mock.patch.object(v2, "select_scenarios", return_value=[]), \
                    unittest.mock.patch.object(v2, "build_binaries_from", side_effect=build), \
                    unittest.mock.patch.object(v2, "provenance_for", side_effect=provenance), \
                    unittest.mock.patch.object(v2, "overall_verdict", return_value="PASS"), \
                    unittest.mock.patch.object(v2, "parity_claim", return_value={"established": False}), \
                    unittest.mock.patch.object(v2, "ledger_view", return_value={}), \
                    unittest.mock.patch.object(v2, "write_reports"), \
                    unittest.mock.patch.object(v2, "exit_code", return_value=0):
                self.assertEqual(v2.cmd_run(args), 0)
            self.assertEqual(os.path.basename(seen["core"]), "xmustard-core")
            self.assertNotEqual(seen["core"], source_core)

    def test_provenance_hashes_private_core_copy(self):
        with tempfile.TemporaryDirectory() as d:
            api, mcp, src = [os.path.join(d, name) for name in ("api", "mcp", "core")]
            for path in (api, mcp, src):
                with open(path, "wb") as f:
                    f.write(path.encode())
            os.makedirs(os.path.join(d, "bin"))
            private = v2.private_copy(src, os.path.join(d, "bin"), "core")
            with open(src, "wb") as f:
                f.write(b"changed after copy")
            result = unittest.mock.Mock(stdout="")
            with unittest.mock.patch.object(v2, "run", return_value=result):
                provenance = v2.provenance_for(d, api, mcp, private, [])
            self.assertEqual(provenance["binaries_sha256"]["xmustard-core"], v2.sha_file(private))
            self.assertNotEqual(provenance["binaries_sha256"]["xmustard-core"], v2.sha_file(src))


class GateVerdict(unittest.TestCase):
    def rep(self, peak):
        return {"gate": {"peak_bytes": peak}}

    def test_boundary_and_invalidity(self):
        self.assertEqual(v2.evaluate_gate(self.rep(100_000_000), [])["verdict"], "PASS")
        self.assertEqual(v2.evaluate_gate(self.rep(100_000_001), [])["verdict"], "FAIL")
        low = v2.evaluate_gate(self.rep(10), ["workload incomplete"])
        self.assertEqual(low["verdict"], "INVALID")
        self.assertFalse(low["passed"])
        self.assertEqual(v2.evaluate_gate(self.rep(1), [])["limit_mib"], 95.4)
        # each scenario verdict names the metric that decided it
        self.assertEqual(v2.evaluate_gate({"gate": {"peak_bytes": 1, "basis": "pss"}}, [])["metric"], "pss")


class PlatformDecoders(unittest.TestCase):
    def test_rusage_v4(self):
        vals = [0] * v2.RUSAGE_V4_FIELDS
        vals[6], vals[7], vals[16], vals[17], vals[28] = 111, 222, 333, 444, 555
        buf = b"\0" * 16 + struct.pack(f"<{v2.RUSAGE_V4_FIELDS}Q", *vals) + b"\0" * 64
        self.assertEqual(v2.unpack_rusage_v4(buf), {"resident_bytes": 111, "footprint_bytes": 222, "io_read_bytes": 333,
                                                    "io_written_bytes": 444, "lifetime_max_footprint_bytes": 555})

    def test_task_vm_info(self):
        vals = [0] * 23
        vals[0], vals[1], vals[2] = 1 << 40, 42, 16384  # virtual size, regions, page size
        vals[3], vals[4] = 20 << 20, 31 << 20  # resident, resident peak
        vals[7], vals[8], vals[9], vals[10] = 15 << 20, 22 << 20, 5 << 20, 9 << 20  # internal(+peak), external(+peak)
        vals[16], vals[19], vals[22] = 1 << 20, 18 << 20, 40 << 20  # compressed, phys_footprint, ledger footprint peak
        raw = struct.pack(v2.TASK_VM_INFO_STRUCT, *vals) + b"\0" * 128
        st = v2.unpack_task_vm_info(raw)
        self.assertEqual(st["anon_bytes"] + st["file_bytes"], st["resident_bytes"])
        self.assertEqual((st["hwm_bytes"], st["compressed_bytes"], st["footprint_bytes"]), (31 << 20, 1 << 20, 18 << 20))
        self.assertEqual(struct.calcsize(v2.TASK_VM_INFO_STRUCT), 176)

    def test_linux_proc_parsers(self):
        status = "Name:\txmustard-api\nVmHWM:\t   30000 kB\nVmRSS:\t   20000 kB\nRssAnon:\t   15000 kB\nRssFile:\t    4500 kB\nRssShmem:\t     500 kB\n"
        rollup = ("55d0-7ff [rollup]\nRss:              20000 kB\nPss:              17000 kB\nPss_Anon:         15000 kB\n"
                  "Pss_File:          2000 kB\nPrivate_Clean:      800 kB\nPrivate_Dirty:    15200 kB\nSwap: 0 kB\n")
        io = "rchar: 1000\nwchar: 2000\nsyscr: 5\nread_bytes: 4096\nwrite_bytes: 8192\n"
        st = v2.linux_stats(status, rollup, io)
        self.assertEqual(st["resident_bytes"], 20000 * 1024)
        self.assertEqual(st["footprint_bytes"], 17000 * 1024)
        self.assertEqual(st["uss_bytes"], 16000 * 1024)
        self.assertEqual((st["anon_bytes"], st["file_bytes"], st["shmem_bytes"]), (15000 * 1024, 4500 * 1024, 500 * 1024))
        self.assertEqual(st["hwm_bytes"], 30000 * 1024)
        self.assertEqual((st["io_read_bytes"], st["io_written_bytes"], st["io_rchar"]), (4096, 8192, 1000))
        self.assertIsNone(v2.linux_stats(status, None, None).get("footprint_bytes"))

    def test_split_reconciles_with_rss(self):
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY,
                         FakeProbe(stats={100: {"footprint_bytes": 1, "anon_bytes": 2 * 2**20, "file_bytes": 2**20, "shmem_bytes": 2**20}}))
        s.ingest(1.0, "x", ps((100, 1, 4096, "xmustard-api")))
        sp = s.report()["split_at_gate_peak"]
        self.assertEqual((sp["anon_mib"], sp["file_mib"], sp["shmem_mib"], sp["complete"]), (2.0, 1.0, 1.0, True))

    def test_procargs2(self):
        raw = struct.pack("<i", 3) + b"/b/xmustard-core\0\0\0\0xmustard-core\0serve\0--x\0HOME=/h\0"
        self.assertEqual(v2.parse_procargs2(raw), "serve")
        self.assertIsNone(v2.parse_procargs2(struct.pack("<i", 1) + b"/b/x\0\0x\0"))

    @unittest.skipUnless(sys.platform == "darwin", "macOS probe")
    def test_darwin_probe_reads_a_live_child(self):
        p = subprocess.Popen(["sleep", "5"])
        time.sleep(0.5)  # let exec settle so RSS is stable between the two reads
        try:
            probe = v2.DarwinProbe()
            st = probe.stats(p.pid)
            self.assertGreater(st["footprint_bytes"], 0)
            self.assertGreaterEqual(st["lifetime_max_footprint_bytes"], st["footprint_bytes"])
            self.assertEqual(st["anon_bytes"] + st["file_bytes"], st["resident_bytes"])
            self.assertGreaterEqual(st["hwm_bytes"], st["resident_bytes"])
            out = subprocess.run(["ps", "-o", "rss=", "-p", str(p.pid)], capture_output=True, text=True).stdout
            self.assertEqual(int(out) * 1024, st["resident_bytes"])  # the split reconciles with ps RSS
        finally:
            p.kill()
            p.wait()

    @unittest.skipUnless(sys.platform.startswith("linux"), "Linux probe")
    def test_linux_probe_reads_a_live_child(self):
        p = subprocess.Popen(["sleep", "5"])
        time.sleep(0.5)
        try:
            probe = v2.LinuxProbe()
            st = probe.stats(p.pid)
            self.assertGreater(st["resident_bytes"], 0)
            self.assertEqual(st["anon_bytes"] + st["file_bytes"] + (st["shmem_bytes"] or 0), st["resident_bytes"])
            self.assertGreater(st["footprint_bytes"], 0)  # PSS from smaps_rollup
            self.assertGreaterEqual(st["hwm_bytes"], st["resident_bytes"])
            out = subprocess.run(["ps", "-o", "rss=", "-p", str(p.pid)], capture_output=True, text=True).stdout
            self.assertEqual(int(out) * 1024, st["resident_bytes"])
            self.assertEqual(probe.argv1(p.pid), "5")
        finally:
            p.kill()
            p.wait()

    def test_live_ps_parses_and_attributes_this_platform(self):
        # the exact ps invocation v1 and v2 use, on this platform (procps on Linux runners)
        p = subprocess.Popen(["sleep", "5"])
        time.sleep(0.3)
        try:
            out = subprocess.run(v2.PS_CMD, capture_output=True, check=True).stdout.decode(errors="replace")
            procs, children = v2.parse_ps(out)
            self.assertEqual(procs[p.pid].comm, "sleep")
            self.assertEqual(procs[p.pid].ppid, os.getpid())
            self.assertGreater(procs[p.pid].rss_kib, 0)
            self.assertIn(p.pid, children[os.getpid()])
            _, rows = v2.attribute(procs, children, [v2.Root("self", os.getpid(), "go_daemon", "owned")], REGISTRY)
            self.assertEqual(rows[p.pid][:2], ("unclassified:sleep", "owned"))
        finally:
            p.kill()
            p.wait()


class Accounting(unittest.TestCase):
    def test_result_accounting(self):
        body = json.dumps({"hits": [], "coverage": {"work": {"files_parsed": 3, "bytes_parsed": 900, "graph_cache": "miss"}}})
        r = v2.result_accounting({"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": body}], "_meta": {"usage": {"x": 1}}}})
        self.assertEqual(r["content_bytes"], len(body))
        self.assertEqual(r["est_tokens"], -(-len(body) // 4))
        self.assertEqual(r["work"], {"files_parsed": 3, "bytes_parsed": 900})
        self.assertEqual(r["meta_usage"], {"x": 1})
        self.assertIsNone(r["error"])
        self.assertTrue(v2.result_accounting({"result": {"content": [{"text": "boom"}], "isError": True}})["error"].startswith("isError"))
        self.assertIn("rpc -32000", v2.result_accounting({"error": {"code": -32000, "message": "busy"}})["error"])
        tools = [{"name": "search", "inputSchema": {"type": "object"}}]
        listed = v2.result_accounting({"result": {"tools": tools}})
        self.assertEqual(listed["content_bytes"], len(json.dumps(tools, separators=(",", ":"))))
        page = v2.result_accounting({"result": {"contents": [{"uri": "x", "blob": "QUJD" * 100}], "_meta": {}}})
        self.assertEqual((page["content_bytes"], page["est_tokens"]), (400, 100))

    def test_usage_summary(self):
        u = v2.UsageLog()
        u.record(name="search", transport="stdio", arg_bytes=10, request_bytes=80, response_bytes=500, content_bytes=400,
                 est_tokens=100, latency_ms=20.0, work={"files_parsed": 2}, error=None)
        u.record(name="search", transport="stdio", arg_bytes=12, request_bytes=82, response_bytes=300, content_bytes=200,
                 est_tokens=50, latency_ms=40.0, work={"files_parsed": 0}, error="isError: x")
        s = u.summary()["per_tool"]["search"]
        self.assertEqual((s["calls"], s["errors"], s["arg_bytes"], s["response_bytes"], s["est_tokens"]), (2, 1, 22, 800, 150))
        self.assertEqual(s["work"], {"files_parsed": 2})
        self.assertEqual(s["latency_ms"]["max"], 40.0)

    def test_sse_parsing(self):
        body = 'event: message\ndata: {"jsonrpc":"2.0","method":"notifications/progress"}\n\nid: 7\ndata: {"jsonrpc":"2.0",\ndata: "id":3,"result":{}}\n\n'
        msgs = v2.parse_sse_messages(body)
        self.assertEqual(len(msgs), 2)
        self.assertEqual(msgs[1]["id"], 3)


class StubMcp(http.server.BaseHTTPRequestHandler):
    """A tiny Streamable HTTP MCP server: JSON for initialize, SSE for tools/call."""

    def log_message(self, *a):
        pass

    def do_POST(self):
        if self.path != "/mcp":
            self.send_response(404)
            self.end_headers()
            return
        msg = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if "id" not in msg:
            self.send_response(202)
            self.end_headers()
            return
        if msg["method"] == "initialize":
            out = json.dumps({"jsonrpc": "2.0", "id": msg["id"], "result": {"protocolVersion": "2025-06-18", "capabilities": {}}}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Mcp-Session-Id", "s-1")
        else:
            assert self.headers.get("Mcp-Session-Id") == "s-1"
            text = json.dumps({"coverage": {"work": {"files_parsed": 1}}, "watcher_state": "on"})
            res = {"jsonrpc": "2.0", "id": msg["id"], "result": {"content": [{"type": "text", "text": text}]}}
            out = ('data: {"jsonrpc":"2.0","method":"notifications/progress","params":{}}\n\n' + "data: " + json.dumps(res) + "\n\n").encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def do_DELETE(self):
        self.send_response(204)
        self.end_headers()


class HttpTransport(unittest.TestCase):
    def setUp(self):
        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), StubMcp)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.base = f"http://127.0.0.1:{self.srv.server_address[1]}"

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def test_client_session_sse_and_accounting(self):
        self.assertEqual(v2.probe_http_mcp(self.base), (True, "initialize answered"))
        u = v2.UsageLog()
        c = v2.HttpMcp(self.base, usage=u, agent="a1")
        c.call("initialize", v2.INIT_PARAMS)
        self.assertEqual((c.session, c.protocol), ("s-1", "2025-06-18"))
        r = c.tool("search", {"workspace_id": "w", "query": "q"})
        self.assertEqual(v2.tool_body(r)["watcher_state"], "on")
        c.stop()
        s = u.summary()["per_tool"]["search"]
        self.assertEqual((s["calls"], s["errors"], s["transports"], s["work"]), (1, 0, ["http"], {"files_parsed": 1}))
        self.assertGreater(s["response_bytes"], s["content_bytes"])

    def test_absent_endpoint(self):
        class NoMcp(StubMcp):
            def do_POST(self):
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), NoMcp)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        try:
            ok, detail = v2.probe_http_mcp(f"http://127.0.0.1:{srv.server_address[1]}")
            self.assertFalse(ok)
            self.assertIn("404", detail)
        finally:
            srv.shutdown()
            srv.server_close()


class Features(unittest.TestCase):
    def test_detection_and_presence(self):
        f = v2.FeatureState(FIXTURES["feature_probes"])
        f.observe({"coverage": {"truncated": True, "indexed_files": 800, "eligible_files": 2632, "max_files": 800},
                   "freshness": {"watcher_state": "off"}})
        self.assertFalse(v2.feature_present("uncapped_index", f.values["uncapped_index"]))
        self.assertFalse(v2.feature_present("watcher", f.values["watcher"]))
        self.assertFalse(v2.feature_present("static_embeddings", f.values.get("static_embeddings")))
        g = v2.FeatureState(FIXTURES["feature_probes"])
        g.observe({"coverage": {"truncated": False, "snapshot_generation": 4}, "watcher_state": "watching",
                   "semantic_lane": {"state": "on", "kind": "static"}})
        for feat in ("uncapped_index", "watcher", "static_embeddings", "resident_index"):
            self.assertTrue(v2.feature_present(feat, g.values[feat]), feat)

    def test_objects_need_an_explicit_on_state(self):
        for v in ({"kind": "static"}, {"enabled": False}, {"state": "off"}, {"status": "disabled", "kind": "x"},
                  {"enabled": True, "state": "stopped"}, {}, ["on"], [], None, False, 0, "", "Off", "none", "unavailable"):
            self.assertFalse(v2.feature_present("static_embeddings", v), v)
            self.assertFalse(v2.feature_present("watcher", v), v)
        for v in ({"state": "on", "kind": "static"}, {"enabled": True}, {"status": "watching"}, "watching", True, 1):
            self.assertTrue(v2.feature_present("watcher", v), v)

    def test_an_off_observation_is_kept_over_later_on_ones(self):
        f = v2.FeatureState(FIXTURES["feature_probes"])
        f.observe({"watcher_state": "watching", "semantic_lane": {"state": "on"}})
        f.observe({"watcher_state": {"state": "off"}, "semantic_lane": {"enabled": False}})
        f.observe({"watcher_state": "watching", "semantic_lane": {"state": "on"}})
        self.assertFalse(v2.feature_present("watcher", f.values["watcher"]))
        self.assertFalse(v2.feature_present("static_embeddings", f.values["static_embeddings"]))

    def test_snapshot_generation_counter_and_the_swap_scenario(self):
        f = v2.FeatureState(FIXTURES["feature_probes"])
        for g in (3, 5, 4):
            f.observe({"freshness": {"snapshot_generation": g}})
        self.assertEqual(f.values["resident_index"], {"state": "on", "min": 3, "max": 5, "observations": 3})
        f.observe({"freshness": {"snapshot_generation": "n/a"}})
        self.assertFalse(v2.feature_present("resident_index", f.values["resident_index"]))
        sc = v2.SCENARIOS["snapshot-swap-under-load"]
        self.assertIn("resident_index", sc["requires"])  # skipped, never a nominal PASS, until WS-14 emits the marker
        self.assertEqual(v2.SCENARIOS["watcher-on"]["requires"], ["watcher"])

    def test_parity_claim_needs_every_scenario_and_feature(self):
        good = {"http_mcp": True, "watcher": "on", "static_embeddings": {"state": "on", "kind": "static"},
                "uncapped_index": {"truncated": False}, "resident_index": {"state": "on", "min": 1, "max": 2, "observations": 2}}
        gate = {"passed": True, "verdict": "PASS"}
        scen = {n: {"status": "ran", "gate": dict(gate), "features": dict(good)} for n in v2.SCENARIOS}
        rep = {"scenarios": scen, "grammars": {"count": 17, "required": 17}}
        self.assertEqual(v2.parity_claim(rep, FIXTURES), {"established": True, "missing": []})
        rep2 = copy.deepcopy(rep)
        rep2["scenarios"]["watcher-on"] = {"status": "skipped", "reason": "feature absent"}
        rep2["scenarios"]["agents-2"]["features"]["http_mcp"] = False
        rep2["grammars"]["count"] = 4
        claim = v2.parity_claim(rep2, FIXTURES)
        self.assertFalse(claim["established"])
        text = " ".join(claim["missing"])
        for needle in ("watcher-on: skipped", "http_mcp: absent in 1", "grammars: 4 of 17"):
            self.assertIn(needle, text)


class Ledger(unittest.TestCase):
    def test_real_reference(self):
        ref = REAL_LEDGER["reference_measurement"]
        self.assertIn(ref["scenario"], v2.SCENARIOS)
        self.assertRegex(ref["base_commit"], r"^[0-9a-f]{40}$")
        for key in ("component_p50_mib", "component_footprint_p50_mib"):
            self.assertTrue(set(ref.get(key) or {}) <= {c["process"] for c in REAL_LEDGER["components"].values()} | {"git_child"}, key)
        for wid in ref.get("included", []) + ref.get("merged_since", []):
            self.assertIn(wid, REAL_LEDGER["workstreams"])
        self.assertFalse(set(ref.get("included", [])) & set(ref.get("merged_since", [])))
        self.assertEqual(ref["gate_peak_mib"], v2.median(ref["gate_peak_mib_repeats"]))

    def test_reference_on_the_heads_basis_and_lines_already_measured(self):
        led = copy.deepcopy(LEDGER)
        led["reference_measurement"]["component_footprint_p50_mib"] = {"rust_core_per_call": 4.0, "mcp_access": 8.0}
        view = {"v1-workload": {"gate_peak_mib": 80.0, "tree_all_peak_mib": 80.0,
                                "components_p50_mib": {"rust_core_per_call": 9.0, "mcp_access": 16.0},
                                "components_footprint_p50_mib": {"rust_core_per_call": 7.5, "mcp_access": 8.0}}}
        design = {d["process"]: d for d in v2.ledger_check(led, "WS-16", view, view)["rows"][0]["design"]}
        # footprint against the footprint reference (4 + 3), not the RSS one (6.2 + 3)
        self.assertEqual((design["rust_core_per_call"]["allowed_mib"], design["rust_core_per_call"]["over"]), (7.0, True))
        rss_only = {"v1-workload": dict(view["v1-workload"], components_footprint_p50_mib={})}
        design = {d["process"]: d for d in v2.ledger_check(led, "WS-16", rss_only, rss_only)["rows"][0]["design"]}
        self.assertEqual((design["rust_core_per_call"]["allowed_mib"], design["rust_core_per_call"]["basis"]), (9.2, "RSS p50"))
        # a reference measured after WS-01 and WS-08 merged holds their lines: they are not projected again
        rec = {r["process"]: r for r in v2.ledger_reconcile(LEDGER, included=["WS-01", "WS-08"])["per_process"]}
        self.assertEqual((rec["go_daemon"]["lines_in_measurement_mib"], rec["go_daemon"]["projected_steady_mib"]), (4.5, 42.0))
        led["reference_measurement"]["included"] = ["WS-01", "WS-08"]
        self.assertEqual({r["process"]: r for r in v2.ledger_reconcile(led)["per_process"]}["go_daemon"]["projected_steady_mib"], 42.0)

    def test_the_agent_loop_line_is_reported_beside_the_7_2_sums(self):
        line = LEDGER["components"]["agent_loop"]
        self.assertEqual(line["process"], v2.AGENT_COMPONENT)
        self.assertEqual(v2.design_lines(LEDGER)[v2.AGENT_COMPONENT], {"steady": line["steady_mib"], "peak": line["peak_mib"]})
        rec, without = v2.ledger_reconcile(LEDGER), copy.deepcopy(LEDGER)
        del without["components"]["agent_loop"]
        before = v2.ledger_reconcile(without)
        for k in ("design_steady_mib", "design_peak_mib_7_2_method", "design_peak_mib_with_query_overlap", "over_design"):
            self.assertEqual(rec[k], before[k], k)  # §7.2 does not list the agent, so its sums do not move
        self.assertAlmostEqual(rec["design_peak_mib_with_agent_loop"], rec["design_peak_mib_7_2_method"] + line["peak_mib"], places=1)
        self.assertEqual(rec["fits_with_agent_loop"], rec["design_peak_mib_with_agent_loop"] <= rec["gate_mib"])
        # the design check bounds the agent on its own scenario and does not touch the others
        def view(agent):
            return {"agent-loop": {"gate_peak_mib": 50.0, "components_p50_mib": {v2.AGENT_COMPONENT: agent}}}
        over = line["steady_mib"] + LEDGER["tolerance"]["component_p50_mib"] + 0.5
        chk = v2.ledger_check(LEDGER, "unlisted", view(over), view(line["steady_mib"]))
        self.assertEqual(chk["verdict"], "FAIL")
        self.assertIn(f"{v2.AGENT_COMPONENT} RSS p50 {over} MiB", chk["note"])

    def test_real_ledger_is_consistent(self):
        procs = {c["process"] for c in LEDGER["components"].values() if c["process"]}
        roles = {r["component"] for r in LEDGER["process_roles"]["rules"]}
        items = set(LEDGER["go_daemon_suballocation"]["items"])
        self.assertEqual(LEDGER["gate"]["limit_bytes"], v2.GATE_BYTES)
        # the ledger names the metric the code gates (G5.10, 2026-10-23)
        self.assertTrue(LEDGER["gate"]["metric"].startswith("PSS"), LEDGER["gate"]["metric"])
        self.assertIn("G5.10", LEDGER["gate"]["note"])
        # WS-00..WS-63, plus the Open Code Review adoption's new workstreams as they land
        self.assertEqual(sorted(LEDGER["workstreams"]), [f"WS-{i:02d}" for i in range(64)] + ["WS-65", "WS-66"])
        for wid, w in LEDGER["workstreams"].items():
            self.assertTrue(w["process"] is None or w["process"] in procs | roles, wid)
            for sc in w.get("scenarios", []):
                self.assertIn(sc, v2.SCENARIOS, wid)
                self.assertNotIn("requires", v2.SCENARIOS[sc], f"{wid}: a designated scenario must run on the base too")
            if "item" in w:
                self.assertEqual(w["process"], "go_daemon", wid)
                self.assertIn(w["item"], items, wid)
        for p in procs:
            self.assertIn(p, roles | {"go_daemon"}, p)
        for k in ("tree_peak_mib", "component_p50_mib", "v1_crosscheck_mib"):
            self.assertIsInstance(LEDGER["tolerance"][k], (int, float), k)
        self.assertEqual(LEDGER["reconciliation"]["status"], "open")
        # the absolute gate on a designated scenario blocks only where the workstream's acceptance is that gate
        opted = {wid for wid, w in LEDGER["workstreams"].items() if w.get("gate_blocking")}
        self.assertEqual(opted, {"WS-13", "WS-30", "WS-55"})
        for wid in opted:
            self.assertTrue(LEDGER["workstreams"][wid].get("scenarios"), wid)

    def test_reconcile_reports_the_overcommit_and_exits_nonzero(self):
        rec = v2.ledger_reconcile(LEDGER)
        by = {r["process"]: r for r in rec["per_process"]}
        self.assertGreater(by["rust_index_service"]["workstream_lines_mib"], by["rust_index_service"]["design_steady_mib"])
        self.assertEqual((by["go_daemon"]["design_steady_mib"], by["go_daemon"]["projected_steady_mib"]), (27.0, 46.5))
        self.assertIn("go_daemon", rec["over_design"])
        items = {i["item"]: i for i in rec["go_daemon_items"]}
        self.assertTrue(items["governance_caches"]["over"])
        self.assertFalse(items["runtime_base"]["over"])  # a base item is compared at the process level only
        self.assertEqual(set(items["unallocated"]["workstreams"]), {"WS-43", "WS-45", "WS-51"})
        self.assertAlmostEqual(sum(i["workstream_lines_mib"] for i in items.values()), by["go_daemon"]["workstream_lines_mib"])
        self.assertTrue(rec["fits_7_2_method"])
        self.assertFalse(rec["fits_with_query_overlap"])
        self.assertIn("WS-55", rec["workstreams_without_a_line"])
        measured = v2.ledger_reconcile(LEDGER, {"source": "this run", "component_p50_mib": {"go_daemon": 10.0}})
        self.assertEqual(({r["process"]: r for r in measured["per_process"]})["go_daemon"]["projected_steady_mib"], 37.7)
        self.assertEqual(measured["measured_from"], "this run")
        with unittest.mock.patch("sys.stdout"), unittest.mock.patch("sys.stderr"):
            self.assertEqual(v2.main(["ledger"]), 1)  # open reconciliation: nonzero until the owner decides
        fitted = copy.deepcopy(LEDGER)
        for w in fitted["workstreams"].values():
            w["line_mib"] = 0 if w["line_mib"] is not None else None
        fitted["reference_measurement"]["component_p50_mib"] = {"go_daemon": 18.8}
        self.assertEqual(v2.ledger_reconcile(fitted)["over_design"], [])

    def view(self, peak, daemon, mcp=20.0, tree_all=None, ext=None, fp=None):
        v = {"gate_peak_mib": peak, "tree_all_peak_mib": tree_all if tree_all is not None else peak,
             "components_p50_mib": {"go_daemon": daemon, "mcp_access": mcp}, "externals_peak_mib": ext or {}}
        if fp:
            v["components_footprint_p50_mib"] = fp
        return {"v1-workload": v}

    def check(self, ws, head, base):
        return v2.ledger_check(LEDGER, ws, head, base)

    def test_lines_are_enforced_with_resolution_verdicts(self):
        tol = LEDGER["tolerance"]
        base = self.view(80.0, 20.0)
        ok = self.check("WS-01", self.view(80.0 + 3 + tol["tree_peak_mib"], 20.0 + 3), base)
        self.assertEqual(ok["verdict"], "PASS", ok)
        self.assertFalse(ok["blocking"])
        self.assertEqual(self.check("WS-01", self.view(80.0 + 3 + tol["tree_peak_mib"] + 0.5, 23.0), base)["verdict"], "FAIL")
        self.assertEqual(self.check("WS-01", self.view(80.0, 20.0 + 3 + tol["component_p50_mib"] + 0.1), base)["verdict"], "FAIL")
        # a 0.2 MiB line cannot be resolved with a 3 MiB tolerance: held, but not reported as passed
        small = self.check("WS-03", self.view(80.0, 22.0), base)
        self.assertEqual(small["verdict"], "BELOW_RESOLUTION")
        self.assertFalse(small["blocking"])
        self.assertEqual(self.check("WS-03", self.view(80.0, 20.0 + 0.2 + 3.1), base)["verdict"], "FAIL")
        # WS-25's 2 MiB saving is below resolution: an unchanged process is not a delivered saving
        ws25 = self.check("WS-25", {"v1-workload": dict(base["v1-workload"], components_p50_mib={"go_daemon": 20.0, "mcp_access": 20.0,
                                                                                                "rust_core_per_call": 6.0})},
                          {"v1-workload": dict(base["v1-workload"], components_p50_mib={"go_daemon": 20.0, "mcp_access": 20.0,
                                                                                        "rust_core_per_call": 6.0})})
        self.assertEqual(ws25["verdict"], "BELOW_RESOLUTION", ws25)
        # WS-49's resolvable -4 saving must show at least 1 MiB (line + tolerance)
        self.assertEqual(self.check("WS-49", self.view(80.0, 20.0), base)["verdict"], "FAIL")
        self.assertEqual(self.check("WS-49", self.view(78.0, 18.5), base)["verdict"], "PASS")
        # unlisted work and a null line default to 0 MiB, and are below resolution when they hold
        self.assertEqual(self.check("not-a-workstream", self.view(80.0 + tol["tree_peak_mib"] + 0.5, 20.0), base)["verdict"], "FAIL")
        self.assertEqual(self.check("not-a-workstream", base, base)["verdict"], "BELOW_RESOLUTION")
        self.assertEqual(self.check("WS-55", base, base)["line_mib"], 0.0)
        # no common scenario is a failure, not a pass
        self.assertEqual(self.check("WS-01", {}, base)["verdict"], "FAIL")

    def test_every_owned_component_is_checked_not_only_the_workstreams(self):
        base = self.view(78.7, 18.8, fp={"go_daemon": 12.0, "mcp_access": 15.0})
        head = self.view(88.6, 28.3, fp={"go_daemon": 21.5, "mcp_access": 15.0})  # +9.5 MiB of daemon
        for ws in ("unlisted", "WS-10", "WS-24", "WS-14"):
            chk = self.check(ws, head, base)
            self.assertEqual(chk["verdict"], "FAIL", ws)
            self.assertIn("go_daemon", chk["note"])
        # mcp_access has its own measured tolerance (5 MiB)
        noisy = self.view(78.7, 18.8, fp={"go_daemon": 12.0, "mcp_access": 19.5})
        self.assertNotEqual(self.check("WS-10", noisy, base)["verdict"], "FAIL")

    def test_moving_work_into_an_external_process_is_not_a_saving(self):
        base = self.view(30.0, 30.0, mcp=0.0, tree_all=30.0)
        head = self.view(20.0, 20.0, mcp=0.0, tree_all=45.0, ext={"runner_command": 25.0})  # daemon -> node helper
        for ws in ("WS-49", "unlisted", "WS-03"):
            chk = self.check(ws, head, base)
            self.assertEqual(chk["verdict"], "FAIL", (ws, chk["note"]))
            self.assertEqual(chk["rows"][0]["externals_new"], ["runner_command"])
        row = self.check("WS-49", head, base)["rows"][0]
        self.assertEqual((row["process"]["delta_mib"], row["process"]["credited_mib"]), (-10.0, 0.0))
        # a real saving with no external growth is credited
        self.assertEqual(self.check("WS-49", self.view(24.0, 24.0, mcp=0.0), base)["verdict"], "PASS")

    def test_design_check_catches_accumulated_small_overruns(self):
        # each step is inside every per-PR tolerance, but the daemon walks past its design line
        daemon, base_peak = 18.8, 78.7
        verdicts = []
        for step in range(6):
            base = self.view(base_peak, daemon, fp={"go_daemon": daemon, "mcp_access": 15.0})
            daemon += 2.5
            base_peak += 2.5
            head = self.view(base_peak, daemon, fp={"go_daemon": daemon, "mcp_access": 15.0})
            verdicts.append(self.check("WS-03", head, base)["verdict"])
        self.assertEqual(verdicts[:4], ["BELOW_RESOLUTION"] * 4)  # 21.3 .. 28.8 MiB: within 27 + 3
        self.assertEqual(verdicts[4:], ["FAIL", "FAIL"])  # 31.3 MiB: over the design line whatever the delta
        design = {d["process"]: d for d in self.check("WS-03", head, base)["rows"][0]["design"]}
        self.assertTrue(design["mcp_access"]["grandfathered"])  # over its 0 MiB line at the reference: delta check only
        self.assertFalse(design["go_daemon"]["ok"])

    def test_designated_scenarios_and_ceiling_elsewhere(self):
        tol = LEDGER["tolerance"]
        base = {"v1-workload": self.view(80.0, 20.0)["v1-workload"], "agents-2-small": self.view(60.0, 18.0)["v1-workload"]}
        # WS-13: the frozen v1 workload keeps its stdio shims, so the saving is demanded only on agents-2-small
        head = {"v1-workload": base["v1-workload"], "agents-2-small": self.view(40.0, 18.5, mcp=0.0)["v1-workload"]}
        chk = self.check("WS-13", head, base)
        self.assertEqual(chk["verdict"], "PASS", chk)
        self.assertEqual({r["scenario"]: r["line_mib"] for r in chk["rows"]}, {"agents-2-small": -10, "v1-workload": 0.0})
        self.assertEqual(self.check("WS-13", base, base)["verdict"], "FAIL")  # no saving where it is designated
        # a designated scenario that did not run on both sides: not checkable, never passed
        only_v1 = {"v1-workload": base["v1-workload"]}
        self.assertEqual(self.check("WS-13", only_v1, only_v1)["verdict"], "NOT_CHECKABLE")
        # a positive line still bounds the non-designated scenarios as a ceiling
        grow = {"v1-workload": dict(self.view(80.0, 20.0)["v1-workload"], components_p50_mib={"go_daemon": 20.0, "mcp_access": 20.0,
                                                                                              "rust_index_service": 12 + tol["component_p50_mib"] + 1})}
        self.assertEqual(self.check("WS-14", grow, {"v1-workload": base["v1-workload"]})["verdict"], "FAIL")

    def test_process_check_prefers_footprint_when_both_runs_have_it(self):
        tol = LEDGER["tolerance"]["component_p50_mib"]
        base = {"s": {"gate_peak_mib": 80.0, "components_p50_mib": {"go_daemon": 18.0}, "components_footprint_p50_mib": {"go_daemon": 12.0}}}
        noisy_rss = {"s": {"gate_peak_mib": 80.0, "components_p50_mib": {"go_daemon": 18.0 + 3 + tol + 5},
                           "components_footprint_p50_mib": {"go_daemon": 12.0 + 3}}}
        chk = v2.ledger_check(LEDGER, "WS-01", noisy_rss, base)
        self.assertEqual(chk["verdict"], "PASS", chk)
        self.assertEqual(chk["rows"][0]["process"]["basis"], "footprint p50")
        grew = {"s": {"gate_peak_mib": 80.0, "components_p50_mib": {"go_daemon": 18.0},
                      "components_footprint_p50_mib": {"go_daemon": 12.0 + 3 + tol + 0.5}}}
        self.assertEqual(v2.ledger_check(LEDGER, "WS-01", grew, base)["verdict"], "FAIL")

    def test_ledger_view_skips_invalid_runs(self):
        rep = {"scenarios": {
            "a": {"status": "ran", "gate": {"valid": True, "peak_mib": 50.0}, "sampler": {"components": {"go_daemon": {"p50_mib": 20.0, "peak_mib": 30.0}},
                                                                                     "tree_all_peak_mib": 55.0, "externals": {"lsp_server": {"peak_mib": 5.0}}}},
            "b": {"status": "ran", "gate": {"valid": False, "peak_mib": 10.0}, "sampler": {"components": {}}},
            "c": {"status": "skipped"}}}
        # "a" has no ps-RSS block: a report from before G5.10, whose gate peak was ps-RSS (tree_peak_key falls back to it)
        self.assertEqual(v2.ledger_view(rep), {"a": {"valid_runs": 1, "gate_peak_mib": 50.0, "gate_peak_max_mib": 50.0,
                                                     "rss_peak_mib": None, "rss_peak_max_mib": None,
                                                     "tree_all_peak_mib": 55.0, "tree_all_peak_max_mib": 55.0,
                                                     "components_p50_mib": {"go_daemon": 20.0},
                                                     "components_footprint_p50_mib": {"go_daemon": None},
                                                     "components_peak_mib": {"go_daemon": 30.0},
                                                     "externals_peak_mib": {"lsp_server": 5.0}}})

    def test_ledger_diff_flags_every_governance_change(self):
        head = copy.deepcopy(LEDGER)
        self.assertEqual(v2.ledger_diff(LEDGER, head), [])
        head["workstreams"]["WS-13"]["title"] = "prose only"
        head["tolerance"]["basis"] = "prose only"
        self.assertEqual(v2.ledger_diff(LEDGER, head), [])
        head["workstreams"]["WS-14"]["line_mib"] = 20
        head["tolerance"]["component_p50_mib"] = 6.0
        head["workstreams"]["WS-99"] = {"line_mib": 1, "process": None}
        paths = [d["path"] for d in v2.ledger_diff(LEDGER, head)]
        self.assertEqual(paths, ["tolerance.component_p50_mib", "workstreams.WS-14.line_mib", "workstreams.WS-99"])
        with tempfile.TemporaryDirectory() as d:
            a, b = os.path.join(d, "base.json"), os.path.join(d, "head.json")
            for path, obj in ((a, LEDGER), (b, head)):
                with open(path, "w") as f:
                    json.dump(obj, f)
            with unittest.mock.patch("sys.stdout"):
                self.assertEqual(v2.main(["ledger", "--ledger", b, "--diff", a]), 1)
                self.assertEqual(v2.main(["ledger", "--ledger", a, "--diff", a]), 0)

    def test_workstream_from_branch_and_ci_plan(self):
        cases = {"parity/ws-10": "WS-10", "ws13-http": "WS-13", "parity/WS-19a": "WS-19", "feature/news2024": None,
                 "fix/draws-12": None, "ws-100": None, "main": None, "parity/w0-kernel": None}
        for ref, want in cases.items():
            self.assertEqual(v2.workstream_from_branch(ref), want, ref)
        ci = [n for n, sc in v2.SCENARIOS.items() if "ci" in sc["suites"]]
        self.assertEqual(ci, ["v1-workload", "agents-2-relay"])
        self.assertEqual(v2.ci_plan(LEDGER, FIXTURES, "fix/draws-12"), {"workstream": "unlisted", "scenarios": ci, "fixtures": False})
        self.assertEqual(v2.ci_plan(LEDGER, FIXTURES, "parity/ws-13"),
                         {"workstream": "WS-13", "scenarios": ci + ["agents-2-small"], "fixtures": False})
        self.assertEqual(v2.ci_plan(LEDGER, FIXTURES, "parity/ws-14"), {"workstream": "WS-14", "scenarios": ci + ["agents-2"], "fixtures": True})


def gate_run(peak, verdict=None, daemon=20.0, fp=None, rss=None):
    """One scenario run: the verdict follows the gate peak unless given (INVALID). rss is the
    summed ps-RSS peak reported beside the gate; without it the run reads like one from
    before G5.10, whose gate peak was ps-RSS."""
    verdict = verdict or ("PASS" if peak * 2**20 <= v2.GATE_BYTES else "FAIL")
    reasons = ["a mandatory workload check failed"] if verdict == "INVALID" else []
    comps = {"go_daemon": {"p50_mib": daemon, "peak_mib": daemon + 5, "footprint_p50_mib": fp}}
    sampler = {"components": comps, "tree_all_peak_mib": peak if rss is None else rss}
    if rss is not None:
        sampler["rss"] = {"peak_mib": rss}
    return {"status": "ran", "gate": {"peak_mib": peak, "peak_bytes": int(peak * 2**20), "verdict": verdict,
                                      "valid": verdict != "INVALID", "passed": verdict == "PASS", "invalid_reasons": reasons},
            "sampler": sampler}


def gate_report(**scenarios):
    """A report whose scenarios are folded from repeat peaks (a number) or given runs;
    None marks a scenario skipped for an absent feature."""
    out = {}
    for name, runs in scenarios.items():
        name = name.replace("_", "-")
        if runs is None:
            out[name] = {"status": "skipped", "reason": "feature absent at this HEAD"}
        else:
            out[name] = v2.median_report([r if isinstance(r, dict) else gate_run(r) for r in runs])
    rep = {"scenarios": out, "parity_claim": {"established": False, "missing": []}}
    rep["verdict"] = v2.overall_verdict(rep)
    return rep


class PullRequestBlocking(unittest.TestCase):
    """Which verdicts block a pull request (review round 2: a designated parity-scale
    scenario must not block on an overrun its base already had)."""

    def blocks(self, ws, head, base):
        gb = v2.gate_blocking(LEDGER, ws, head, base)
        return gb["blocking"], {r["scenario"]: r["blocking"] for r in gb["rows"]}

    def test_designated_parity_scenario_blocks_only_on_a_regression(self):
        v1_ok = [74.0, 75.0, 76.0]
        # WS-14's agents-2 is over the gate at the base already: reported, not blocking
        head = gate_report(v1_workload=v1_ok, agents_2=[97.0, 80.0, 88.0])
        base = gate_report(v1_workload=v1_ok, agents_2=[96.0, 97.0, 90.0])
        self.assertEqual(head["verdict"], "FAIL")
        self.assertEqual(self.blocks("WS-14", head, base), (False, {"v1-workload": False, "agents-2": False}))
        head["gate_blocking"] = v2.gate_blocking(LEDGER, "WS-14", head, base)
        self.assertEqual(v2.exit_code(head), 0)
        # the base was within the gate (median) and the head's median is over it: the pull request did it
        base_ok = gate_report(v1_workload=v1_ok, agents_2=[80.0, 82.0, 85.0])
        self.assertEqual(self.blocks("WS-14", gate_report(v1_workload=v1_ok, agents_2=[97.0, 98.0, 80.0]), base_ok),
                         (True, {"v1-workload": False, "agents-2": True}))
        # one noisy head repeat over the gate: the scenario's verdict is FAIL, the median is not over
        noisy = gate_report(v1_workload=v1_ok, agents_2=[80.0, 82.0, 97.0])
        self.assertEqual(noisy["scenarios"]["agents-2"]["gate"]["verdict"], "FAIL")
        self.assertEqual(self.blocks("WS-14", noisy, base_ok)[0], False)
        # the base measured it and the head has no valid run: blocks
        broken = gate_report(v1_workload=v1_ok, agents_2=[gate_run(80.0, "INVALID")] * 3)
        self.assertEqual(self.blocks("WS-14", broken, base_ok), (True, {"v1-workload": False, "agents-2": True}))
        # the same rule for any workstream that designates a parity-scale scenario
        for ws in ("WS-15", "WS-17", "WS-18", "WS-35", "WS-36", "WS-37", "WS-38", "WS-52", "WS-59", "WS-61"):
            self.assertFalse(self.blocks(ws, head, base)[0], ws)

    def test_ci_suite_scenarios_and_opted_in_workstreams_block_on_the_verdict(self):
        base = gate_report(v1_workload=[96.0, 97.0, 98.0], agents_2_small=[96.0, 97.0, 98.0])
        head = gate_report(v1_workload=[70.0, 71.0, 97.0], agents_2_small=[96.0, 97.0, 98.0])
        # a CI-suite scenario blocks on any bad repeat, whatever the base showed
        self.assertEqual(self.blocks("unlisted", head, base), (True, {"v1-workload": True, "agents-2-small": False}))
        # WS-13's acceptance is the gate on agents-2-small (gate_blocking): an old overrun blocks it
        ok_v1 = gate_report(v1_workload=[70.0, 71.0, 72.0], agents_2_small=[96.0, 97.0, 98.0])
        self.assertEqual(self.blocks("WS-13", ok_v1, base), (True, {"v1-workload": False, "agents-2-small": True}))
        self.assertEqual(self.blocks("unlisted", ok_v1, base)[0], False)
        for ws in ("WS-30", "WS-55"):
            self.assertTrue(LEDGER["workstreams"][ws]["gate_blocking"], ws)
        self.assertEqual(self.blocks("WS-13", gate_report(v1_workload=[70.0], agents_2_small=[60.0, 61.0, 62.0]), base)[0], False)
        # an invalid CI-suite run blocks; a CI-suite scenario skipped for an absent feature on both sides does not
        inv = gate_report(v1_workload=[gate_run(70.0, "INVALID"), 71.0, 72.0], agents_2_relay=None)
        base_skip = gate_report(v1_workload=[70.0, 71.0, 72.0], agents_2_relay=None)
        self.assertEqual(self.blocks("unlisted", inv, base_skip), (True, {"v1-workload": True, "agents-2-relay": False}))
        # nothing ran: blocking
        self.assertEqual(v2.gate_blocking(LEDGER, "unlisted", gate_report(agents_2_relay=None), base)["blocking"], True)

    def test_a_regression_must_be_beyond_noise(self):
        # review round 3: identical code (single-run agents-2 peaks 79.4-97.0 MiB on a loaded M1) must not block
        # WS-14's pull request because the head's median of three drew high and the base's drew low
        v1_ok = [74.0, 75.0, 76.0]
        base = gate_report(v1_workload=v1_ok, agents_2=[80.0, 88.0, 90.0])
        head = gate_report(v1_workload=v1_ok, agents_2=[79.0, 96.0, 97.0])
        gb = v2.gate_blocking(LEDGER, "WS-14", head, base)
        row = {r["scenario"]: r for r in gb["rows"]}["agents-2"]
        self.assertEqual((gb["blocking"], row["rule"], row["head_median_mib"], row["base_median_mib"]), (False, "regression", 96.0, 88.0))
        self.assertIn("within the 10.0 MiB noise allowance", row["why"])
        # Linux, one revision measured as base and head by the CI commands: the medians of three flipped between
        # the two clusters of the bimodal peak (80.2 against 97.1) while the maxes moved 2.2 MiB
        linux = v2.gate_blocking(LEDGER, "WS-14", gate_report(v1_workload=v1_ok, agents_2=[96.4, 97.1, 97.1]),
                                 gate_report(v1_workload=v1_ok, agents_2=[79.6, 94.9, 80.2]))
        self.assertEqual(linux["blocking"], False, linux["rows"])
        # both the median and the max rose beyond the allowance and the head is over the gate: the pull request did it
        self.assertEqual(self.blocks("WS-14", gate_report(v1_workload=v1_ok, agents_2=[101.0, 102.0, 90.0]), base)[0], True)
        self.assertEqual(self.blocks("WS-14", gate_report(v1_workload=v1_ok, agents_2=[99.0, 100.0, 90.0]), base)[0], False)
        # every combination of three repeats drawn from the recorded darwin peaks: 140 of 729 blocked under the
        # medians-only rule, 49 with a median margin, 7 now (a base of three low runs against a high head)
        import itertools
        peaks = (79.4, 87.2, 97.0)
        blocked = 0
        for h in itertools.product(peaks, repeat=3):
            for b in itertools.product(peaks, repeat=3):
                blocked += v2.gate_blocking(LEDGER, "WS-14", gate_report(agents_2=list(h)), gate_report(agents_2=list(b)))["blocking"]
        self.assertEqual(blocked, 7)

    def test_tree_delta_needs_the_median_and_the_max(self):
        # Linux v1-workload, one revision: medians 69.1 and 81.0 MiB (clusters flipped), maxes 75.9 and 81.6
        base = v2.ledger_view(gate_report(v1_workload=[68.7, 69.1, 75.9]))
        head = v2.ledger_view(gate_report(v1_workload=[81.6, 76.0, 81.0]))
        chk = v2.ledger_check(LEDGER, "WS-10", head, base)
        tree = chk["rows"][0]["tree"]
        self.assertEqual((tree["median_delta_mib"], tree["max_delta_mib"], tree["delta_mib"]), (11.9, 5.7, 5.7))
        self.assertNotEqual(chk["verdict"], "FAIL", chk["note"])
        # a shift of the whole distribution fails
        grown = v2.ledger_view(gate_report(v1_workload=[80.0, 80.5, 87.0]))
        self.assertEqual(v2.ledger_check(LEDGER, "WS-10", grown, base)["verdict"], "FAIL")

    def test_the_tree_check_stays_on_rss_and_the_gate_rule_moves_to_pss(self):
        # G5.10 moved the 100,000,000-byte line to PSS. The tree check compares a delta with lines and a tolerance
        # set on ps-RSS, not with that line, so it keeps comparing summed ps-RSS peaks
        base = gate_report(v1_workload=[gate_run(70.0, rss=90.0), gate_run(71.0, rss=91.0), gate_run(72.0, rss=92.0)])
        head = gate_report(v1_workload=[gate_run(70.0, rss=105.0), gate_run(71.0, rss=106.0), gate_run(72.0, rss=107.0)])
        hv, bv = v2.ledger_view(head), v2.ledger_view(base)
        self.assertEqual((hv["v1-workload"]["gate_peak_mib"], hv["v1-workload"]["rss_peak_mib"]), (71.0, 106.0))
        chk = v2.ledger_check(LEDGER, "WS-10", hv, bv)
        tree = chk["rows"][0]["tree"]
        self.assertEqual((tree["peak"], tree["delta_mib"], chk["verdict"]), ("rss_peak_mib", 15.0, "FAIL"))
        row = v2.gate_blocking(LEDGER, "WS-10", head, base)["rows"][0]
        self.assertEqual((row["head_median_mib"], row["base_median_mib"], row["blocking"]), (71.0, 71.0, False))

    def test_a_scenario_the_base_could_not_run_is_judged_by_the_head(self):
        # WS-15 designating watcher-on, which its base cannot run (feature absent): the head's own verdict decides
        led = copy.deepcopy(LEDGER)
        led["workstreams"]["WS-15"]["scenarios"] = ["watcher-on"]
        base = gate_report(v1_workload=[74.0, 75.0, 76.0], watcher_on=None)
        gb = v2.gate_blocking(led, "WS-15", gate_report(v1_workload=[74.0, 75.0, 76.0], watcher_on=[120.0, 121.0, 122.0]), base)
        row = {r["scenario"]: r for r in gb["rows"]}["watcher-on"]
        self.assertEqual((gb["blocking"], row["rule"], row["blocking"]), (True, "new", True))
        self.assertEqual(v2.gate_blocking(led, "WS-15", gate_report(v1_workload=[74.0], watcher_on=[80.0, 81.0, 82.0]), base)["blocking"], False)
        self.assertEqual(v2.gate_blocking(led, "WS-15", gate_report(v1_workload=[74.0], watcher_on=[80.0, 81.0, 97.0]), base)["blocking"], True)
        # a scenario missing from the base report is judged the same way
        self.assertEqual(v2.gate_blocking(led, "WS-15", gate_report(v1_workload=[74.0], watcher_on=[120.0, 121.0, 122.0]),
                                          gate_report(v1_workload=[74.0]))["blocking"], True)
        # the ledger check cannot measure the line there (NOT_CHECKABLE): the gate verdict is what blocks
        chk = v2.ledger_check(led, "WS-15", v2.ledger_view(gate_report(v1_workload=[74.0], watcher_on=[120.0, 121.0, 122.0])),
                              v2.ledger_view(base), {"v1-workload": "valid", "watcher-on": "valid"},
                              {"v1-workload": "valid", "watcher-on": "skipped"})
        self.assertEqual(chk["verdict"], "NOT_CHECKABLE")

    def test_a_minority_of_valid_repeats_is_no_measurement(self):
        inv = gate_run(80.0, "INVALID")
        base = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[80.0, 81.0, 82.0])
        head = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[inv, inv, 80.0])
        self.assertEqual(v2.scenario_status(head)["agents-2"], "invalid")
        self.assertNotIn("agents-2", v2.ledger_view(head))
        gb = v2.gate_blocking(LEDGER, "WS-14", head, base)
        self.assertEqual((gb["blocking"], {r["scenario"]: r["why"] for r in gb["rows"]}["agents-2"]),
                         (True, "the head has no measurement (1 of 3 repeats valid)"))
        chk = v2.ledger_check(LEDGER, "WS-14", v2.ledger_view(head), v2.ledger_view(base), v2.scenario_status(head), v2.scenario_status(base))
        self.assertEqual(chk["verdict"], "FAIL")
        # two valid repeats of three are a measurement: the median of those two
        two = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[inv, 80.0, 84.0])
        self.assertEqual((v2.scenario_status(two)["agents-2"], v2.ledger_view(two)["agents-2"]["gate_peak_mib"]), ("valid", 82.0))
        # a base without a measurement blocks the regression rule too: re-run
        gb = v2.gate_blocking(LEDGER, "WS-14", base, head)
        self.assertIn("re-run", {r["scenario"]: r["why"] for r in gb["rows"]}["agents-2"])
        self.assertTrue(gb["blocking"])

    def test_a_measurement_the_head_dropped_blocks(self):
        # after WS-13, a pull request that breaks the http_mcp probe skips agents-2-relay, the only CI measurement
        # of the HTTP transport: blocking, although agents-2-relay has no ledger line of its own
        base = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2_relay=[60.0, 61.0, 62.0])
        head = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2_relay=None)
        gb = v2.gate_blocking(LEDGER, "unlisted", head, base)
        row = {r["scenario"]: r for r in gb["rows"]}["agents-2-relay"]
        self.assertEqual((gb["blocking"], row["rule"], row["blocking"]), (True, "coverage", True))
        self.assertIn("removed this measurement", row["why"])
        # the same for a designated scenario, where the ledger check also fails it
        led_base = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[80.0, 81.0, 82.0])
        self.assertTrue(v2.gate_blocking(LEDGER, "WS-14", gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=None), led_base)["blocking"])

    def test_exit_code(self):
        rep = gate_report(v1_workload=[70.0, 71.0, 72.0], agents_2=[97.0, 98.0, 99.0])
        self.assertEqual(v2.exit_code(rep), 1)  # no workstream: every scenario that ran must pass (push, weekly suite)
        rep["gate_blocking"] = {"blocking": False, "rows": []}
        self.assertEqual(v2.exit_code(rep), 0)
        rep["ledger_check"] = {"blocking": True}
        self.assertEqual(v2.exit_code(rep), 1)
        rep["ledger_check"] = {"blocking": False}
        self.assertEqual(v2.exit_code(rep, require_parity_claim=True), 1)

    def view(self, sc, peak, fp):
        return {sc: {"gate_peak_mib": peak, "tree_all_peak_mib": peak, "components_p50_mib": {c: v + 5 for c, v in fp.items()},
                     "components_footprint_p50_mib": fp, "externals_peak_mib": {}}}

    def design(self, chk, proc):
        return {d["process"]: d for d in chk["rows"][0]["design"]}[proc]

    def test_design_check_is_base_aware_outside_the_ci_suite(self):
        # agents-2 (WS-14's scenario): the daemon is over its line at the base already
        base = self.view("agents-2", 90.0, {"go_daemon": 33.0, "mcp_access": 20.0})
        head = self.view("agents-2", 90.5, {"go_daemon": 33.5, "mcp_access": 20.0})
        chk = v2.ledger_check(LEDGER, "WS-14", head, base)
        self.assertNotEqual(chk["verdict"], "FAIL", chk["note"])
        d = self.design(chk, "go_daemon")
        self.assertEqual((d["rule"], d["over"], d["base_over"], d["ok"]), ("base-aware", True, True, True))
        # the pull request that takes it across the line fails, even inside the delta tolerance
        crossed = v2.ledger_check(LEDGER, "WS-14", self.view("agents-2", 90.0, {"go_daemon": 31.0, "mcp_access": 20.0}),
                                  self.view("agents-2", 90.0, {"go_daemon": 28.5, "mcp_access": 20.0}))
        self.assertEqual(crossed["verdict"], "FAIL")
        self.assertIn("crossed its design line", crossed["note"])
        # on a CI-suite scenario the design line is absolute
        v1 = v2.ledger_check(LEDGER, "WS-03", self.view("v1-workload", 80.0, {"go_daemon": 31.0, "mcp_access": 20.0}),
                             self.view("v1-workload", 80.0, {"go_daemon": 31.0, "mcp_access": 20.0}))
        self.assertEqual((v1["verdict"], self.design(v1, "go_daemon")["rule"]), ("FAIL", "absolute"))

    def test_grandfathered_processes_are_bounded_cumulatively(self):
        # WS-16 (line 0 on rust_core_per_call) adds 2.9 MiB per pull request: each is below resolution,
        # and the cumulative bound (reference 6.2 + merged lines + tolerance 3) stops the second one
        cur, verdicts = 6.2, []
        for _ in range(3):
            base = self.view("v1-workload", 80.0, {"go_daemon": 12.0, "mcp_access": 20.0, "rust_core_per_call": cur})
            cur = round(cur + 2.9, 1)
            head = self.view("v1-workload", 80.0, {"go_daemon": 12.0, "mcp_access": 20.0, "rust_core_per_call": cur})
            verdicts.append(v2.ledger_check(LEDGER, "WS-16", head, base)["verdict"])
        self.assertEqual(verdicts[:2], ["BELOW_RESOLUTION", "FAIL"])
        chk = v2.ledger_check(LEDGER, "WS-16", self.view("v1-workload", 80.0, {"rust_core_per_call": 12.0}),
                              self.view("v1-workload", 80.0, {"rust_core_per_call": 9.1}))
        d = self.design(chk, "rust_core_per_call")
        self.assertEqual((d["rule"], d["allowed_mib"], d["ok"]), ("cumulative", 9.2, False))
        # a merged workstream's line on that process moves the bound; the checked workstream's own line counts once
        led = copy.deepcopy(LEDGER)
        led["workstreams"]["WS-60"]["line_mib"] = 4
        led["workstreams"]["WS-16"]["line_mib"] = 1
        led["reference_measurement"]["merged_since"] = ["WS-60", "WS-16"]
        d = self.design(v2.ledger_check(led, "WS-16", self.view("v1-workload", 80.0, {"rust_core_per_call": 12.0}),
                                        self.view("v1-workload", 80.0, {"rust_core_per_call": 9.1})), "rust_core_per_call")
        self.assertEqual((d["allowed_mib"], d["merged_since"], d["ok"]), (14.2, ["WS-60"], True))
        # a base already past the bound (a reference from another runner): reported, not blocking
        far = v2.ledger_check(LEDGER, "WS-16", self.view("v1-workload", 80.0, {"rust_core_per_call": 15.5}),
                              self.view("v1-workload", 80.0, {"rust_core_per_call": 15.0}))
        d = self.design(far, "rust_core_per_call")
        self.assertEqual((d["over"], d["base_over"], d["ok"]), (True, True, True))
        # off the reference scenario a grandfathered process is held to its design line, base-aware
        relay = v2.ledger_check(LEDGER, "WS-13", self.view("agents-2-relay", 60.0, {"mcp_access": 5.5}),
                                self.view("agents-2-relay", 60.0, {"mcp_access": 2.0}))
        self.assertEqual((self.design(relay, "mcp_access")["rule"], self.design(relay, "mcp_access")["ok"]), ("base-aware", False))

    def test_merged_workstreams_are_derived_from_merge_commits(self):
        with tempfile.TemporaryDirectory() as repo:
            def commit(msg, *extra):
                git(["commit", "-q", "--allow-empty", "-m", msg, *extra], repo)
                return git(["rev-parse", "HEAD"], repo)

            git(["init", "-q"], repo)
            since = commit("reference measured here")
            for subject in ("merge: parity/ws-08 into feat/parity-v2", "Merge pull request #12 from owner/parity/ws-60",
                            "merge: parity/w0-drift into feat/parity-v2", "Merge branch 'parity/ws-08'"):
                side = git(["commit-tree", "-p", "HEAD", "-m", "side", git(["rev-parse", "HEAD^{tree}"], repo)], repo)
                git(["merge", "-q", "--no-ff", "-m", subject, side], repo)
            commit("feat: squash-merged WS-16 work (#13)")
            head = git(["rev-parse", "HEAD"], repo)
            self.assertEqual(v2.merged_workstreams(repo, since, head), ["WS-08", "WS-60"])
            self.assertIsNone(v2.merged_workstreams(repo, "0" * 40, head))
            led = copy.deepcopy(LEDGER)
            led["workstreams"]["WS-60"]["line_mib"] = 4
            led["reference_measurement"].update(base_commit=since, merged_since=["WS-16"])
            m = v2.merged_since(led, head, repo)
            self.assertEqual((m["workstreams"], m["derived"], m["note"]), (["WS-16", "WS-08", "WS-60"], ["WS-08", "WS-60"], None))
            self.assertEqual(v2.merged_since(led, None, repo)["workstreams"], ["WS-16"])
            md = v2.render_markdown({"generated_at": "t", "verdict": "PASS", "provenance": {}, "unmeasured": [], "scenarios": {},
                                     "parity_claim": {"established": False, "missing": []},
                                     "ledger_check": {"workstream": "WS-16", "rows": [], "merged_since": m}})
            self.assertIn(f"since the reference measurement: WS-16, WS-08, WS-60 (merge commits in {since}..{head}, "
                          "plus declared WS-16).", md)
        # the derived WS-60 line on rust_core_per_call moves the cumulative bound: 6.2 + 4 + 3
        chk = v2.ledger_check(led, "WS-16", self.view("v1-workload", 80.0, {"rust_core_per_call": 12.0}),
                              self.view("v1-workload", 80.0, {"rust_core_per_call": 9.1}), merged=m["workstreams"])
        d = self.design(chk, "rust_core_per_call")
        self.assertEqual((d["allowed_mib"], d["merged_since"], d["ok"]), (13.2, ["WS-60"], True))

    def test_an_unmeasured_designated_scenario_fails_closed(self):
        v1v = self.view("v1-workload", 80.0, {"go_daemon": 12.0})
        a2 = dict(v1v, **self.view("agents-2", 85.0, {"go_daemon": 20.0}))
        valid, base_bad = {"v1-workload": "valid", "agents-2": "valid"}, {"v1-workload": "valid", "agents-2": "invalid"}
        chk = v2.ledger_check(LEDGER, "WS-14", a2, v1v, valid, base_bad)
        self.assertEqual(chk["verdict"], "FAIL")
        self.assertIn("the base has no measurement", chk["note"])
        self.assertEqual(v2.ledger_check(LEDGER, "WS-14", v1v, a2, base_bad, valid)["verdict"], "FAIL")
        both_bad = v2.ledger_check(LEDGER, "WS-14", v1v, v1v, base_bad, base_bad)
        self.assertEqual(both_bad["verdict"], "FAIL")
        self.assertIn("neither side", both_bad["note"])
        skipped_head = {"v1-workload": "valid", "agents-2": "skipped"}
        self.assertEqual(v2.ledger_check(LEDGER, "WS-14", v1v, a2, skipped_head, valid)["verdict"], "FAIL")
        # not run at all, or not runnable at the base: nothing to compare, not blocking
        only_v1 = {"v1-workload": "valid"}
        self.assertEqual(v2.ledger_check(LEDGER, "WS-14", v1v, v1v, only_v1, only_v1)["verdict"], "NOT_CHECKABLE")
        self.assertEqual(v2.ledger_check(LEDGER, "WS-14", a2, v1v, valid, skipped_head)["verdict"], "NOT_CHECKABLE")
        # the statuses come from the reports: `rss_v2.sh ledger` fails on a base whose agents-2 had no valid repeat
        head = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[80.0, 81.0, 82.0])
        base = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[gate_run(80.0, "INVALID")] * 3)
        self.assertEqual(v2.scenario_status(base), {"v1-workload": "valid", "agents-2": "invalid"})
        with tempfile.TemporaryDirectory() as d:
            h, b = os.path.join(d, "head.json"), os.path.join(d, "base.json")
            for path, obj in ((h, head), (b, base)):
                with open(path, "w") as f:
                    json.dump(obj, f)
            with unittest.mock.patch("sys.stdout"):
                self.assertEqual(v2.main(["ledger", "--workstream", "WS-14", "--head", h, "--baseline", b]), 1)
                self.assertEqual(v2.main(["ledger", "--workstream", "WS-14", "--head", h, "--baseline", h]), 0)

    def test_render_shows_what_blocks_and_reads_older_reports(self):
        head = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[97.0, 98.0, 99.0])
        base = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[96.0, 97.0, 98.0])
        head.update(generated_at="t", provenance={}, unmeasured=[], gate_blocking=v2.gate_blocking(LEDGER, "WS-14", head, base))
        for r in head["scenarios"].values():
            r.pop("sampler")  # synthetic runs carry no sample series to render
        md = v2.render_markdown(head)
        self.assertIn("Workstream WS-14: **not blocking**", md)
        self.assertIn("| agents-2 | FAIL | FAIL | regression | 98.0 | 97.0 | no | the base median 97.0 MiB was already over the gate |", md)
        # a report written before reconciliation status, the per-process record and the design rules
        old = {"generated_at": "t", "verdict": "PASS", "provenance": {}, "unmeasured": [], "scenarios": {},
               "parity_claim": {"established": False, "missing": []},
               "ledger_reconcile": {"design_steady_mib": 64, "design_peak_mib_7_2_method": 94, "design_peak_mib_with_query_overlap": 112,
                                    "gate_mib": 95.4, "per_process": [{"process": "go_daemon", "design_steady_mib": 27, "design_peak_mib": 33,
                                                                       "workstream_lines_mib": 27.7, "reference_p50_mib": 18.8,
                                                                       "projected_steady_mib": 46.5, "over_design_steady": True}]},
               "ledger_check": {"workstream": "WS-00", "line_mib": 0, "process": "go_daemon", "passed": False, "note": None,
                                "rows": [{"scenario": "v1-workload", "line_mib": 0, "tree_peak_delta_mib": 6.1, "tree_allowed_mib": 10.0,
                                          "process": "go_daemon", "process_p50_delta_mib": 7.9, "process_allowed_mib": 2.0, "ok": False}]}}
        md = v2.render_markdown(old)
        for needle in ("Reconciliation (open)", "| go_daemon | 27 | 33 | 27.7 | 18.8 | 46.5 | – |", "**FAIL**",
                       "| v1-workload | 0 | 6.1 (10.0) | – | – | 7.9 (2.0) | none | none |",
                       "(gate: ps-RSS of the xMustard-owned tree <= 95.4 MiB, 100,000,000 bytes)"):  # no gate_metric: ps-RSS
            self.assertIn(needle, md)


def git(args, cwd):
    return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t.invalid", "-c", "init.defaultBranch=main", *args],
                          cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


class FixturePins(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="xm-fx-test-")
        self.up = os.path.join(self.tmp, "upstream")
        os.makedirs(os.path.join(self.up, "src"))
        os.makedirs(os.path.join(self.up, "enterprise"))
        with open(os.path.join(self.up, "src", "a.ts"), "wb") as f:
            f.write(b"export function a() { return 1; }\r\n")  # a CRLF blob must stay byte-exact
        with open(os.path.join(self.up, "enterprise", "secret.py"), "w") as f:
            f.write("x = 1\n")
        os.symlink("src/a.ts", os.path.join(self.up, "link.ts"))
        git(["init", "-q"], self.up)
        git(["add", "-A"], self.up)
        git(["commit", "-qm", "c1"], self.up)
        with open(os.path.join(self.up, ".gitattributes"), "w") as f:  # added later: the CRLF blob stays unnormalized
            f.write("* text=auto eol=lf\n")
        git(["add", ".gitattributes"], self.up)
        git(["commit", "-qm", "c2"], self.up)
        self.commit = git(["rev-parse", "HEAD"], self.up)
        self.tree = git(["rev-parse", "HEAD^{tree}"], self.up)
        self.cache = os.path.join(self.tmp, "cache")
        self.spec = {"fixtures": {"up": {"commit": self.commit, "tree": self.tree, "mirrors": [self.up], "exclude": ["enterprise/"],
                                         "workspace": {"tree": None, "files": None, "content_sha256": None},
                                         "probes": [{"search": "a", "explain": "src/a.ts", "impact": "a"}]}},
                     "composites": {"combo": {"members": ["up"], "workspace": {"tree": None, "files": None, "content_sha256": None}}}}

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def test_clone_verify_pin_and_detect_tampering(self):
        info = v2.ensure_workspace("up", self.spec, self.cache)
        got = info["verified"]
        self.assertEqual(got["files"], 3)  # a.ts, link.ts, .gitattributes; enterprise/ excluded
        self.assertFalse(os.path.exists(os.path.join(info["path"], "enterprise")))
        with open(os.path.join(info["path"], "src", "a.ts"), "rb") as f:
            self.assertTrue(f.read().endswith(b"\r\n"))  # no eol filter touched the bytes
        self.assertEqual(info["upstream"]["fetched_from"], self.up)
        pinned = copy.deepcopy(self.spec)
        pinned["fixtures"]["up"]["workspace"] = dict(got)
        again = v2.ensure_workspace("up", pinned, self.cache)
        self.assertEqual(again["verified"], got)
        # a tampered cached workspace is rebuilt from the pinned source, never trusted
        with open(os.path.join(again["path"], "src", "a.ts"), "a") as f:
            f.write("tampered\n")
        healed = v2.ensure_workspace("up", pinned, self.cache)
        self.assertEqual((healed["source"], healed["verified"]), ("built", got))
        # a scenario copy verifies against the same pins
        dest = v2.clone_workspace(healed["path"], os.path.join(self.tmp, "copy"))
        self.assertEqual(v2.verify_workspace(dest, got, "copy"), got)
        # wrong pins fail loudly
        bad = copy.deepcopy(pinned)
        bad["fixtures"]["up"]["workspace"]["content_sha256"] = "0" * 64
        with self.assertRaises(v2.FixtureError):
            v2.ensure_workspace("up", bad, os.path.join(self.tmp, "cache2"))
        wrong_tree = copy.deepcopy(self.spec)
        wrong_tree["fixtures"]["up"]["tree"] = "1" * 40
        with self.assertRaises(v2.FixtureError):
            v2.ensure_workspace("up", wrong_tree, os.path.join(self.tmp, "cache3"))
        missing = copy.deepcopy(self.spec)
        missing["fixtures"]["up"]["commit"] = "2" * 40
        with self.assertRaises(v2.FixtureError):
            v2.ensure_workspace("up", missing, os.path.join(self.tmp, "cache4"))
        no_probe = copy.deepcopy(self.spec)
        no_probe["fixtures"]["up"]["probes"][0]["explain"] = "src/missing.ts"
        with self.assertRaises(v2.FixtureError):
            v2.ensure_workspace("up", no_probe, os.path.join(self.tmp, "cache5"))

    def test_composite_is_deterministic_and_prefixed(self):
        a = v2.ensure_workspace("combo", self.spec, os.path.join(self.tmp, "c1"))
        b = v2.ensure_workspace("combo", self.spec, os.path.join(self.tmp, "c2"))
        self.assertEqual(a["verified"], b["verified"])
        self.assertTrue(os.path.isfile(os.path.join(a["path"], "up", "src", "a.ts")))
        self.assertTrue(os.path.islink(os.path.join(a["path"], "up", "link.ts")))

    def test_real_pins_are_complete_and_licensed(self):
        fx = FIXTURES["fixtures"]
        self.assertEqual(set(fx), {"cline", "pi-mono", "openhands"})
        self.assertNotIn("gitnexus", fx)
        for name, spec in fx.items():
            self.assertRegex(spec["commit"], r"^[0-9a-f]{40}$")
            self.assertRegex(spec["tree"], r"^[0-9a-f]{40}$")
            self.assertTrue(spec["license"].startswith(("Apache-2.0", "MIT")), name)
            self.assertRegex(spec["workspace"]["content_sha256"], r"^[0-9a-f]{64}$")
            self.assertTrue(spec["probes"])
            if not spec["exclude"]:
                self.assertEqual(spec["workspace"]["tree"], spec["tree"], name)
        self.assertEqual(fx["openhands"]["exclude"], ["enterprise/"])
        comp = FIXTURES["composites"]["parity-composite"]
        self.assertEqual(comp["workspace"]["files"], sum(fx[m]["workspace"]["files"] for m in comp["members"]))
        self.assertTrue(5000 <= comp["workspace"]["files"] <= 10000)

    def test_generated_fixture_matches_its_pins(self):
        # the CI agents scenarios' fixture: generated by the frozen v1 code, no network
        info = v2.ensure_workspace("v1-generated", FIXTURES, self.cache)
        spec = FIXTURES["generated"]["v1-generated"]
        self.assertEqual(info["verified"], spec["workspace"])
        self.assertEqual((info["generated_by"], info["verified"]["files"]), ("rss_bench.generate_repo", 501))
        self.assertEqual(v2.fixture_probes(FIXTURES, "v1-generated")[0]["explain"], "core/src/many.rs")
        self.assertFalse(os.path.exists(os.path.join(self.cache, "gen", "v1-generated")))  # the scratch source is removed
        self.assertEqual(v2.ensure_workspace("v1-generated", FIXTURES, self.cache)["source"], "cache")
        bad = copy.deepcopy(FIXTURES)
        bad["generated"]["v1-generated"]["generator"] = "somewhere.else"
        with self.assertRaises(v2.FixtureError):
            v2.ensure_workspace("v1-generated", bad, os.path.join(self.tmp, "gen-bad"))

    def test_the_demo_fixture_matches_its_pins(self):
        # the agent-loop scenario's fixture: copied from this checkout, so an unpinned edit to it fails here
        info = v2.ensure_workspace("demo-shop", FIXTURES, self.cache)
        self.assertEqual(info["verified"], FIXTURES["generated"]["demo-shop"]["workspace"])
        self.assertEqual(info["generated_by"], "checkout")
        self.assertTrue(os.path.isfile(os.path.join(info["path"], "shop", "pricing.py")))

    @unittest.skipUnless(os.environ.get("XMUSTARD_FIXTURE_TEST"), "clones the real pinned fixtures (set XMUSTARD_FIXTURE_TEST=1)")
    def test_real_fixtures_clone_and_verify(self):
        cache = os.environ.get("XMUSTARD_FIXTURE_CACHE") or os.path.join(self.tmp, "real")
        for name in ("cline", "pi-mono", "openhands", "parity-composite"):
            info = v2.ensure_workspace(name, FIXTURES, cache)
            spec = FIXTURES["fixtures"].get(name) or FIXTURES["composites"][name]
            self.assertEqual(info["verified"], spec["workspace"])


class RepoWiring(unittest.TestCase):
    def test_makefile_targets(self):
        with open(os.path.join(REPO, "Makefile")) as f:
            text = f.read()
        for target in ("bench-parity:", "bench-gate:", "bench-retrieval:", "bench-test:"):
            self.assertIn(target, text)
        self.assertIn("rss_v2.sh run --suite parity", text)

    def test_ci_workflow_runs_backend_checks_and_gates_on_prs(self):
        path = os.path.join(REPO, ".github", "workflows", "check.yml")
        with open(path) as f:
            text = f.read()
        try:
            import yaml
        except ImportError:
            yaml = None
        if yaml is not None:
            wf = yaml.safe_load(text)
            on = wf.get("on", wf.get(True))
            self.assertIn("pull_request", on)
            runs = "\n".join(s.get("run", "") for j in wf["jobs"].values() for s in j["steps"])
        else:
            self.assertIn("pull_request:", text)
            runs = text
        for needle in ("make check-backend", "retrieval-gate.sh", "rss_v2.sh run --suite ci", "make bench-test", "--workstream",
                       "rss_v2.sh ci-plan --branch", '--ledger "$LEDGER"', "--diff \"$BASE_LEDGER\"", "--repeat 3"):
            self.assertIn(needle, runs)
        self.assertIn("budget-ledger-change", text)
        with open(os.path.join(REPO, ".github", "CODEOWNERS")) as f:
            owned = [line.split()[0] for line in f if line.strip() and not line.startswith("#")]
        self.assertIn("/scripts/bench/", owned)  # the pull request runs its own copies of these
        self.assertIn("/.github/", owned)
        self.assertNotIn("grep -oiE 'ws-?[0-9]{2}'", text)  # the workstream comes from the anchored, tested parser


class AgentLoopScenario(unittest.TestCase):
    def test_every_scenario_kind_has_a_runner(self):
        self.assertEqual({sc["kind"] for sc in v2.SCENARIOS.values()}, set(v2.RUNNERS))

    def test_the_scenario_needs_a_revision_with_the_agent(self):
        sc = v2.SCENARIOS["agent-loop"]
        self.assertEqual(sc["requires"], ["agent_loop"])
        self.assertIn("agent_loop", v2.BINARY_FEATURES)
        self.assertNotIn("parity", sc["suites"])
        with tempfile.TemporaryDirectory() as d, unittest.mock.patch.object(v2, "run") as run:
            self.assertEqual(v2.build_agent_loop(d, d), (None, None))  # a base from before the agent: skipped
            run.assert_not_called()
            os.makedirs(os.path.join(d, "api-go", "cmd", "xmustard-agent"))
            run.side_effect = subprocess.CalledProcessError(1, "go")
            with self.assertRaises(subprocess.CalledProcessError):  # an agent that does not build is never a skip
                v2.build_agent_loop(d, d)

    def test_the_session_script_asks_for_every_tool_the_scenario_requires(self):
        script = v2.load_json(os.path.join(REPO, v2.demomod().SESSION_SCRIPT))
        asked = {e["tool_call"]["name"] for turns in script.values() for t in turns for e in t["events"] if "tool_call" in e}
        # the loop itself fetches ground and recall, on the first turn
        self.assertEqual(asked | {"ground", "recall"}, set(v2.SCENARIOS["agent-loop"]["tools"]))

    def test_a_run_that_did_not_complete_or_failed_a_check_is_invalid(self):
        sampler = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, FakeProbe(stats={100: {"footprint_bytes": MIB}}))
        sampler.ingest(1.0, "x", ps((100, 1, 2048, "xmustard-api")))
        for ok, completed, want in ((True, True, "PASS"), (False, True, "INVALID"), (True, False, "INVALID")):
            checks, result = v2.Checks("t"), {}
            with unittest.mock.patch("sys.stdout"):
                checks.check("xmustard-agent was attributed and sampled", ok)
            v2.judge_scenario(result, checks, sampler, completed)
            self.assertEqual(result["gate"]["verdict"], want)
        result = {}
        v2.judge_scenario(result, v2.Checks("t"), None, True)
        self.assertEqual(result["gate"]["verdict"], "INVALID")


class CoreWorker(unittest.TestCase):
    """--core-worker runs the API with the resident worker (the watcher lives there), and
    a workstream check never compares a worker run with a per-call one."""

    def test_the_worker_is_on_only_when_asked(self):
        self.assertEqual(v2.api_env({"core": "/bin/core"}), {"XMUSTARD_CORE_BIN": "/bin/core"})
        self.assertEqual(v2.api_env({"core": "/bin/core", "core_worker": True}),
                         {"XMUSTARD_CORE_BIN": "/bin/core", "XMUSTARD_CORE_WORKER": "1"})

    def test_a_baseline_measured_the_other_way_is_refused(self):
        d = tempfile.mkdtemp(prefix="xm-core-worker-")
        try:
            base = os.path.join(d, "base.json")
            with open(base, "w") as f:
                json.dump({"schema": 2, "core_worker": False, "scenarios": {}}, f)
            with self.assertRaises(SystemExit) as e:
                v2.main(["run", "--scenarios", "agents-2", "--core-worker", "--workstream", "WS-15",
                         "--baseline", base, "--out", d])
            self.assertIn("core_worker", str(e.exception))
        finally:
            shutil.rmtree(d, ignore_errors=True)


class BaselineMetric(unittest.TestCase):
    """Medians gated on two metrics differ by the metric, not by the workstream: a ps-RSS base
    against a PSS head reads as a 14-26 MiB saving on the recorded runs (G5.10)."""

    def write(self, d, name, obj):
        path = os.path.join(d, name)
        with open(path, "w") as f:
            json.dump(obj, f)
        return path

    def test_run_refuses_a_baseline_gated_on_another_metric(self):
        with tempfile.TemporaryDirectory() as d:
            # a report without gate_metric was written before G5.10: its gate was ps-RSS
            for base_report in ({"schema": 2, "core_worker": False, "scenarios": {}},
                                {"schema": 2, "core_worker": False, "gate_metric": "rss", "scenarios": {}}):
                base = self.write(d, "base.json", base_report)
                with unittest.mock.patch.object(v2, "default_probe", return_value=FakeProbe(gate_metric="pss")), \
                        unittest.mock.patch.object(v2, "build_binaries_from", side_effect=AssertionError("measured: not refused")):
                    with self.assertRaises(SystemExit) as e:
                        v2.main(["run", "--scenarios", "v1-workload", "--workstream", "WS-10", "--baseline", base, "--out", d])
                self.assertIn("gate_metric", str(e.exception))

    def test_ledger_refuses_reports_gated_on_two_metrics(self):
        head = gate_report(v1_workload=[74.0, 75.0, 76.0], agents_2=[80.0, 81.0, 82.0])
        with tempfile.TemporaryDirectory() as d:
            h = self.write(d, "head.json", dict(head, gate_metric="pss"))
            b = self.write(d, "base.json", head)
            with unittest.mock.patch("sys.stdout"):
                with self.assertRaises(SystemExit) as e:
                    v2.main(["ledger", "--workstream", "WS-14", "--head", h, "--baseline", b])
                self.assertIn("gate_metric", str(e.exception))
                self.assertEqual(v2.main(["ledger", "--workstream", "WS-14", "--head", h, "--baseline", h]), 0)


class Repeats(unittest.TestCase):
    def run_(self, peak, verdict="PASS", daemon=20.0):
        reasons = ["v2 disagrees with the frozen v1 sampler by 9 MiB"] if verdict == "INVALID" else []
        return {"status": "ran", "gate": {"peak_mib": peak, "peak_bytes": int(peak * 2**20), "verdict": verdict,
                                          "valid": verdict != "INVALID", "passed": verdict == "PASS", "invalid_reasons": reasons},
                "sampler": {"components": {"go_daemon": {"p50_mib": daemon, "peak_mib": daemon + 5}}, "tree_all_peak_mib": peak}}

    def test_median_run_is_kept_and_any_bad_repeat_fails(self):
        folded = v2.median_report([self.run_(70.0), self.run_(90.0), self.run_(80.0, daemon=21.0)])
        self.assertEqual(folded["gate"]["peak_mib"], 80.0)
        self.assertEqual(folded["repeats"]["gate_peak_mib"], [70.0, 80.0, 90.0])
        self.assertEqual([d["components_p50_mib"]["go_daemon"] for d in folded["repeats"]["detail"]], [20.0, 21.0, 20.0])
        self.assertEqual([d["kept"] for d in folded["repeats"]["detail"]], [False, True, False])
        bad = v2.median_report([self.run_(70.0), self.run_(71.0, "INVALID"), self.run_(72.0)])
        self.assertEqual((bad["gate"]["verdict"], bad["gate"]["valid"], bad["gate"]["passed"]), ("INVALID", False, False))

    def test_an_invalid_repeat_is_never_the_measurement(self):
        # the invalid run sorts to the middle: the kept run is the median of the valid ones
        base = v2.median_report([self.run_(70.0), self.run_(75.0, "INVALID"), self.run_(80.0)])
        self.assertEqual(base["gate"]["peak_mib"], 80.0)
        self.assertEqual((base["gate"]["verdict"], base["gate"]["valid"]), ("INVALID", False))
        self.assertEqual(base["repeats"]["valid_runs"], 2)
        view = v2.ledger_view({"scenarios": {"v1-workload": base}})
        self.assertEqual(view["v1-workload"]["gate_peak_mib"], 75.0)  # median of 70 and 80: the invalid 75 dropped out
        self.assertEqual(view["v1-workload"]["valid_runs"], 2)
        head = v2.ledger_view({"scenarios": {"v1-workload": v2.median_report([self.run_(74.0), self.run_(75.0), self.run_(76.0)])}})
        self.assertNotEqual(v2.ledger_check(LEDGER, "WS-01", head, view)["verdict"], "FAIL")
        # an invalid low run does not become the kept run either
        low = v2.median_report([self.run_(70.0, "INVALID"), self.run_(75.0), self.run_(80.0)])
        self.assertEqual((low["gate"]["peak_mib"], low["gate"]["verdict"], low["gate"]["valid"]), (80.0, "INVALID", False))
        # no valid run at all: kept for the record, and no ledger view
        none = v2.median_report([self.run_(70.0, "INVALID"), self.run_(75.0, "INVALID")])
        self.assertEqual(none["repeats"]["kept"], "median-peak run (no run was valid)")
        self.assertEqual(v2.ledger_view({"scenarios": {"x": none}}), {})

    def test_fail_outranks_invalid(self):
        folded = v2.median_report([self.run_(70.0, "INVALID"), self.run_(90.0), self.run_(97.0, "FAIL")])
        self.assertEqual((folded["gate"]["verdict"], folded["gate"]["valid"], folded["gate"]["passed"]), ("FAIL", True, False))
        self.assertIn("a repeat was FAIL", folded["gate"]["repeat_note"])


class Rendering(unittest.TestCase):
    def test_markdown_carries_the_verdict_and_external_lines(self):
        s = v2.SamplerV2(roots(shims=(), agent=None), REGISTRY, FakeProbe(stats={100: {"footprint_bytes": 2**20}}))
        s.ingest(1.0, "work", ps((100, 1, 20480, "xmustard-api"), (110, 100, 81920, "gopls")))
        srep = s.report()
        rep = {"generated_at": "t", "verdict": "PASS", "probe": "fake", "provenance": {"head": "abc", "env": {}}, "gate_metric": "pss",
               "parity_claim": {"established": False, "missing": ["watcher-on: skipped (feature absent)"]},
               "scenarios": {"agents-1": {"status": "ran", "about": "x", "gate": v2.evaluate_gate(srep, []), "sampler": srep,
                                          "transport": "stdio-shim"},
                             "watcher-on": {"status": "skipped", "reason": "feature absent at this HEAD: watcher"}},
               "ledger_reconcile": v2.ledger_reconcile(LEDGER), "unmeasured": v2.UNMEASURED}
        md = v2.render_markdown(rep)
        for needle in ("**Verdict: PASS**", "95.4 MiB", "not established", "watcher-on | skipped", "lsp_server: peak 80.0 MiB",
                       "| go_daemon |", "Reconciliation (open)", "governance_caches (feature) | 3 | 10.5 **over**",
                       # the report says which metric gated, and shows summed ps-RSS beside it
                       "(gate: PSS of the xMustard-owned tree <= 95.4 MiB, 100,000,000 bytes; summed ps-RSS is reported beside it)",
                       "| Gate peak (PSS) MiB (MB) | ps-RSS peak MiB |", "| agents-1 | PASS | 1.0 (1.0) | 20.0 |",
                       "Processes at the gate (PSS) peak"):
            self.assertIn(needle, md)
        view = {"agents-1": {"gate_peak_mib": 20.0, "tree_all_peak_mib": 100.0, "components_p50_mib": {"go_daemon": 30.0},
                             "components_footprint_p50_mib": {"go_daemon": 29.0}, "components_peak_mib": {"go_daemon": 40.0},
                             "externals_peak_mib": {}}}
        rep["design_comparison"] = v2.design_comparison(LEDGER, view)
        rep["ledger_check"] = v2.ledger_check(LEDGER, "WS-03", view, view)
        md = v2.render_markdown(rep)
        for needle in ("| agents-1 | go_daemon | 30.0 | 29.0 | 27.0 **over** | 40.0 | 33.0 **over** |",
                       "Workstream WS-03 (line 0.2 MiB on `go_daemon`): **BELOW_RESOLUTION**"):
            self.assertIn(needle, md)


class ToleranceBasisAndReconciliation(unittest.TestCase):
    """The regression rule's margin was calibrated on ps-RSS tree peaks; the gate median
    moved to PSS (G5.10). The delta is taken on the ps-RSS basis, and CI must not inherit
    or discard the base's own verdict."""

    def test_the_regression_delta_is_on_the_ps_rss_basis(self):
        # gate medians are PSS; the ps-RSS peaks show the growth. Gating on the PSS median
        # delta here would let +12 MiB of ps-RSS through as "within 10 MiB".
        base = gate_report(agents_2=[gate_run(80.0, rss=90.0)])
        head = gate_report(agents_2=[gate_run(97.0, rss=102.0)])  # PSS +17, ps-RSS +12
        gb = v2.gate_blocking(LEDGER, "WS-14", head, base)
        row = {r["scenario"]: r for r in gb["rows"]}["agents-2"]
        self.assertEqual((row["rule"], row["blocking"]), ("regression", True))
        self.assertIn("rss_peak_mib", row["why"])
        # a PSS median flip with the ps-RSS peaks flat is not a regression
        flip_base = gate_report(agents_2=[gate_run(80.0, rss=90.0)])
        flip_head = gate_report(agents_2=[gate_run(97.0, rss=91.0)])
        row = {r["scenario"]: r for r in v2.gate_blocking(LEDGER, "WS-14", flip_head, flip_base)["rows"]}["agents-2"]
        self.assertEqual((row["rule"], row["blocking"]), ("regression", False))

    def test_a_report_from_before_the_ps_rss_series_uses_the_gate_peak(self):
        # no sampler.rss on either side: the gate peak was ps-RSS before G5.10, so the
        # tree_peak_key falls back to it and the delta means the same thing
        base = gate_report(agents_2=[80.0])
        head = gate_report(agents_2=[97.0])
        row = {r["scenario"]: r for r in v2.gate_blocking(LEDGER, "WS-14", head, base)["rows"]}["agents-2"]
        self.assertIn("gate_peak_mib", row["why"])
        self.assertEqual(row["blocking"], True)

    def test_the_ledger_reconciliation_runs_in_the_bench_unit_job(self):
        # The reconciliation is the gate the ledger records (rss_v2.sh ledger exits nonzero
        # while a process is projected over its design line), and CI used to run it
        # nowhere. `make bench-reconcile` is the target; check.yml's bench-unit job runs
        # it on every pull request, allowed to fail while `reconciliation.status` is open,
        # so the number is reported rather than blocking the gate before the owner decides.
        with open(os.path.join(REPO, "Makefile")) as f:
            self.assertIn("scripts/bench/rss_v2.sh ledger", f.read())
        with open(os.path.join(REPO, ".github", "workflows", "check.yml")) as f:
            workflow = f.read()
        self.assertIn("make bench-reconcile", workflow)
        # Whether the step blocks (`continue-on-error`) and whether the ledger is over its
        # design lines today are deliberately not asserted: both change when the owner
        # records the reconciliation decision, and this test must not fail on that day.


@unittest.skipUnless(os.environ.get("XMUSTARD_BENCH_LIVE"), "live 3-minute run of the v1 workload (set XMUSTARD_BENCH_LIVE=1)")
class LiveV1Reproduction(unittest.TestCase):
    def test_v2_reproduces_v1_on_the_501_file_workload(self):
        out = tempfile.mkdtemp(prefix="xm-live-")
        try:
            code = v2.main(["run", "--scenarios", "v1-workload", "--out", out])
            rep = v2.load_json(os.path.join(out, "report.json"))
            r = rep["scenarios"]["v1-workload"]
            self.assertTrue(r["gate"]["valid"], r["gate"]["invalid_reasons"])
            self.assertTrue(r["v1_crosscheck"]["within_noise"], r["v1_crosscheck"])
            self.assertEqual(code, 0 if r["gate"]["passed"] else 1)
        finally:
            shutil.rmtree(out, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
