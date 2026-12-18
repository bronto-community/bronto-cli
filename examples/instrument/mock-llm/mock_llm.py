"""Fake LLM server for instrumentation samples. Stdlib only, no model tokens. Plain HTTP by default,
HTTPS with --tls-cert and --tls-key (the real providers are HTTPS).

Serves Anthropic POST /v1/messages and OpenAI POST /v1/chat/completions.
Turn logic: if the request declares tools and has no tool result yet, reply with one
tool call (the first declared tool, with canned arguments); otherwise reply with a final
text answer. Usage fields are filled. Supports stream=true for both (SSE). OpenAI streaming honours
stream_options.include_usage (final chunk with empty choices and a usage object).
Responses carry the provider's usual response headers (anthropic-ratelimit-*, openai-version),
as the real APIs do: zero-code instrumentation such as OBI recognises providers by them.

    python mock_llm.py [--port 8089] [--tls-cert cert.pem --tls-key key.pem]
    python mock_llm.py --port 8095 --replay script.jsonl     # Claude Code replay, see below
    python mock_llm.py --port 8095 --record script.jsonl     # record one (spends tokens)
"""
import argparse
import json
import re
import ssl
import sys
import threading
import urllib.error
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

ARGS = {"order_id": "A-1001", "topic": "refunds"}
FINAL = "Order A-1001 shipped yesterday. Refunds are accepted within 30 days."


def tool_args(tool):
    props = (tool.get("input_schema") or tool.get("parameters") or {}).get("properties", {})
    return {k: ARGS.get(k, "A-1001") for k in props}


def anthropic_reply(body):
    msgs = body.get("messages", [])
    tools = body.get("tools") or []
    has_result = any(
        isinstance(m.get("content"), list) and any(b.get("type") == "tool_result" for b in m["content"])
        for m in msgs
    )
    if tools and not has_result:
        t = tools[0]
        content = [{"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex[:12], "name": t["name"], "input": tool_args(t)}]
        stop, usage = "tool_use", {"input_tokens": 120, "output_tokens": 24}
    else:
        content = [{"type": "text", "text": FINAL}]
        stop, usage = "end_turn", {"input_tokens": 190, "output_tokens": 21}
    return {"id": "msg_" + uuid.uuid4().hex[:12], "type": "message", "role": "assistant",
            "model": body.get("model", "mock"), "content": content, "stop_reason": stop,
            "stop_sequence": None, "usage": usage}


def openai_reply(body):
    msgs = body.get("messages", [])
    tools = body.get("tools") or []
    has_result = any(m.get("role") == "tool" for m in msgs)
    if tools and not has_result:
        fn = tools[0]["function"]
        msg = {"role": "assistant", "content": None, "tool_calls": [{
            "id": "call_" + uuid.uuid4().hex[:12], "type": "function",
            "function": {"name": fn["name"], "arguments": json.dumps(tool_args(fn))}}]}
        finish, usage = "tool_calls", (120, 24)
    else:
        msg, finish, usage = {"role": "assistant", "content": FINAL}, "stop", (190, 21)
    return {"id": "chatcmpl-" + uuid.uuid4().hex[:12], "object": "chat.completion", "created": 0,
            "model": body.get("model", "mock"),
            "choices": [{"index": 0, "message": msg, "finish_reason": finish}],
            "usage": {"prompt_tokens": usage[0], "completion_tokens": usage[1], "total_tokens": sum(usage)}}


def anthropic_sse(msg):
    """Re-emit a complete Anthropic message as the SSE event sequence."""
    def ev(name, data):
        return f"event: {name}\ndata: {json.dumps(data)}\n\n"
    start = dict(msg, content=[], stop_reason=None, usage={"input_tokens": msg["usage"]["input_tokens"], "output_tokens": 1})
    out = [ev("message_start", {"type": "message_start", "message": start})]
    for i, b in enumerate(msg["content"]):
        if b["type"] == "text":
            out.append(ev("content_block_start", {"type": "content_block_start", "index": i, "content_block": {"type": "text", "text": ""}}))
            out.append(ev("content_block_delta", {"type": "content_block_delta", "index": i, "delta": {"type": "text_delta", "text": b["text"]}}))
        else:
            out.append(ev("content_block_start", {"type": "content_block_start", "index": i, "content_block": {"type": "tool_use", "id": b["id"], "name": b["name"], "input": {}}}))
            out.append(ev("content_block_delta", {"type": "content_block_delta", "index": i, "delta": {"type": "input_json_delta", "partial_json": json.dumps(b["input"])}}))
        out.append(ev("content_block_stop", {"type": "content_block_stop", "index": i}))
    out.append(ev("message_delta", {"type": "message_delta", "delta": {"stop_reason": msg["stop_reason"], "stop_sequence": None}, "usage": {"output_tokens": msg["usage"]["output_tokens"]}}))
    out.append(ev("message_stop", {"type": "message_stop"}))
    return "".join(out).encode()


def openai_sse(reply, include_usage):
    """Re-emit a complete OpenAI chat completion as chat.completion.chunk SSE events."""
    base = {"id": reply["id"], "object": "chat.completion.chunk", "created": reply["created"], "model": reply["model"]}

    def ev(choices, usage=None):
        d = dict(base, choices=choices)
        if include_usage:
            d["usage"] = usage
        return f"data: {json.dumps(d)}\n\n"

    msg = reply["choices"][0]["message"]
    finish = reply["choices"][0]["finish_reason"]
    out = [ev([{"index": 0, "delta": {"role": "assistant", "content": "" if msg.get("content") is not None else None}, "finish_reason": None}])]
    if msg.get("tool_calls"):
        for i, tc in enumerate(msg["tool_calls"]):
            head = {"index": i, "id": tc["id"], "type": "function", "function": {"name": tc["function"]["name"], "arguments": ""}}
            out.append(ev([{"index": 0, "delta": {"tool_calls": [head]}, "finish_reason": None}]))
            args = {"index": i, "function": {"arguments": tc["function"]["arguments"]}}
            out.append(ev([{"index": 0, "delta": {"tool_calls": [args]}, "finish_reason": None}]))
    else:
        words = msg["content"].split(" ")
        for j, w in enumerate(words):
            piece = w if j == 0 else " " + w
            out.append(ev([{"index": 0, "delta": {"content": piece}, "finish_reason": None}]))
    out.append(ev([{"index": 0, "delta": {}, "finish_reason": finish}]))
    if include_usage:
        d = dict(base, choices=[], usage=reply["usage"])
        out.append(f"data: {json.dumps(d)}\n\n")
    out.append("data: [DONE]\n\n")
    return "".join(out).encode()


# Response headers the real APIs send; OBI 1.0 needs one of them to classify a plain
# HTTP/1.1 call as GenAI.
PROVIDER_HEADERS = {
    "anthropic": {"anthropic-ratelimit-requests-limit": "1000", "anthropic-organization-id": "mock-org"},
    "openai": {"openai-version": "2020-10-01", "openai-processing-ms": "5"},
}


# --- Replay and record: Claude Code against the mock (bronto setup app --agent claude) ---
#
# --replay FILE serves a scripted conversation to a real Claude Code run, so its tool calls
# (Read, Edit, the smoke command) execute for real at zero model tokens. FILE is JSONL,
# one line per assistant turn of the agent conversation:
#   {"content": [{"type": "text", "text": "..."},
#                {"type": "tool_use", "name": "Edit", "input": {"file_path": "{{TARGET}}/app/main.py", ...}}]}
# A turn with tool_use blocks ends with stop_reason tool_use, one without ends the run. The
# step is the number of assistant turns in the request's history, so retries replay the same
# step. Before serving step n the mock checks the tool results of step n-1: a tool call that
# errors (a denied edit, a failing smoke command) fails the replay unless that block says
# "expect_error": true, and one marked so must error. {{TARGET}} stands for the agent's
# target directory, read from the request (the bronto prompt's "You are instrumenting the
# application in <dir>", else Claude Code's "Working directory: <dir>"), so a script works
# in any directory. {{SMOKE}} stands for the pinned copy of the smoke command the agent may run
# (the prompt's "`<command>` is the app's smoke command"), which lives in a new temporary
# directory on every run. Requests that aren't the agent conversation (no Read/Edit tools: titles,
# quota checks and other side calls; /v1/messages/count_tokens) get short canned answers and
# never consume a step. A request that doesn't fit (no step left, missing or unexpected tool
# results) gets a 400, which Claude Code doesn't retry, and is listed by GET /_replay/status
# ({"steps", "served", "errors", "side_calls"}) for the test to assert on.
#
# --record FILE forwards every request to --upstream (default https://api.anthropic.com) with
# the caller's own headers and writes the agent conversation's responses to FILE in the
# replay format (text and tool_use blocks only; the target path becomes {{TARGET}}, the pinned
# smoke command {{SMOKE}}). Request
# headers, auth included, are never logged or stored.

TARGET = "{{TARGET}}"
TARGET_PATTERNS = [
    re.compile(r"You are instrumenting the application in (\S+) \(your current directory\)"),
    re.compile(r"Working directory: (\S+)"),
]
SMOKE = "{{SMOKE}}"
SMOKE_PATTERN = re.compile(r"- `([^`]+)` is the app's smoke command `")
AGENT_TOOLS = {"Read", "Edit"}  # the agent conversation declares these; side calls don't


def text_of(content):
    if isinstance(content, str):
        return content
    out = []
    for b in content or []:
        if isinstance(b, dict):
            if isinstance(b.get("text"), str):
                out.append(b["text"])
            elif "content" in b:
                out.append(text_of(b["content"]))
    return "\n".join(out)


def find_target(body):
    texts = [text_of(m.get("content")) for m in body.get("messages", []) if m.get("role") == "user"]
    texts.append(text_of(body.get("system")))
    for pat in TARGET_PATTERNS:
        for t in texts:
            m = pat.search(t)
            if m:
                return m.group(1).rstrip(".,")
    return None


def find_smoke(body):
    texts = [text_of(m.get("content")) for m in body.get("messages", []) if m.get("role") == "user"]
    texts.append(text_of(body.get("system")))
    for t in texts:
        m = SMOKE_PATTERN.search(t)
        if m:
            return m.group(1)
    return None


def substitute(obj, old, new):
    if isinstance(obj, str):
        return obj.replace(old, new)
    if isinstance(obj, list):
        return [substitute(v, old, new) for v in obj]
    if isinstance(obj, dict):
        return {k: substitute(v, old, new) for k, v in obj.items()}
    return obj


def is_agent_conversation(body):
    names = {t.get("name") for t in body.get("tools") or [] if isinstance(t, dict)}
    return AGENT_TOOLS <= names


def turns(messages):
    """Splits the history into assistant turns (runs of consecutive assistant messages) and
    the user messages after the last one."""
    assistant, current, tail = [], None, []
    for m in messages:
        if m.get("role") == "assistant":
            if current is None:
                current = []
                assistant.append(current)
            current.append(m)
            tail = []
        else:
            current = None
            tail.append(m)
    return assistant, tail


def blocks(msgs, kind):
    return [b for m in msgs for b in (m.get("content") if isinstance(m.get("content"), list) else [])
            if isinstance(b, dict) and b.get("type") == kind]


class Replay:
    def __init__(self, path):
        self.steps = []
        with open(path) as f:
            for n, line in enumerate(f, 1):
                if line.strip():
                    try:
                        self.steps.append(json.loads(line))
                    except ValueError as e:
                        sys.exit(f"{path}:{n}: {e}")
        if not self.steps:
            sys.exit(f"{path}: no steps")
        self.lock = threading.Lock()
        self.served, self.errors, self.side = set(), [], {}

    def fail(self, msg):
        with self.lock:
            self.errors.append(msg)
        print(f"mock replay: FAIL: {msg}", file=sys.stderr, flush=True)
        return msg

    def side_call(self, kind):
        with self.lock:
            self.side[kind] = self.side.get(kind, 0) + 1

    def status(self):
        with self.lock:
            return {"steps": len(self.steps), "served": sorted(self.served), "errors": list(self.errors),
                    "side_calls": dict(self.side)}

    @staticmethod
    def tool_id(step, j):
        return f"toolu_replay_{step:02d}_{j:02d}"

    def reply(self, body):
        """The next scripted message, or (None, error)."""
        assistant, tail = turns(body.get("messages", []))
        step = len(assistant)
        if step >= len(self.steps):
            return None, self.fail(f"the script ran out: request for step {step + 1}, the script has {len(self.steps)}")
        target = find_target(body)
        if target is None:
            return None, self.fail("can't find the target directory in the request")
        smoke = find_smoke(body)
        if smoke is None and SMOKE in json.dumps(self.steps):
            return None, self.fail("the script runs {{SMOKE}}, but the request offers no pinned smoke command")
        fill = lambda obj: substitute(substitute(obj, TARGET, target), SMOKE, smoke or SMOKE)  # noqa: E731
        if step > 0:
            prev = [b for b in self.steps[step - 1]["content"] if b.get("type") == "tool_use"]
            want = {self.tool_id(step - 1, j): b for j, b in enumerate(prev)}
            got_ids = [b.get("id") for b in blocks(assistant[-1], "tool_use")]
            if got_ids != list(want):
                return None, self.fail(f"step {step + 1}: the history's last tool calls {got_ids} aren't step {step}'s {list(want)}")
            results = {b.get("tool_use_id"): b for b in blocks(tail, "tool_result")}
            for tid, call in want.items():
                r = results.get(tid)
                what = f"step {step} {call['name']} {json.dumps(fill(call.get('input')))[:160]}"
                if r is None:
                    return None, self.fail(f"{what}: no tool result")
                is_err, expect = bool(r.get("is_error")), bool(call.get("expect_error"))
                if is_err != expect:
                    state = "failed" if is_err else "succeeded, but the script expects an error"
                    return None, self.fail(f"{what} {state}: {text_of(r.get('content'))[:400]}")
        content, j = [], 0
        for b in fill(self.steps[step]["content"]):
            b = {k: v for k, v in b.items() if k != "expect_error"}
            if b.get("type") == "tool_use":
                b["id"] = self.tool_id(step, j)
                j += 1
            content.append(b)
        uses = sum(b["type"] == "tool_use" for b in content)
        with self.lock:
            self.served.add(step + 1)
        print(f"mock replay: step {step + 1}/{len(self.steps)} ({uses} tool call(s))", file=sys.stderr, flush=True)
        return {"id": "msg_replay_" + uuid.uuid4().hex[:12], "type": "message", "role": "assistant",
                "model": body.get("model", "mock"), "content": content,
                "stop_reason": "tool_use" if uses else "end_turn", "stop_sequence": None,
                "usage": {"input_tokens": 0, "output_tokens": 0}}, None


def side_reply(body):
    """A short answer for a request that isn't the agent conversation."""
    text = "OK"
    if "title" in text_of(body.get("system")).lower():
        text = '{"title": "Instrument the app"}'
    return {"id": "msg_side_" + uuid.uuid4().hex[:12], "type": "message", "role": "assistant",
            "model": body.get("model", "mock"), "content": [{"type": "text", "text": text}],
            "stop_reason": "end_turn", "stop_sequence": None, "usage": {"input_tokens": 0, "output_tokens": 0}}


def message_from_sse(data):
    """Assembles an Anthropic message from its SSE event stream."""
    msg, blocks_ = None, {}
    for line in data.decode("utf-8", "replace").splitlines():
        if not line.startswith("data:"):
            continue
        try:
            ev = json.loads(line[5:].strip())
        except ValueError:
            continue
        t = ev.get("type")
        if t == "message_start":
            msg = ev["message"]
        elif t == "content_block_start":
            blocks_[ev["index"]] = dict(ev["content_block"], _json="")
        elif t == "content_block_delta":
            b, d = blocks_[ev["index"]], ev["delta"]
            if d.get("type") == "text_delta":
                b["text"] = b.get("text", "") + d["text"]
            elif d.get("type") == "input_json_delta":
                b["_json"] += d["partial_json"]
        elif t == "message_delta" and msg is not None:
            msg["stop_reason"] = ev["delta"].get("stop_reason")
    if msg is None:
        return None
    content = []
    for i in sorted(blocks_):
        b = blocks_.pop(i)
        raw = b.pop("_json")
        if b.get("type") == "tool_use" and raw:
            b["input"] = json.loads(raw)
        content.append(b)
    msg["content"] = content
    return msg


class Recorder:
    def __init__(self, path, upstream):
        self.path, self.upstream = path, upstream.rstrip("/")
        self.lock, self.steps = threading.Lock(), {}

    def record(self, body, data, ctype):
        if not is_agent_conversation(body):
            return
        msg = message_from_sse(data) if "event-stream" in ctype else json.loads(data)
        target = find_target(body)
        if not msg or target is None:
            print("mock record: couldn't read a step (no message or no target)", file=sys.stderr, flush=True)
            return
        assistant, tail = turns(body.get("messages", []))
        content = []
        for b in msg.get("content", []):
            if b.get("type") == "text":
                content.append({"type": "text", "text": b["text"]})
            elif b.get("type") == "tool_use":
                content.append({"type": "tool_use", "name": b["name"], "input": b.get("input", {})})
        smoke = find_smoke(body)
        if smoke:
            content = substitute(content, smoke, SMOKE)
        content = substitute(content, target, TARGET)
        with self.lock:
            # This request carries the results of the previous step's tool calls: mark the
            # ones that failed (denied commands, say) so the replay expects them to fail.
            prev = self.steps.get(len(assistant) - 1)
            if prev is not None and assistant:
                ids = [b.get("id") for b in blocks(assistant[-1], "tool_use")]
                errs = {b.get("tool_use_id") for b in blocks(tail, "tool_result") if b.get("is_error")}
                uses = [b for b in prev["content"] if b["type"] == "tool_use"]
                for tid, use in zip(ids, uses):
                    if tid in errs:
                        use["expect_error"] = True
            self.steps[len(assistant)] = {"content": content}
            with open(self.path, "w") as f:
                for k in sorted(self.steps):
                    f.write(json.dumps(self.steps[k]) + "\n")
        print(f"mock record: step {len(assistant) + 1} ({sum(b['type'] == 'tool_use' for b in content)} tool call(s))",
              file=sys.stderr, flush=True)


REPLAY = None
RECORDER = None
HOP_HEADERS = {"host", "content-length", "connection", "accept-encoding", "keep-alive", "transfer-encoding"}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # keep-alive, like the real APIs
    provider = None

    def do_GET(self):
        if RECORDER:
            return self._forward(b"")
        if REPLAY and urlsplit(self.path).path == "/_replay/status":
            return self._send(200, REPLAY.status())
        if REPLAY and urlsplit(self.path).path != "/":
            REPLAY.side_call("GET " + urlsplit(self.path).path)
        self._send(200, {"ok": True})  # health check

    def do_HEAD(self):
        if RECORDER:
            return self._forward(b"")
        if REPLAY:
            REPLAY.side_call("HEAD " + urlsplit(self.path).path)  # Claude Code's connectivity check
        self.send_response(200)
        self.send_header("content-length", "0")
        self.end_headers()

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length", 0)))
        if RECORDER:
            return self._forward(raw)
        body = json.loads(raw or b"{}")
        path = urlsplit(self.path).path.rstrip("/")  # Claude Code adds ?beta=true
        if REPLAY:  # the request's shape only, never its headers
            print(f"mock replay: {self.command} {path} model={body.get('model')} tools={len(body.get('tools') or [])} "
                  f"messages={len(body.get('messages') or [])} stream={bool(body.get('stream'))}", file=sys.stderr, flush=True)
        if path.endswith("/v1/messages/count_tokens"):
            if REPLAY:
                REPLAY.side_call("count_tokens")
            self._send(200, {"input_tokens": len(json.dumps(body)) // 4})
        elif path.endswith("/v1/messages"):
            self.provider = "anthropic"
            if REPLAY and is_agent_conversation(body):
                reply, err = REPLAY.reply(body)
                if err:
                    self.provider = None
                    return self._send(400, {"type": "error", "error": {"type": "invalid_request_error", "message": "mock replay: " + err}})
            elif REPLAY:
                REPLAY.side_call("messages:" + str(body.get("model")))
                reply = side_reply(body)
            else:
                reply = anthropic_reply(body)
            if body.get("stream"):
                self._send_raw(anthropic_sse(reply), "text/event-stream")
            else:
                self._send(200, reply)
        elif path.endswith("/chat/completions"):
            self.provider = "openai"
            reply = openai_reply(body)
            if body.get("stream"):
                include = bool((body.get("stream_options") or {}).get("include_usage"))
                self._send_raw(openai_sse(reply, include), "text/event-stream")
            else:
                self._send(200, reply)
        else:
            if REPLAY:
                REPLAY.fail(f"unexpected request {self.command} {path}")
            self._send(404, {"error": "not found"})

    def _forward(self, raw):
        """Record mode: pass the request to the upstream API as is and record its response."""
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_HEADERS}
        req = urllib.request.Request(RECORDER.upstream + self.path, data=raw or None, headers=headers, method=self.command)
        try:
            with urllib.request.urlopen(req, timeout=600) as r:  # nosec B310 -- fixed upstream URL
                code, ctype, data = r.status, r.headers.get("content-type", ""), r.read()
        except urllib.error.HTTPError as e:
            code, ctype, data = e.code, e.headers.get("content-type", ""), e.read()
        path = urlsplit(self.path).path.rstrip("/")
        print(f"mock record: {self.command} {path} -> {code}", file=sys.stderr, flush=True)
        if code == 200 and self.command == "POST" and path.endswith("/v1/messages"):
            try:
                RECORDER.record(json.loads(raw), data, ctype)
            except (ValueError, KeyError) as e:
                print(f"mock record: couldn't record a step: {e}", file=sys.stderr, flush=True)
        self._send_raw(data, ctype or "application/json", code)

    def _send(self, code, obj):
        self._send_raw(json.dumps(obj).encode(), "application/json", code)

    def _send_raw(self, data, ctype, code=200):
        self.send_response(code)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(data)))
        for k, v in PROVIDER_HEADERS.get(self.provider, {}).items():
            self.send_header(k, v)
        self.provider = None
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8089)
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--tls-cert", help="serve HTTPS with this certificate (PEM)")
    ap.add_argument("--tls-key", help="private key for --tls-cert (PEM)")
    ap.add_argument("--replay", metavar="FILE", help="serve this scripted Claude Code conversation (JSONL)")
    ap.add_argument("--record", metavar="FILE", help="forward to --upstream and record the agent conversation here")
    ap.add_argument("--upstream", default="https://api.anthropic.com", help="with --record: the real API")
    a = ap.parse_args()
    if a.replay and a.record:
        ap.error("--replay and --record exclude each other")
    if a.replay:
        REPLAY = Replay(a.replay)
    if a.record:
        RECORDER = Recorder(a.record, a.upstream)
    server = ThreadingHTTPServer((a.host, a.port), Handler)
    if a.tls_cert:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(a.tls_cert, a.tls_key)
        ctx.set_alpn_protocols(["http/1.1"])
        server.socket = ctx.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
