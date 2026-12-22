"""Serves an uninstrumented sample app over HTTP so a compose stack can run it on demand.

POST /run runs the app's main() once, in this process, and returns its output. GET / is a
health check. The app itself (../<sample>/app/main.py) is unchanged: no OpenTelemetry code.
A long-running server is also what zero-code instrumentation (OBI) attaches to.
"""
import contextlib
import importlib
import io
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, os.environ.get("APP_DIR", "/app"))
app = importlib.import_module("main")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self._send(200, b"ok\n")

    def do_POST(self):
        if self.path != "/run":
            self._send(404, b"not found\n")
            return
        out = io.StringIO()
        try:
            with contextlib.redirect_stdout(out):
                app.main()
            self._send(200, out.getvalue().encode())
        except Exception as e:  # report, keep serving
            self._send(500, f"{type(e).__name__}: {e}\n".encode())

    def _send(self, code, data):
        self.send_response(code)
        self.send_header("content-type", "text/plain")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", int(os.environ.get("PORT", "8000"))), Handler).serve_forever()
