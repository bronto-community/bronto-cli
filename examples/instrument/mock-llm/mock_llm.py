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
"""
import argparse
import json
import ssl
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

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


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # keep-alive, like the real APIs
    provider = None

    def do_GET(self):
        self._send(200, {"ok": True})  # health check

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        if self.path.rstrip("/").endswith("/v1/messages"):
            self.provider = "anthropic"
            reply = anthropic_reply(body)
            if body.get("stream"):
                self._send_raw(anthropic_sse(reply), "text/event-stream")
            else:
                self._send(200, reply)
        elif self.path.rstrip("/").endswith("/chat/completions"):
            self.provider = "openai"
            reply = openai_reply(body)
            if body.get("stream"):
                include = bool((body.get("stream_options") or {}).get("include_usage"))
                self._send_raw(openai_sse(reply, include), "text/event-stream")
            else:
                self._send(200, reply)
        else:
            self._send(404, {"error": "not found"})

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
    a = ap.parse_args()
    server = ThreadingHTTPServer((a.host, a.port), Handler)
    if a.tls_cert:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(a.tls_cert, a.tls_key)
        ctx.set_alpn_protocols(["http/1.1"])
        server.socket = ctx.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
