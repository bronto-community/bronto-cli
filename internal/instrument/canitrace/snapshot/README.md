# canitrace snapshot

This directory is embedded into the CLI. It holds a copy of the data
canitrace publishes, a vendor-neutral project that measures how well
GenAI SDKs and frameworks are instrumented with OpenTelemetry:

- `api/v1/index.json` (schema `canitrace.recipe-index/1`)
- `api/v1/subjects/<id>.json` (schema `canitrace.recipe/1`)
- `api/v1/schemas/` (the JSON schemas of both; not read by the CLI)

`api/` comes unchanged from the canitrace data release pinned in
[`../snapshot.pin`](../snapshot.pin) (tag and SHA-256 of
`canitrace-api-v1.tar.gz`). Don't edit it by hand. To refresh it, set the
pin to the new `data-*` release and its digest, run `make
canitrace-snapshot` and commit the pin with the changed files. The target
downloads the archive, checks it against the pinned digest, and replaces
`api/` with its contents; this README stays.

Without `api/` (only this README), `bronto setup app` works as it does
without canitrace: no plan step gets a `recipe`, and the agent prompt has
no recipe section.

To try other canitrace output, point `BRONTO_CANITRACE_DIR` at a directory
with the same layout; it replaces this snapshot.
