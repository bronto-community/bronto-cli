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
| `target` | object | `kind`: `app`, `compose` or `cluster`. `location`: a directory, a compose file, or a kube context (`""` means the current one). `remote`: true for owner/repo. A cluster plan covers the Kubernetes namespaces chosen with `-n` (or `--all-namespaces`); without either, setup cluster prints no plan: a terminal asks which, elsewhere it stops with `usage_namespace_required` and the hint lists the namespaces with workloads (those with an LLM client marked `(AI)`). A `-n` namespace the scan found no workloads in adds a warning (nothing is watched there); a system namespace is `usage_system_namespace`; `--all-namespaces` with no workloads anywhere is `instrument_no_workloads` |
| `tier` | string | `baseline` (OBI plus a collector, no code changes) or `full` (code changes). `auto` is resolved before output, so it never appears here |
| `capture_content` | bool | Whether prompts, completions and tool arguments are sent. Off unless `--capture-content` |
| `pr` | bool | Deliver the changes as a pull request |
| `pull_request` | object | Cluster with `--pr` only: `repo` (owner/repo), `branch` (`bronto/instrument-cluster-<context>`, stable so a rerun updates it), `base` (omitted: the repository's default branch), `title`, `files[]` (paths in the repository: `--out`'s path in the clone plus each `files[].path`) |
| `export` | object | How services send to Bronto, see below |
| `detection` | object | What was found: `languages[]`; `components[]` (`name`, `category`: `agent-framework`, `llm-client`, `otel`, `otel-collector` or `obi`; `language`, `evidence`: the file or env var it came from, `playbook`: an embedded playbook's name, empty when there is none; `boto3` counts as an `llm-client` only when Python code calls Amazon Bedrock); `services[]` (`name`, `namespace`, `kind`, `image`, `build`, `ports[]`, `network_mode`, `networks[]`, `profiles[]` (a service behind compose profiles: its sidecar gets the same ones, and it isn't watched), `one_shot` (a compose service another one waits for with `condition: service_completed_successfully`, such as a migration: no sidecar, not watched, and a note says so), `components[]`; for a compose service built locally, components come only from what its Dockerfile copies from the build context); `related[]` (other targets inside this one); `notes[]`; for cluster, `platform` (`name`: `gke-autopilot`, `eks-fargate` or `openshift`; `evidence`; `blocks`: OBI's privileged DaemonSet can't run there, so setup cluster stops with `instrument_cluster_unsupported` and prints no plan) |
| `steps[]` | array | In order. `id` (`01-write_file`), `kind`, `tier`, `summary`, `service`, `playbook`, `skill`, `files[]`, `env[]` (`name`, `value`), `command`, `recipe`, `automated` |
| `files[]` | array | Files the plan creates or changes: `path` (relative to the target's directory; for compose, the compose file's directory; for cluster, `--out`), `action` (`create` or `modify`), `summary`, `content` (the full file after the change: for compose, the user's compose file with a `bronto-obi-<service>` sidecar per service, except a collector or OBI already there and services on the full tier (`pid` and `network_mode` `service:<service>`, privileged, no Docker socket; `OTEL_SERVICE_NAME` is the service name, the process is found by `OTEL_EBPF_OPEN_PORT`, or `OTEL_EBPF_AUTO_TARGET_EXE=*` without ports) and `bronto-collector` appended to `services`, all other bytes unchanged; with `--shared-obi`, one `bronto-obi` instead, privileged in the host's PID namespace with the Docker socket mounted; for cluster, Helm values whose OBI `discovery.instrument` selects each namespace chosen with `-n` (`k8s_namespace`), or with `--all-namespaces` `*` minus the system namespaces and `bronto`) |
| `verify` | object | `command` (the exact `bronto setup verify` call), `service`, `services[]` (the `service.name` values the plan instruments, which `bronto setup` waits for after applying; at least one span from any of them is required, and one that sends nothing is information; empty means any), `genai_services[]` (those of `services` where detection found an agent framework or LLM client: only they must also send GenAI spans; omitted when there are none), `run_id`, `expect[]` (`traces`, plus `genai` when `genai_services` isn't empty), `spans[]` (the GenAI spans expected of `genai_services`: `operation`, `min`, `required`, `attributes[]`; omitted without them; `invoke_agent` is required only on the full tier of an app with an agent framework, never for an LLM client alone), `no_fields[]` (attributes that must be absent while content capture is off) |
| `warnings[]` | array | Say these to the user before applying |
| `existing[]` | array | Telemetry already at the target, see "Something already there": `kind` (`collector`, `obi`, `otel-operator`, `otel-sdk`, `bronto-setup`), `name`, `namespace`, `evidence`, `ours` (an earlier bronto setup added it), `recorded` (it is in this machine's setup record: a rerun updates it in place). Omitted when nothing was found |
| `existing_mode` | string | `amend`, `replace` or `add` (`--existing`, or the answer on a terminal). Omitted when nothing needed a decision |
| `key` | object | compose and cluster only: how the plan provides the ingestion key, see "Ingestion keys". `source` (`create`, `reuse`, `keep`, `env`, `manual`), `name`, `ttl_seconds` (0 or absent: no expiry), `store` (`.env`, or `secret bronto/bronto-ingest`), `rotate`, `revoke[]` (keys an earlier setup created that are revoked once the new one is in use), `note`. Never the secret |

## Step kinds

| `kind` | Who | What to do |
|---|---|---|
| `write_file` | CLI (`automated: true`) | Write `files[]` whose path is in `steps[].files` |
| `agent_edit` | agent | Change the code in `files` following the playbook named by `playbook`, in `internal/instrument/playbooks/` or the `bronto-instrument` skill. Keep any existing exporter. `recipe`, when present, names a canitrace recipe for the component (see below). A step with `skill` instead of `playbook` is the base layer: OpenTelemetry for the app's language, following that skill (see below); it comes before any GenAI step |
| `set_env` | agent or user | Set `env[]` where the service runs (`.env`, compose `environment`, a deployment manifest, a secret store for the key) |
| `run` | user or agent, or the CLI when `automated` | Run `command`, for example a deploy or a smoke run. `env[]` holds what the run needs. A `run` step without `command` or `env` means "use the app": make requests (for `genai_services`, some that reach an LLM). Compose's `docker compose up -d` is automated: `bronto setup compose` runs it unless `--no-up` |
| `verify` | CLI | After applying, `bronto setup` waits for each service's first data itself (see Applying). Later, run `command` (or plain `bronto setup verify`). Exit 0: healthy, 7: needs attention (follow each failed check's `fix`), 6: no data yet (wait and retry; 1 is an unexpected error and 2 a usage error, each with an error envelope on stderr) |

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
`service` (with one service), `expected_services[]` (with several),
`genai_services[]` (when the GenAI checks are for some services only), `run_id`,
`since`, `services[]` (the `service.name` values seen), and `checks[]`. Each
check has `check`, `ok`, `required`, `count`, `detail`, `fix` and `query` (the
where clause that finds the check's spans, to rerun with `bronto search`).
With several services each gets a `service:<name>` check. It is required for
the services the GenAI checks are for (every service with `--expect genai`, or
only those named with `--genai-service`): they need a chat span. For the
others it is information (`required: false`, "no spans yet" when they sent
none): the required `spans` check already needs a span from any of them. The `genai:*`
checks read only the GenAI services' spans. Verify reads the matching spans in one
search and evaluates every check on them. A failed check with `required:
false` is a warning and doesn't change the status.

Without an agent and without `--service`/`--run`, verify checks the last
setup's services (from the last-setup record, below) since that setup ran (at
most a day back; `--since` overrides it), with `--expect genai` for the record's
`genai_services` only, and no GenAI checks when it has none.

## Applying (`--yes`)

The CLI carries out the steps with `automated: true` and lists the rest on
stderr as "Next". stdout stays what it was: the plan (JSON with `-o json`).

- **compose:** writes `files[]` next to the compose file. Reapplying replaces
  the services an earlier run added (found by name or by their
  `# added by bronto setup compose` comment), so switching to or from
  `--shared-obi`, or losing a service, leaves no stale OBI behind. Services
  on the full tier get no sidecar. The collector reads `BRONTO_INGEST_KEY`
  from the environment (`.env` or the shell); it is never written into the
  compose file. Setup stores a key it creates in `.env` (see "Ingestion
  keys"). Then it starts the stack with `docker compose up -d` from the compose
  file's directory, with the files the user's own `docker compose up` would
  use: no `-f` when the file is the one docker compose picks there (so a
  `docker-compose.override.yml` applies as usual) or when that directory's
  `.env` sets `COMPOSE_FILE`; with `COMPOSE_FILE` in the environment, its files
  as `-f`. When `COMPOSE_FILE` doesn't list the patched file, it is `-f` that
  file alone and the plan warns. Without a file argument, the target is
  `COMPOSE_FILE`'s first file, else the default file. `--yes` starts
  it, `--no-up` skips it, on a terminal it asks. When `BRONTO_INGEST_KEY` is in
  neither the shell nor `.env`, it says so and doesn't start the stack. A
  failed start is `instrument_apply_failed` (the files stay written).
- **cluster:** writes `files[]` into `--out`. Inside a git repository it
  commits them instead to a new local branch `bronto/instrument-cluster-<yyyymmdd-hhmmss>` (UTC)
  (git plumbing: the working tree, index and current branch are untouched),
  writes the pull request description to `.git/bronto-pr-<branch>.md`, and
  never pushes. With `--pr` (`pull_request` set) it writes nothing locally:
  it commits the files through the GitHub API (Git Data API: a tree on top
  of the branch, a commit with no custom author, the ref) to
  `pull_request.branch` in `pull_request.repo` and opens a pull request, or
  adds a commit to the existing branch and updates its open pull request
  (no commit when the files are unchanged). The token is `GH_TOKEN`,
  `GITHUB_TOKEN` or `gh auth token`; the API is `GITHUB_API_URL` or
  github.com. With `--apply` (`Options.Install`) the install steps become
  automated: the key's secret over stdin (see "Ingestion keys"; namespace and
  secret labelled `app.kubernetes.io/managed-by=bronto-setup`), `helm upgrade
  --install` of both pinned charts.
- **app:** nothing to apply: it lists the steps for the user or their agent
  (no `--yes` needed), then waits as below. With `--agent claude`, in a git
  repository, the agent's changes are committed on a new branch
  `bronto/setup-instrumentation` (checked out; the user's git configuration,
  signing included). When that commit fails they stay uncommitted on the
  branch that was checked out, and the summary says why (`commit_error`).

### Ingestion keys (compose, cluster)

Like `bronto setup <agent>`: plan, create on apply, store. The key is
ingestion-only (role `IngestionApi`) and named after the target:
`bronto-ingest-compose-<project>` (the compose project: `COMPOSE_PROJECT_NAME`,
the file's `name`, or its directory) or `bronto-ingest-cluster-<context>`; a
name in use gets `-2`, `-3`. It never expires: `POST /api-keys` without `ttl`
(the API documents an absent `ttl` as no expiry). `--key-ttl 90d` sets one
(1h to 810d, the API's maximum of 70000000 s). Coding-agent keys (`setup
<agent>`) keep their 30 days.

- **compose:** `create` writes `BRONTO_INGEST_KEY=<key>` into `.env` next to
  the compose file (created 0600, or only that line changed), and in a git
  repository adds `.env` to `.gitignore` unless git ignores it already; both
  are in `files[]` (without content). The new key is also passed to `docker
  compose up`, since a `BRONTO_INGEST_KEY` in the shell would win over `.env`
  (the plan warns about it). `reuse`: `.env` holds the key an earlier setup
  created (matched by hash). `keep`: `.env` holds a key setup didn't create;
  it is kept.
- **cluster:** keys exist only with `--apply`, which stores them as secret
  `bronto/bronto-ingest`. Without it `source` is `manual` and the secret step
  is the user's. `reuse`: the secret exists and the record says it holds the
  key an earlier setup created; it is left alone.
- `--key-from-env` (`source: env`) uses `BRONTO_INGEST_KEY` and creates
  nothing (`usage_missing_ingest_key` when it is unset); compose stores
  nothing either, cluster puts it into the secret.
- `--rotate-key` creates a new key, rolls it out (compose: `.env` and
  `docker compose up -d`; cluster: the secret, then `kubectl rollout restart`
  of the collector), and only then revokes the keys an earlier setup created
  for the target (`revoke[]`). Without the roll-out (`--no-up`, or the stack
  didn't start) the old key stays and setup says how to revoke it.
- Creating a key needs the CLI's credentials; without them the error's hint
  points at `--key-from-env`. A key is recorded as soon as it exists, so
  `--undo` revokes it even when applying failed afterwards.

### Something already there

Before applying, setup looks for telemetry already at the target (`existing[]`):
a compose service or workload running an OpenTelemetry Collector or OBI/Beyla
(by image), the OpenTelemetry Operator (its deployment, or the CRDs
`opentelemetrycollectors.opentelemetry.io`/`instrumentations.opentelemetry.io`,
read with `kubectl get crd`), OpenTelemetry SDK packages in an app's code, and
what an earlier bronto setup added (`ours`: compose services with the marker
comment or a `bronto-obi*`/`bronto-collector` name, workloads `bronto-*` in
namespace `bronto`, Helm values `bronto/*-values.yaml` in `setup cluster`'s
`--out`, the branch `bronto/setup-instrumentation`). What this machine's setup
record lists for the target is `recorded`: a rerun, which updates it in place
without asking.

Anything else stops `setup compose`, `cluster` and `app --agent` before they
change anything: on a terminal it asks; with `--yes`, or without a terminal,
it fails with `usage_existing_setup` (exit 2) and a hint. `--dry-run` never
stops: the plan lists `existing[]` and warns. `--existing` says how to proceed
(`existing_mode`). The modes mean the same on every target:

- `amend`: change what is there instead of adding a parallel setup. A foreign
  collector, OBI, Operator or SDK setup is kept and gets an `agent_edit` step
  to send to Bronto too (add Bronto's exporter, or for OBI: turn on GenAI
  capture and send to `bronto-collector`; never replace an exporter). No
  Bronto OBI is added next to a foreign one: compose adds `bronto-collector`
  only, cluster writes and installs only the collector's values and release.
- `replace`: Bronto's setup in place of what is there. The CLI removes only
  what it can put back: compose takes a foreign OBI service out of the file
  (`--undo` puts it back). Everything else of someone else's, a cluster's
  workloads included, gets a step to remove it once Bronto's setup sends data;
  the CLI never removes it (until then a foreign OBI doubles spans, which the
  plan warns about).
- `add`: Bronto's setup next to what is there, unchanged (warnings say what
  doubles).

In every mode an earlier bronto setup is updated in place, never duplicated:
compose replaces the services it added, cluster upgrades the same Helm
releases and rewrites the values files, and `setup app --agent` commits to
`bronto/setup-instrumentation` when that branch is checked out (when it isn't,
the commit step says to check it out or delete it). `bronto-collector` is
always Bronto's own: it holds the ingestion key and the GenAI pipeline.

### Undo (`--undo`)

`bronto setup app|compose|cluster [target] --undo` removes exactly what this
machine's setup record lists for the target (see Last-setup record), after
showing the steps (`-o json`: `kind`, `target`, `steps[]` with `action`,
`what`, `changed`, `note`) and confirming (`--yes`, or a terminal; `--dry-run`
only shows them). In order: compose stops and removes the containers of the
services it added (`docker compose rm -s -f`, or by their compose labels with
`docker ps`/`docker rm -f` when compose can't read the file); cluster runs `helm uninstall` for
the releases it installed; files it created are deleted, files it changed get their
earlier content back (the compose file without setup's services, foreign OBI
removed by `replace` included), lines it added to `.env` and `.gitignore` are
taken out (a file it created goes when it ends up empty); the branch it
committed to is deleted while it still points at setup's commit (setup app:
after switching back to the branch that was checked out); the secret and,
when setup created it, the namespace `bronto` are deleted; last the keys it
created are revoked (`DELETE /api-keys/{id}`), never any other key.

Something changed since setup (a file's hash, the `.env` value) stops it: a
terminal asks, otherwise `config_changed` (exit 2); `--force` goes ahead (the
compose file then keeps the user's changes and loses only setup's services).
A branch with commits of the user's is never deleted. When a step fails, the
rest still runs, the record keeps what is left (containers it couldn't stop
included, though the restored compose file no longer lists them), and the error
is `instrument_undo_failed`; rerunning `--undo` retries the rest.

### Waiting for the first data

After applying, `bronto setup` polls Bronto (every 5 seconds: one search for
the services in `verify.genai_services`, one for the rest) for the first span
of each service in `verify.services` since the apply: for a GenAI service, its
first chat span (`gen_ai.operation.name=chat`). It prints each service once as
it arrives (a chat span with its model, tokens and duration; another span with
its name and duration), then a link to the data. The wait passes once every
GenAI service has sent a chat span and at least one span has arrived; it then
watches the remaining services for 30 seconds more. A non-GenAI service that
sent nothing is listed (`! <service>  no spans yet`) but doesn't fail it. With
no services and no run id (a cluster namespace with nothing deployed yet) it
doesn't wait at all: that search would match any span in the organization. On a
terminal (text output, stdin and stdout a TTY) it waits up to 10 minutes when
the services are running (compose started, `cluster --apply`, app); elsewhere,
and with `-o json`, only with `--wait <duration>`. `--no-wait` never waits.
With `-o json` the progress goes to stderr and stdout stays the plan. Exit
codes: 0 when the wait passed, when nothing waited, or when the user stopped
waiting with Ctrl-C (the setup is done; it prints how to check later); 7
(needs attention) when spans arrived but a GenAI service sent no chat span
before the wait ran out (`✗ <service>  no GenAI call yet`); 6 when nothing
arrived.

### Last-setup record

Each run that applies a plan (not `--dry-run`) writes
`<config dir>/bronto/last-setup.json`, next to the CLI's `config.toml`
(`BRONTO_CONFIG_DIR`, else the OS user config directory, e.g.
`~/Library/Application Support` on macOS, `~/.config` on Linux). It holds no
secrets: `kind`, `target` (absolute path, or kube context), `services[]`,
`genai_services[]` (omitted when none), `applied_at`, `profile`, `region`, `collection` (the `service.namespace` set,
if any) and `run_id` (CI only). `bronto setup verify` without flags reads it.

Under `targets`, keyed `"<kind> <target>"` (the absolute compose file or app
directory, or the resolved kube context), it keeps each target's manifest:
what setup created or changed there, for reruns and `--undo`. `files[]`
(`path`, `action`: `created`, `modified` with `backup`, a copy of the earlier
content under `<config dir>/bronto/setup-backups/`, `deleted`, or `line` with
`line` or `var` and `value_sha256`; `sha256` of the content after setup),
`resources[]` (`kind`: `helm-release`, `secret`, `namespace`; `name`,
`namespace`, `context`), `keys[]` (`id`, `name`, `created_at`, `expires_at`,
`secret_sha256`, `stored`), `branch` (`repo`, `name`, `commit`, `base`,
`checked_out`) and `stop[]` (compose services whose containers an `--undo`
couldn't stop, for the next one). Never a secret.

## canitrace recipes

canitrace is a vendor-neutral project that measures how well GenAI SDKs and
frameworks are instrumented with OpenTelemetry and publishes a recipe per
setup. When the canitrace data embedded in the CLI has an in-process recipe
for a component's package (`internal/instrument/canitrace`; matched by
ecosystem, `pypi` or `npm`, and the manifest's dependency name), its
`agent_edit` step gets `recipe`. Without a match the field is absent. The
embedded data is a pinned canitrace data release
(`internal/instrument/canitrace/snapshot.pin`).

`recipe` is a reference, not the recipe itself: `source` (`canitrace`),
`subject` (canitrace's subject id), `title`, `package` (`ecosystem`, `name`:
the dependency that matched, `version`: the version measured), `range` (the
versions the measurement is taken to fit), `hint` (how this subject differs
from others behind the same package; omitted when there is none), `role`
(`in_process`, or `recommended` when the recommended setup runs in the
process), `layer` (canitrace's layer, such as `L2`), `rubric` (the scoring
rubric's version), `measured` (`from`, `to`: dates) and `href` (the
subject's document, relative to canitrace's `api/v1/`). The recipe covers
single LLM calls, not agent loops or tool calls; the playbook still says
what the agent trace must look like.

## OpenTelemetry skills (base layer)

On an app's full tier (`--tier auto` picks it for code in Python, Node.js, Go,
Java, .NET or Ruby, and for code with an agent framework or LLM client), the
first `agent_edit` step per language has `skill`: `name` (`otel-python`,
`otel-js`, `otel-go`, `otel-java`, `otel-dotnet` or `otel-ruby`), `language`
(the detected language it is for), `repo`
(`ollygarden/opentelemetry-agent-skills`), `version` (the release the CLI
pins, `v1.1.0`) and `commit` (that release's commit). The step sets up the
OpenTelemetry SDK, library instrumentation and the logging bridge; `_common.md`
(Bronto's export rules: OTLP/HTTP, the service name, OTLP logs) wins where
the two differ. `bronto setup app --agent` downloads the skill's files at
`commit`, checks each against a SHA-256 sum built into the CLI, and keeps them
in `<user cache dir>/bronto/ollygarden/<commit>/`; a mismatch stops it with
`instrument_skill_checksum_mismatch`, a failed download with
`instrument_skill_download_failed`. An app without GenAI code has no `genai`
in `verify.expect`.
