# Instrumentation plan JSON (`bronto.instrument.plan/v1alpha1`)

`bronto setup app|compose|cluster --dry-run --json` prints one plan object.
A coding agent carries out the steps the CLI can't automate. The Go types in
`types.go` and `export.go` are the source of truth, and the golden files in
`testdata/golden/plan/` are full examples.

**Stability.** `schema_version` changes when a field is renamed or removed,
or when its meaning changes. New fields can appear in the same version, so
consumers must ignore fields they don't know. Enum values below are closed
for a version, except `detection.components[].name` and `playbook`.

| Field | Type | Meaning |
|---|---|---|
| `schema_version` | string | `bronto.instrument.plan/v1alpha1` |
| `run_id` | string | Omitted unless a run id was asked for (CI and tests only: a hidden `--run-id` flag, or `BRONTO_INSTRUMENT_RUN_ID` in the environment). Then the smoke run is tagged with the resource attribute `bronto.instrument.run_id=<run_id>`, and `bronto setup verify --run` finds that run's telemetry by it. Without one, no generated file or step mentions run ids |
| `target` | object | `kind`: `app`, `compose` or `cluster`. `location`: a directory, a compose file, or a kube context (`""` means the current one). `remote`: true for owner/repo |
| `tier` | string | `baseline` (OBI plus a collector, no code changes) or `full` (code changes). `auto` is resolved before output, so it never appears here |
| `capture_content` | bool | Whether prompts, completions and tool arguments are sent. Off unless `--capture-content` |
| `pr` | bool | Deliver the changes as a pull request |
| `export` | object | How services send to Bronto, see below |
| `detection` | object | What was found: `languages[]`; `components[]` (`name`, `category`: `agent-framework`, `llm-client`, `otel`, `otel-collector` or `obi`; `language`, `evidence`: the file or env var it came from, `playbook`); `services[]` (`name`, `namespace`, `kind`, `image`, `build`, `ports[]`, `network_mode`, `networks[]`, `components[]`; for a compose service built locally, components come only from what its Dockerfile copies from the build context); `related[]` (other targets inside this one); `notes[]` |
| `steps[]` | array | In order. `id` (`01-write_file`), `kind`, `tier`, `summary`, `service`, `playbook`, `files[]`, `env[]` (`name`, `value`), `command`, `automated` |
| `files[]` | array | Files the plan creates or changes: `path` (relative to the target's directory; for compose, the compose file's directory; for cluster, `--out`), `action` (`create` or `modify`), `summary`, `content` (the full file after the change: for compose, the user's compose file with a `bronto-obi-<service>` sidecar per service with an agent framework or LLM client (`pid` and `network_mode` `service:<service>`, privileged, no Docker socket; `OTEL_SERVICE_NAME` is the service name, the process is found by `OTEL_EBPF_OPEN_PORT`, or `OTEL_EBPF_AUTO_TARGET_EXE=*` without ports) and `bronto-collector` appended to `services`, all other bytes unchanged; with `--shared-obi`, one `bronto-obi` instead, privileged in the host's PID namespace with the Docker socket mounted) |
| `verify` | object | `command` (the exact `bronto setup verify` call), `service`, `services[]` (the `service.name` values the plan instruments, which `bronto setup` waits for after applying; empty means any), `run_id`, `expect[]` (`traces`, `genai`), `spans[]` (`operation`, `min`, `required`, `attributes[]`), `no_fields[]` (attributes that must be absent while content capture is off) |
| `warnings[]` | array | Say these to the user before applying |

## Step kinds

| `kind` | Who | What to do |
|---|---|---|
| `write_file` | CLI (`automated: true`) | Write `files[]` whose path is in `steps[].files` |
| `agent_edit` | agent | Change the code in `files` following the playbook named by `playbook`, in `internal/instrument/playbooks/` or the `bronto-instrument` skill. Keep any existing exporter |
| `set_env` | agent or user | Set `env[]` where the service runs (`.env`, compose `environment`, a deployment manifest, a secret store for the key) |
| `run` | user or agent, or the CLI when `automated` | Run `command`, for example a deploy or a smoke run. `env[]` holds what the run needs. A `run` step without `command` or `env` means "use the app": make requests that reach an LLM. Compose's `docker compose up -d` is automated: `bronto setup compose` runs it unless `--no-up` |
| `verify` | CLI | After applying, `bronto setup` waits for the GenAI calls itself (see Applying). Later, run `command` (or plain `bronto setup verify`). Exit 0: healthy, 1: needs attention (follow each failed check's `fix`), 6: no data yet (wait and retry; 2 is a usage error, with an error envelope on stderr) |

## `export`

| Field | Meaning |
|---|---|
| `endpoint` | Ingestion base URL for the account's region (`https://ingestion.<region>.bronto.io`) or the configured `ingest_url`. Signals go to `<endpoint>/v1/{traces,metrics,logs}` |
| `protocol` | Always `http/protobuf` |
| `headers` | `x-bronto-api-key: ${BRONTO_INGEST_KEY}`. The key is always a placeholder |
| `key_env` | `BRONTO_INGEST_KEY`: an ingestion-only key. Never use the CLI's own `BRONTO_API_KEY` here |
| `service_name`, `service_namespace` | `service.name` names the log dataset and `service.namespace` the collection |
| `env[]` | The full SDK environment: endpoint, protocol, headers, `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta`, `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental`, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` (permanent attributes only; the run id goes on the smoke run alone), `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` |

## Verify report (`bronto setup verify -o json`)

`status` (`healthy`, `needs_attention` or `no_data`), `exit_code`, `target`
(without flags: what the last setup instrumented, e.g. `compose /src/shop/compose.yaml`),
`service` (with one service), `expected_services[]` (with several), `run_id`,
`since`, `services[]` (the `service.name` values seen), and `checks[]`. Each
check has `check`, `ok`, `required`, `count`, `detail`, `fix` and `query` (the
where clause that finds the check's spans, to rerun with `bronto search`).
With several services each gets a required `service:<name>` check (with
`--expect genai`: it needs a chat span). Verify reads the matching spans in one
search and evaluates every check on them. A failed check with `required:
false` is a warning and doesn't change the status.

Without an agent and without `--service`/`--run`, verify checks the last
setup's services (from the last-setup record, below) since that setup ran (at
most a day back; `--since` overrides it), with `--expect genai`.

## Applying (`--yes`)

The CLI carries out the steps with `automated: true` and lists the rest on
stderr as "Next". stdout stays what it was: the plan (JSON with `-o json`).

- **compose:** writes `files[]` next to the compose file. Reapplying replaces
  the services an earlier run added (found by name or by their
  `# added by bronto setup compose` comment), so switching to or from
  `--shared-obi`, or losing a service, leaves no stale OBI behind. Services
  on the full tier get no sidecar. The collector reads `BRONTO_INGEST_KEY`
  from the environment (`.env` or the shell); it is never written into a
  file. Then it starts the stack with `docker compose up -d` from the compose
  file's directory (without `-f` when the file is the one docker compose picks
  there, so a `docker-compose.override.yml` applies as usual): `--yes` starts
  it, `--no-up` skips it, on a terminal it asks. When `BRONTO_INGEST_KEY` is in
  neither the shell nor `.env`, it says so and doesn't start the stack. A
  failed start is `instrument_apply_failed` (the files stay written).
- **cluster:** writes `files[]` into `--out`. Inside a git repository it
  commits them instead to a new local branch `bronto/instrument-cluster-<yyyymmdd-hhmmss>` (UTC)
  (git plumbing: the working tree, index and current branch are untouched),
  writes the pull request description to `.git/bronto-pr-<branch>.md`, and
  never pushes. With `--apply` (`Options.Install`) the install steps become
  automated: secret from `BRONTO_INGEST_KEY` over stdin, `helm upgrade
  --install` of both pinned charts.
- **app:** nothing to apply: it lists the steps for the user or their agent
  (no `--yes` needed), then waits as below.

### Waiting for GenAI calls

After applying, `bronto setup` polls Bronto (one search every 5 seconds) for
the first chat span (`gen_ai.operation.name=chat`) of each service in
`verify.services`, since the apply, and prints each service once as it
arrives, with its model, tokens and duration, then a link to the data. On a
terminal (text output, stdin and stdout a TTY) it waits up to 10 minutes when
the services are running (compose started, `cluster --apply`, app); elsewhere,
and with `-o json`, only with `--wait <duration>`. `--no-wait` never waits.
With `-o json` the progress goes to stderr and stdout stays the plan. Exit
codes: 0 when every service arrived, when nothing waited, or when the user
stopped waiting with Ctrl-C (the setup is done; it prints how to check later);
1 when some services arrived and others didn't before the wait ran out; 6 when
none did.

### Last-setup record

Each run that applies a plan (not `--dry-run`) writes
`<config dir>/bronto/last-setup.json`, next to the CLI's `config.toml`
(`BRONTO_CONFIG_DIR`, else the OS user config directory, e.g.
`~/Library/Application Support` on macOS, `~/.config` on Linux). It holds no
secrets: `kind`, `target` (absolute path, or kube context), `services[]`,
`applied_at`, `profile`, `region`, `collection` (the `service.namespace` set,
if any) and `run_id` (CI only). `bronto setup verify` without flags reads it.
