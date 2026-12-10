#!/usr/bin/env python3
"""Checks one smoke run in the test org against the sample's expected.yaml.

    scripts/test-env python3 examples/instrument/verify.py <sample> <run_id> [--bronto path/to/bronto]

Uses only existing bronto commands: `traces services`, `traces list`, and `search` with
--eq (spans: Resource:<key>, logs: $<key>, no `attributes.` prefix). Prints one line per
check ("ok" / "MISSING") and exits 1 if any check fails. Run it through scripts/test-env.
"""
import json
import os
import subprocess
import sys
import time

sample, run_id = sys.argv[1], sys.argv[2]
bronto = sys.argv[sys.argv.index("--bronto") + 1] if "--bronto" in sys.argv else "bronto"
here = os.path.dirname(os.path.abspath(__file__))
exp = open(os.path.join(here, sample, "expected.yaml")).read()
prefix = next(l.split(":", 1)[1].strip() for l in exp.splitlines() if l.startswith("service_name_prefix:"))
service = f"{prefix}-{run_id}"


def bronto_json(*args):
    out = subprocess.run([bronto, *args, "-o", "json"], capture_output=True, text=True).stdout
    try:
        return json.loads(out)
    except ValueError:
        return []


def wait_for(fn, tries=12):
    for _ in range(tries):
        r = fn()
        if r:
            return r
        time.sleep(5)
    return fn()


failed = []


def check(name, ok, detail=""):
    print(f"{'ok     ' if ok else 'MISSING'} {name} {detail}")
    if not ok:
        failed.append(name)


svcs = wait_for(lambda: bronto_json("traces", "services", "-s", service, "--since", "30m"))
check("service listed by `traces services`", bool(svcs), service)
spans = bronto_json("search", "--eq", f"Resource:bronto.instrument.run_id={run_id}", "-d", f".traces/{service}", "--since", "30m", "--limit", "200")
check("run_id resource attribute on every span", bool(spans) and all(s.get("attributes.Resource:bronto.instrument.run_id") == run_id for s in spans), f"{len(spans)} spans")


def op(s):
    return s.get("attributes.Span:gen_ai.operation.name", "")


agent = [s for s in spans if op(s) == "invoke_agent"]
chat = [s for s in spans if op(s) == "chat"]
tool = [s for s in spans if op(s) == "execute_tool"]
check("agent run span", len(agent) >= 1, f"{len(agent)}")
check("chat spans >= 2", len(chat) >= 2, f"{len(chat)}")
for a in ("gen_ai.request.model", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens"):
    check(f"chat has {a}", bool(chat) and all(f"attributes.Span:{a}" in s for s in chat))
check("tool span with gen_ai.tool.name", any("attributes.Span:gen_ai.tool.name" in s for s in tool), f"{len(tool)}")
msgs = sorted({k.split(".")[1].split(":")[1] for s in spans for k in s if "gen_ai.input.messages" in k or "gen_ai.output.messages" in k})
print("info    message attributes present (content must be off):", msgs or "none")
tids = {s.get("attributes.Span:trace_id") for s in spans}
check("single trace", len(tids) == 1, f"{len(tids)}")
logs = bronto_json("search", "--eq", f"$bronto.instrument.run_id={run_id}", "-d", f"default/{service}", "--since", "30m", "--limit", "200")
check("logs present", len(logs) >= 1, f"{len(logs)}")
check("logs linked to a trace", any(l.get("attributes.$trace_id") for l in logs), f"{sum(1 for l in logs if l.get('attributes.$trace_id'))}/{len(logs)} with trace_id")
print("trace_id=" + (next(iter(tids)) if tids else ""))
sys.exit(1 if failed else 0)
