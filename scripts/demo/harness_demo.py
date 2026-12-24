"""The body of harness-demo.sh: run xmustard-agent on a planted bug and measure it.

Processes are attributed as the budget gate does it (scripts/bench/rss_bench_v2.py):
xmustard-api and xmustard-agent are owned roots, xmustard-core and git below them are
owned, and what the agent's bash tool runs (bash, python3) is external and reported on
its own line. The scripted model is a separate process outside the tree.
"""

import argparse
import collections
import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "e2e"))
sys.path.insert(0, os.path.join(HERE, "..", "bench"))
import rss_bench_v2 as bench  # noqa: E402
from harness import REPO_ROOT, Api, Checks, build_binaries, clean_env, finish_with, git_commit_all, mint_token, provenance, run  # noqa: E402

TASK = "find and fix the failing test"
TEST_CMD = [sys.executable, "-B", "-m", "unittest", "discover", "-s", "tests"]
INTERVAL_S = 0.05  # the gate samples every 100 ms; this run is only seconds long
AGENT_TIMEOUT_S = {"offline": 120, "endpoint": 1800}
SCRIPTS = ["scripts/demo/harness-demo.sh", "scripts/demo/harness_demo.py", "scripts/demo/offline-script.json"]
SESSION_PROMPTS = ["Where is the pricing rule for discounts?", "Fix the failing test.", "Summarise what changed."]
SESSION_SCRIPT = "scripts/demo/session-script.json"


class Sampler(threading.Thread):
    """Summed PSS of the owned tree, sampled until stop(). Roots may come and go."""

    def __init__(self):
        super().__init__(daemon=True)
        with open(bench.LEDGER_PATH) as f:
            self.registry = bench.RoleRegistry(json.load(f)["process_roles"])
        self.probe = bench.default_probe()
        self.measures_pss = self.probe.gate_metric == "pss"
        self.roots, self.phase = {}, "setup"
        self.done = threading.Event()
        self.samples = collections.Counter()  # per phase
        self.agent_samples = 0
        self.tree = {}  # phase -> peak of the sum
        self.peak = {"bytes": 0}
        self.process = {}  # component -> peak of one process
        self.hwm = {}  # component -> kernel high-water RSS of one process
        self.external = {}  # component -> peak RSS
        self.fallbacks, self.unreadable, self.errors = 0, 0, []
        self.argv = {}

    def argv1(self, pid):
        if pid not in self.argv:
            try:
                self.argv[pid] = self.probe.argv1(pid)
            except OSError:
                return None
        return self.argv[pid]

    def sample(self):
        ps = subprocess.run(bench.PS_CMD, capture_output=True, timeout=5)
        procs, children = bench.parse_ps(ps.stdout.decode(errors="replace"))
        phase = self.phase
        roots = [bench.Root(name, pid, name, "owned") for name, pid in list(self.roots.items()) if pid in procs]
        _, rows = bench.attribute(procs, children, roots, self.registry, self.argv1)
        total, parts = 0, collections.Counter()
        for pid, (component, klass, _) in rows.items():
            rss = procs[pid].rss_kib * 1024
            if klass != "owned":
                self.external[component] = max(self.external.get(component, 0), rss)
                continue
            try:
                st = self.probe.stats(pid)
            except (OSError, ValueError):
                st = None
            size = (st or {}).get("footprint_bytes")
            if size is None:  # as the gate: exited since ps, so its last RSS bounds its PSS from above
                size = rss
                self.fallbacks += 1
                if (st or {}).get("resident_bytes") is not None:
                    self.unreadable += 1
            if (st or {}).get("hwm_bytes"):
                self.hwm[component] = max(self.hwm.get(component, 0), st["hwm_bytes"])
            total += size
            parts[component] += size
            self.process[component] = max(self.process.get(component, 0), size)
            if component == "xmustard-agent":
                self.agent_samples += 1
        self.samples[phase] += 1
        self.tree[phase] = max(self.tree.get(phase, 0), total)
        if total > self.peak["bytes"]:
            self.peak = {"bytes": total, "phase": phase, "components": dict(parts)}

    def run(self):
        while not self.done.is_set():
            began = time.time()
            try:
                self.sample()
            except (OSError, ValueError, subprocess.SubprocessError) as e:
                self.errors.append(repr(e)[:200])
            self.done.wait(max(0.0, INTERVAL_S - (time.time() - began)))

    def stop(self):
        self.done.set()
        self.join(10)


def go_build(out, package):
    run(["go", "build", "-o", out, package], cwd=os.path.join(REPO_ROOT, "api-go"))
    return out


def make_repo(repo):
    shutil.copytree(os.path.join(HERE, "fixture"), repo, ignore=shutil.ignore_patterns("__pycache__"))
    git_commit_all(repo, "a small shop")


def tests_pass(repo):
    return subprocess.run(TEST_CMD, cwd=repo, capture_output=True).returncode == 0


def run_agent(binary, args, env, sampler, out_dir, timeout, prompts=None):
    """Run the agent; returns (exit status, events with arrival times, wall s, bad lines).

    prompts go to its standard input, one per line, which then ends."""
    events, bad = [], []
    with open(os.path.join(out_dir, "transcript.jsonl"), "w") as log, \
            open(os.path.join(out_dir, "agent.stderr.txt"), "w") as err:
        began = time.time()
        proc = subprocess.Popen([binary, *args], env=env, stdout=subprocess.PIPE, stderr=err, text=True,
                                stdin=subprocess.PIPE if prompts else None)
        sampler.roots["xmustard-agent"] = proc.pid
        killer = threading.Timer(timeout, proc.send_signal, [signal.SIGTERM])
        killer.start()
        if prompts:  # far below a pipe's buffer, so this cannot block
            proc.stdin.write("".join(p + "\n" for p in prompts))
            proc.stdin.close()
        for line in proc.stdout:
            at = time.time() - began
            log.write(line)
            try:
                events.append((at, json.loads(line)))
            except ValueError:
                bad.append(line[:200])
        proc.wait()
        killer.cancel()
        wall = time.time() - began
        sampler.roots.pop("xmustard-agent", None)
    return proc.returncode, events, wall, bad


def result(e, tool, role="orchestrator"):
    return e["type"] == "tool_result" and e["tool"] == tool and e["role"] == role


def check_steps(checks, events, steps):
    """Each step must appear in the transcript, after the one before it."""
    at = 0
    for label, match in steps:
        found = next((i for i in range(at, len(events)) if match(events[i][1])), None)
        checks.check(label, found is not None)
        at = found + 1 if found is not None else at


def check_offline(checks, events, model_log):
    """The transcript must show each step of the scripted run, in order."""
    check_steps(checks, events, [
        ("ground is delivered on the first turn", lambda e: result(e, "ground") and e["ok"]),
        ("recall is delivered on the first turn", lambda e: result(e, "recall") and e["ok"]),
        ("the orchestrator model is asked", lambda e: e["type"] == "model_request" and e["role"] == "orchestrator"),
        ("the failing test is run and fails", lambda e: result(e, "bash") and not e["ok"] and "FAILED (failures=1)" in e["text"]),
        ("search finds the rule", lambda e: result(e, "search") and e["ok"] and "shop/pricing.py" in e["text"]),
        ("the sister model is asked", lambda e: e["type"] == "model_request" and e["role"] == "locate" and e["model"] == "demo-sister"),
        ("the sister searches", lambda e: result(e, "search", "locate") and e["ok"]),
        ("the delegation returns an envelope", lambda e: result(e, "task") and e["ok"] and json.loads(e["text"])["status"] == "completed"),
        ("the file is edited", lambda e: result(e, "edit") and e["ok"]),
        ("the test is run again and passes", lambda e: result(e, "bash") and e["ok"] and "OK" in e["text"]),
        ("the answer is streamed", lambda e: e["type"] == "text_delta" and "all four tests" in e["text"]),
        ("the run completes", lambda e: e["type"] == "outcome" and e["outcome"] == "completed"),
    ])
    check_served(checks, model_log)


def check_served(checks, model_log):
    checks.check("every scripted turn was served", model_log and model_log[-1] == {"unserved_turns": 0}, json.dumps(model_log[-1:]))


def split_request(body):
    """A request body as (its messages as sent, everything after them), without re-encoding."""
    key = '"messages":['
    at = body.index(key) + len(key)
    messages, decoder = [], json.JSONDecoder()
    while body[at] != "]":
        at += body[at] == ","
        _, end = decoder.raw_decode(body, at)
        messages.append(body[at:end])
        at = end
    return messages, body[at:]


def check_session(checks, events, model_log, bodies):
    """Three turns of one session, and a request prefix that never changes."""
    start = lambda n: lambda e: e["type"] == "turn_start" and e["turn"] == n  # noqa: E731
    end = lambda n: lambda e: e["type"] == "turn_end" and e["turn"] == n and e["outcome"] == "completed"  # noqa: E731
    check_steps(checks, events, [
        ("turn 1 starts", start(1)),
        ("search finds the rule", lambda e: result(e, "search") and e["ok"] and "shop/pricing.py" in e["text"]),
        ("turn 1 answers where the rule is", lambda e: e["type"] == "text_delta" and "shop/pricing.py" in e["text"]),
        ("turn 1 completes", end(1)),
        ("turn 2 starts", start(2)),
        ("turn 2 searches", lambda e: result(e, "search") and e["ok"]),
        ("the sister searches", lambda e: result(e, "search", "locate") and e["ok"]),
        ("the delegation returns an envelope", lambda e: result(e, "task") and e["ok"] and json.loads(e["text"])["status"] == "completed"),
        ("the file is edited", lambda e: result(e, "edit") and e["ok"]),
        ("the test is run and passes", lambda e: result(e, "bash") and e["ok"] and "OK" in e["text"]),
        ("turn 2 completes", end(2)),
        ("turn 3 starts", start(3)),
        ("turn 3 summarises", lambda e: e["type"] == "text_delta" and "One line changed" in e["text"]),
        ("turn 3 completes", end(3)),
    ])
    checks.check("exactly three turns ran", sum(e["type"] == "turn_end" for _, e in events) == 3)
    for tool in ("ground", "recall"):
        n = sum(e["type"] == "tool_call" and e["tool"] == tool for _, e in events)
        checks.check(f"{tool} is requested exactly once", n == 1, f"{n} times")
    requests = [split_request(b) for b in bodies if json.loads(b)["model"] == "demo-orchestrator"]
    first = requests[0][0] if requests else []
    roles = [json.loads(m)["role"] for m in first]
    checks.check("the first request is system prompt, context, prompt", roles == ["system", "user", "user"] and "<ground>" in first[1] and "<recall>" in first[1], json.dumps(roles))
    checks.check("every later request starts with the same system prompt and context, byte for byte",
                 len(requests) > 3 and all(m[:2] == first[:2] for m, _ in requests[1:]), f"{len(requests)} requests")
    checks.check("every request repeats the one before it, byte for byte, and appends",
                 all(b[0][:len(a[0])] == a[0] and len(b[0]) > len(a[0]) for a, b in zip(requests, requests[1:])))
    checks.check("the tool table never changes", len({tail for _, tail in requests}) == 1)
    check_served(checks, model_log)


def write_markdown(path, r):
    mb = lambda b: "not measured" if b is None else f"{b / 1e6:.1f} MB ({b:,} bytes)"  # noqa: E731
    m, t = r["memory"], r["tokens"]
    p = r["provenance"]
    local = p["untracked_source_files"] or p["source_diff_sha256"] != hashlib.sha256(b"").hexdigest()
    lines = [f"# Harness demo: {r['verdict']}", "",
             f"Mode: {r['mode']}. Model: {r['model']}. Checkout {p['head'][:12]}{' plus uncommitted files' if local else ''}, {r['provenance']['env']['os']}.", "",
             "| Measure | Value |", "|---|---|",
             f"| Tree peak PSS (line: 100,000,000 bytes) | {mb(m['tree_peak_pss_bytes'])}, in {m['tree_peak_phase']} |",
             f"| Tree peak PSS while the agent runs | {mb(m['tree_peak_pss_by_phase'].get('agent'))} |"]
    lines += [f"| Peak PSS of one {name} process | {mb(b)} |" for name, b in sorted(m["process_peak_pss_bytes"].items())]
    lines += [f"| Agent peak RSS (VmHWM) | {mb(m['process_peak_rss_bytes'].get('xmustard-agent'))} |",
              f"| Agent start to first model request | {r['first_request_ms']} ms |",
              f"| Agent start to first model event | {r['first_model_event_ms']} ms |",
              f"| Wall time of the agent | {r['agent_wall_s']} s |",
              f"| Model requests | {r['model_requests']} |",
              f"| Tokens | {t['input']} input ({t['cached_input']} cached), {t['output']} output{', estimated as bytes/4' if t['estimated'] else ''} |",
              f"| Test passes afterwards | {'yes' if r['test_passes'] else 'no'} |", ""]
    if r["mode"] == "offline":
        lines += [f"The model is a script: its latency and answers say nothing about a real one. {r['scripted_delay_ms']} ms of the wall time is scripted waiting.", ""]
    lines += [f"PSS is sampled every {m['interval_ms']:.0f} ms, so a core process that lives for less can be missed: the peaks are lower bounds.", ""]
    lines += ["Outside the tree: " + (", ".join(f"{k} {v / 1e6:.1f} MB RSS" for k, v in sorted(m["external_peak_rss_bytes"].items())) or "nothing seen") + ".", "",
              "| Check | Result |", "|---|---|"]
    lines += [f"| {c['check']} | {'pass' if c['ok'] else 'FAIL'} |" for c in r["checks"]]
    with open(path, "w") as f:
        f.write("\n".join(lines) + "\n")


def main():
    ap = argparse.ArgumentParser(description="Run xmustard-agent on a planted bug and measure it.")
    ap.add_argument("--out", help="directory for the transcript and the reports (default: a new temporary one)")
    ap.add_argument("--scenario", choices=["task", "session"], default="task",
                    help="task: one task with -p (default); session: three prompts through a pipe, always offline")
    args = ap.parse_args()
    session = args.scenario == "session"
    script = os.path.join(REPO_ROOT, SESSION_SCRIPT) if session else os.path.join(HERE, "offline-script.json")
    scripts = SCRIPTS + [SESSION_SCRIPT] if session else SCRIPTS
    key, base = os.environ.get("XMUSTARD_MODEL_API_KEY"), os.environ.get("XMUSTARD_MODEL_BASE_URL")
    mode = "endpoint" if key and base and not session else "offline"
    if mode == "endpoint" and not os.environ.get("XMUSTARD_ORCHESTRATOR_MODEL"):
        sys.exit("harness-demo: set XMUSTARD_ORCHESTRATOR_MODEL to a model the endpoint serves")
    out = os.path.abspath(args.out) if args.out else tempfile.mkdtemp(prefix="xm-harness-demo-")
    os.makedirs(out, exist_ok=True)
    tmp = tempfile.mkdtemp(prefix="xm-harness-demo-work-")
    checks = Checks("harness-demo")
    sampler, api, fake, extra = Sampler(), None, None, {}
    try:
        print(f"== build ({mode} mode)", flush=True)
        bin_dir = os.path.join(tmp, "bin")
        api_bin, mcp_bin, core = build_binaries(bin_dir)
        agent_bin = go_build(os.path.join(bin_dir, "xmustard-agent"), "./cmd/xmustard-agent")

        repo, data = os.path.join(tmp, "repo"), os.path.join(tmp, "data")
        os.makedirs(data)
        make_repo(repo)
        checks.check("the planted bug fails the test", not tests_pass(repo))

        print("== start the API and register the workspace", flush=True)
        admin = mint_token(api_bin, data, "operator", "admin")
        agent_token = mint_token(api_bin, data, "demo-agent", "agent")
        api = Api(api_bin, data, {"XMUSTARD_AUTH": "required", "XMUSTARD_CORE_BIN": core}, log_path=os.path.join(out, "api.log")).start()
        sampler.roots["xmustard-api"] = api.proc.pid
        sampler.start()
        status, snap, _ = api.request("POST", "/api/workspaces/load", {"root_path": repo, "auto_scan": True}, token=admin)
        workspace = snap["workspace"]["workspace_id"] if status == 200 else None
        checks.check("the workspace is registered", bool(workspace), f"status={status}")
        status, _, _ = api.request("POST", f"/api/workspaces/{workspace}/index", token=admin)
        checks.check("the workspace is indexed", status == 200, f"status={status}")

        model_log, env = [], {"XMUSTARD_API_BASE": api.base, "XMUSTARD_API_TOKEN": agent_token}
        if mode == "offline":
            fake_bin = go_build(os.path.join(bin_dir, "openaifake"), "./internal/openaifake/cmd/openaifake")
            bodies_path = os.path.join(tmp, "requests.jsonl")
            fake = subprocess.Popen([fake_bin, script] + ([bodies_path] if session else []), stdout=subprocess.PIPE, text=True)
            env.update(XMUSTARD_MODEL_BASE_URL=fake.stdout.readline().strip(), XMUSTARD_ORCHESTRATOR_MODEL="demo-orchestrator",
                       XMUSTARD_SISTER_MODEL="demo-sister", XMUSTARD_MODEL_API_KEY="offline-demo-placeholder")
        else:
            for name in ("XMUSTARD_MODEL_API_KEY", "XMUSTARD_MODEL_BASE_URL", "XMUSTARD_ORCHESTRATOR_MODEL", "XMUSTARD_SISTER_MODEL"):
                if os.environ.get(name):
                    env[name] = os.environ[name]

        print(f"== xmustard-agent with {len(SESSION_PROMPTS)} prompts on stdin" if session else f'== xmustard-agent -p "{TASK}"', flush=True)
        sampler.phase = "agent"
        code, events, wall, bad = run_agent(agent_bin, ([] if session else ["-p", TASK]) + ["--json", "--workspace", repo], clean_env(env),
                                            sampler, out, AGENT_TIMEOUT_S[mode], SESSION_PROMPTS if session else None)
        sampler.stop()
        if fake:
            fake.terminate()
            model_log = [json.loads(line) for line in fake.stdout.read().splitlines()]
            fake.wait(10)
        passed = tests_pass(repo)
        diff = run(["git", "diff", "--stat", "--", "."], cwd=repo).stdout
        usage = [e["usage"] for _, e in events if e["type"] == "usage"]
        first = next(((at, e) for at, e in events if e["type"] == "model_request"), None)
        first_ms = round(first[0] * 1000) if first else None

        checks.check("stdout holds only JSON events", not bad, "; ".join(bad))
        if mode == "offline":
            if session:
                with open(bodies_path, encoding="utf-8", newline="\n") as f:
                    check_session(checks, events, model_log, f.read().rstrip("\n").split("\n"))
            else:
                check_offline(checks, events, model_log)
            checks.check("the agent exits 0", code == 0, f"exit {code}")
            checks.check("the test passes afterwards", passed)
            changed = run(["git", "status", "--porcelain"], cwd=repo).stdout.split("\n")
            checks.check("only the buggy file changed", [c for c in changed if c] == [" M shop/pricing.py"], json.dumps(changed))
        checks.check("one usage row per model request", len(usage) == sum(e["type"] == "model_request" for _, e in events))

        pss = sampler.measures_pss
        if pss:
            checks.check("the tree stays within 100,000,000 bytes of PSS", 0 < sampler.peak["bytes"] <= bench.GATE_BYTES, f"{sampler.peak['bytes']:,}")
            checks.check("the sampling is usable", not sampler.errors and not sampler.unreadable and sampler.agent_samples >= 10,
                         f"{sampler.agent_samples} agent samples, {sampler.unreadable} unreadable, {len(sampler.errors)} errors")
        else:
            print("note: PSS is only measured on Linux; memory is not reported here")
        with open(script) as f:
            delay = sum(ev.get("delay_ms", 0) for turns in json.load(f).values() for t in turns for ev in t["events"])
        extra = {
            "mode": mode, "scenario": args.scenario, "task": SESSION_PROMPTS if session else TASK, "verdict": "FAIL" if checks.failed() else "PASS" if mode == "offline" else "report only",
            "model": ", ".join(sorted({u["model"] for u in usage})) or "none", "scripted_delay_ms": delay if mode == "offline" else None,
            "agent_exit": code, "test_passes": passed, "diff_stat": diff,
            "first_request_ms": first_ms,
            "first_model_event_ms": first_ms + usage[0]["first_event_ms"] if first and usage and usage[0]["first_event_ms"] >= 0 else None,
            "agent_wall_s": round(wall, 2), "model_requests": len(usage), "usage": usage,
            "tokens": {k: sum(u[k] for u in usage) for k in ("input", "cached_input", "output")} | {"estimated": any(u["estimated"] for u in usage)},
            "memory": {
                "metric": "PSS from /proc/<pid>/smaps_rollup" if pss else "not measured on this platform",
                "limit_bytes": bench.GATE_BYTES, "tree_peak_pss_bytes": sampler.peak["bytes"] if pss else None,
                "tree_peak_phase": sampler.peak.get("phase"), "tree_peak_components": sampler.peak.get("components") if pss else None,
                "tree_peak_pss_by_phase": sampler.tree if pss else {}, "process_peak_pss_bytes": sampler.process if pss else {},
                "process_peak_rss_bytes": sampler.hwm, "external_peak_rss_bytes": sampler.external,
                "samples": dict(sampler.samples), "agent_samples": sampler.agent_samples, "interval_ms": INTERVAL_S * 1000,
                "exited_process_samples_counted_as_rss": sampler.fallbacks, "errors": sampler.errors[:5]},
            "provenance": provenance(api_bin, mcp_bin, core, scripts)}
        write_markdown(os.path.join(out, "report.md"), {**extra, "checks": checks.results})
        if mode == "endpoint":
            print(f"endpoint mode reports only: agent exit {code}, test {'passes' if passed else 'still fails'}")
    except Exception as e:  # noqa: BLE001 - the report must say that the demo did not finish
        checks.check("the demo ran to its end", False, repr(e)[:500])
    finally:
        if sampler.is_alive():
            sampler.stop()
        if fake and fake.poll() is None:
            fake.kill()
        if api:
            api.stop()
        shutil.rmtree(tmp, ignore_errors=True)
    print(f"reports: {out}")
    finish_with(checks, os.path.join(out, "report.json"), extra)


if __name__ == "__main__":
    main()
