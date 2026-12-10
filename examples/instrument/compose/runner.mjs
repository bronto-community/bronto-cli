// Serves the uninstrumented Vercel AI SDK sample over HTTP so a compose stack can run it on
// demand. POST /run imports app/main.ts afresh (it runs on import) in this process; GET / is a
// health check. The app itself is unchanged: no OpenTelemetry code. A long-running server is
// also what zero-code instrumentation (OBI) attaches to.
import http from "node:http";
import { pathToFileURL } from "node:url";

const entry = pathToFileURL(process.env.APP_ENTRY ?? "/app/app/main.ts").href;
let n = 0;

http
  .createServer(async (req, res) => {
    if (req.method !== "POST" || req.url !== "/run") {
      res.writeHead(req.method === "GET" ? 200 : 404).end(req.method === "GET" ? "ok\n" : "not found\n");
      return;
    }
    const lines = [];
    const log = console.log;
    console.log = (...a) => lines.push(a.join(" "));
    try {
      await import(`${entry}?run=${++n}`);
      res.writeHead(200).end(lines.join("\n") + "\n");
    } catch (e) {
      res.writeHead(500).end(`${e}\n`);
    } finally {
      console.log = log;
    }
  })
  .listen(Number(process.env.PORT ?? 8000), "0.0.0.0");
