---
name: bronto-cli
description: Use when querying Bronto logs/traces, sending events, or managing Bronto resources from the command line
---

# bronto-cli

Command-line client for the [Bronto](https://bronto.io) observability platform. This file is a short orientation — `bronto --help` and `bronto <command> --help` are the source of truth for exact flags. Task guides live at https://docs.bronto.io/cli.

## Auth quickstart

- CI / agents: set `BRONTO_API_KEY` and `BRONTO_REGION` (`eu` or `us`) in the environment. No further setup needed.
- Staging/localhost: `BRONTO_BASE_URL` (and `BRONTO_INGEST_URL` for `send`) override the region-derived hosts; `--base-url` wins over env for one-off calls.
- Humans: `bronto auth login --browser` signs in through the web app (password, Google or SSO) and stores the session in the OS keychain; the org's admin must turn on CLI login first. `--email <address>` pre-fills the page (the person can change it); `--no-browser` prints the URL instead of opening it; `--port <n>` (1024-65535) fixes the callback port so an SSH tunnel (`ssh -N -o ExitOnForwardFailure=yes -L n:127.0.0.1:n`) lets a browser on another machine finish the sign-in. Plain `bronto auth login` prompts for an API key instead (`--key-stdin` to pipe it).
- No browser anywhere (a container, a cloud sandbox): `bronto auth login --signup --headless --email <e> --first-name <f> --last-name <l> --org-name <o> --region eu|us --accept-terms [--phone +<country code><number>]` creates a new account. Ask the person for every value and for their agreement to the terms first; never invent them. They click the verification link in their email on any device; the command waits (up to 30m, `--wait` to change), then stores an API key as the profile. With `-o json` it prints `{"status":"awaiting_verification"}`, then `{"status":"signed_up",...}`. Rerun the same command if it was interrupted. `auth_account_exists` means sign in instead.
- Scripting from a human's stored credential: `export BRONTO_API_KEY=$(bronto auth token)`.
- Check what's resolved and from where: `bronto auth status`.

## The six workhorse commands

```
bronto search "status >= 500" --since 1h
bronto tail "level = 'error'" --window 5m
bronto traces show <trace-id>
bronto send -d app -m 'hello world'
bronto fields -d <dataset> --since 1h
bronto context --sequence 111721913 -d <dataset> --timestamp 1711535140632
```

`search` runs a one-shot query. For users who don't want to hand-write the WHERE language, structured filter flags build it for you: `--eq field=value` (and `--ne`/`--gt`/`--ge`/`--lt`/`--le`/`--match`/`--nmatch`), repeatable and ANDed. They resolve a friendly field name to its exact spelling (`model`→`$model`, case-insensitive, optional `$`) against the dataset's field index and quote the value by shape (numbers/bools bare, strings single-quoted) — no `$`, no quotes, no exact-name hunting. They compose with a positional official WHERE (ANDed) and echo the compiled `filter:` to stderr; `--show-query` prints the compiled WHERE and exits; `--exact` disables fuzzy name resolution (verbatim names, for scripts). An unknown or ambiguous field name is a hard error (exit 2) naming candidates. Other modes: `--patterns` clusters matches into drain-style templates with counts — the fastest firehose summary; `--histogram` prints a time distribution of matches instead of events; `--saved <name>` runs a stored saved-search; `--url`/`--open` emit a web-UI deep link instead of executing — the link targets your active org, resolved from the API or the `org_id`/`BRONTO_ORG_ID` config). `tail` polls and follows new events (severity is auto-colored: errors red, warns yellow; `--include 'field~regex'` scopes a filter to one field; `--fields a,b` renders only those fields; with `--select`/`-g` it switches to aggregate mode — the same group-by re-run every `--interval` and redrawn in place at a TTY as a live dashboard with a TREND sparkline, one JSONL snapshot per tick when piped, `--select` defaulting to `count(*)`). `traces` has subcommands (`list`, `show`, `services`, `operations`, `aggregate`, `shape`) over the `.traces` logset; the ones that filter by service take `-s <service>` or, the same, `-d .traces/<service>` (a dataset outside `.traces` is a usage error). Trace span fields for `search`/dashboard queries: `Resource:service.name`, `Span:name` (operation), `Span:kind` (`Span:kind = 'SPAN_KIND_SERVER'` for entry spans), `Span:duration_nano`, `Span:status_code = 'STATUS_CODE_ERROR'` for errors. Percentiles: `p95(x)` or `percentile(x, 0.95)` (a fraction; `percentile(x, 95)` is a server 500, which the CLI annotates). Group keys with a digit segment (`Span:events.0.exception.type`) must be double-quoted in the query language; `-g` quotes them automatically. `send` posts one event (`-m`) or streams NDJSON/text lines from stdin. `fields` discovers field names in a dataset, each with a sample of the values seen (so you can spell a query correctly — e.g. see that the field is `$model` and a value is `claude-fable-5`); a positional `bronto fields -d <dataset> <name-filter>` keeps only fields whose name contains the filter (case-insensitive); the dataset always goes in `-d` (a dataset as the positional is refused). Fields and values are sampled from recent events, so a rare value (`STATUS_CODE_ERROR`) or rare field (`Span:events.*`) can be missing: widen `--since` or search before concluding it doesn't exist. To see every value of one field, `bronto fields -d <dataset> --values 'Span:status_code'` counts its distinct values over all events in the range (a grouped count search), most frequent first; `-n` sets how many (default 20), `(none)` (`null` in `-o json`, an array of `{value, count}`) counts events without the field. `context` shows events around a specific anchor event.

The default `search` table promotes the most informative parsed fields into columns (ranked by non-null frequency, then value diversity; the raw JSON blob is dropped once three real columns exist) and a TTY run ends with a stderr footer naming the discovery loop: `bronto fields -d <dataset>` lists available fields, `--select` picks columns, and `-x`/`--expand` renders every field of every event vertically, untruncated, including the `metadata.*`/`links` plumbing the table hides. `-x` is table-only — with `-o json`/`jsonl`/`csv`/`raw` it fails usage-style (those formats already carry every field; pass `-o table` to force the expanded view in a pipe).

`-d`/`--dataset` accepts a dataset **name** or UUID everywhere; a name duplicated across collections is qualified as `collection/name` (e.g. `-d prod/api-logs`). With one dataset in the account it is auto-picked; with several, the error lists them.

Agent-critical flags (global): `--dry-run` stops any mutating call — reads still run. Every mutating verb (`create`/`update`/`delete` and action verbs like `groups add-members`, `monitors mute`, `users deactivate`) prints the request as a plan document on stdout (`{"dry_run":true,"method":"POST","path":"/monitors","body":{…}}`), with names resolved to ids in `path` and secret body fields (`secret`, `password`, `api_key`, `*token`, every webhook `custom_headers` value) shown as `REDACTED`, so never send a plan's `body` back as a request. To keep a secret off the command line, pass the body with `--input <file|->` instead of `-f`. `--debug` traces requests/responses on stderr (API key header never printed; secret body fields redacted). `--timeout <s>` and `--max-retries <n>` tune the HTTP client.

## Offline mode

`bronto search --local <file|-> "<query>"` evaluates the query client-side over local NDJSON or plain text (downloaded exports, `kubectl logs` dumps) — no server, no auth needed. JSON lines are queryable by their (dotted) keys; plain lines match via `@raw ~ 'regex'`. Composes with `-o`, `--fields`, `--jq`, and `-n`; dataset/time-range/select/group flags don't apply and are rejected.
## Interactive REPL

`bronto repl -d <dataset>` opens a psql-style prompt for iterative investigation (TTY only — piped invocations are refused with exit 2). Type a WHERE expression to run it; `\since <dur>` and `\d <dataset>` change window/dataset, `\more` pages, `\fields` lists keys, `\tail` follows live until Ctrl-C, `\q` quits. Line history persists across sessions in the config dir.

## Ask (LLM-assisted)

`bronto ask "<question>"` translates natural language into a search using a user-configured OpenAI-compatible endpoint (`bronto config set ask_url <chat-completions URL>`, optional `ask_model`, key via `BRONTO_ASK_API_KEY` env — never the config file). The generated command and its reasoning print BEFORE anything runs; a TTY confirms `[Y/n]`, `--yes` runs immediately, and machine formats without `--yes` emit the plan as JSON instead of executing. Only the question plus dataset/field names are sent to the endpoint — never event data, never the Bronto API key.

## Machine-output contract

- Streaming commands (`search`, `tail`, `traces`) piped to a non-TTY default to JSONL, one JSON object per line — no flag needed. Every other command (resource `list`/`get`, `usage`, `config list`, …) piped emits a single pretty-printed JSON document (usually an array) — parse it whole, not line-by-line; pass `-o jsonl` if you want line-delimited rows.
- Force a format with `-o json|jsonl|raw|csv|table`.
- Aggregates piped stay full JSON, every time bucket included: `search -g`, `metrics query`, `metrics definitions query` and `widgets query`. For a readable summary in a script or agent, add `-o table` (or `-o csv`): `search -g` prints one row per group (GROUP, STAT, VALUE over the range, COUNT of events, TREND sparkline); the query commands one row per series (VALUE, TREND).
- `--jq '<expr>'` runs a jq expression over json/jsonl output, one result per line. On list output (`list` commands, `search`, `fields`, `tail`) it runs **once per item**, not over the whole array: write `--jq .name`, not `--jq '.[] | .name'` (a leading `.[]` iterates each item's fields and prints a stderr hint). For a whole-array expression (`length`, `sort_by`, `map`), pipe `-o json` into `jq`. Deviation from the `jq` CLI: a value that errors or halts on the expression is silently **skipped**, not a fatal abort — every other row still prints. `-r`/`--raw-output` (needs `--jq`) prints string results unquoted like `jq -r`, so `id=$(bronto monitors get <name> --jq .id -r)` captures a bare id.
- `--fields a,b,c` narrows output to those columns/keys; `--fields ?` lists the field names available instead of the data. `search` events are flattened, with parsed log fields under `message_kvs.`; `--fields status` falls back to `message_kvs.status` when the event has no exact `status` key (exact keys win) and prints it under the name you typed, so `--fields '@time,status,host'` works the same as with `tail` (which selects fields server-side) and `--select`. `--jq` runs after `--fields`: without `--fields` it sees the whole event, so use the full key (`--jq '."message_kvs.path"'`); with `--fields path` it sees only the output keys you requested (`--jq .path`). Works with json/jsonl/csv, table for resource lists, and `tail`'s table view (klp-style projection). `-o raw` and the custom trace renderers (`traces show`, `traces shape`) reject `--fields`; `--fields ?` (name listing) needs a machine format like `-o jsonl` for the streaming views (`tail`, `traces`).
- Errors go to stderr. In machine mode (non-TTY stderr) they're a stable JSON envelope: `{"error":{"code":"...","message":"...","retryable":true|false,"hint":"..."}}` (`hint` present only when there is remediation advice).
- Numbers are lossless: 64-bit ids (e.g. `metadata.sequence`) survive json/jsonl/`--jq` byte-exact.
- Exit codes:

  | Code | Meaning |
  |------|---------|
  | 0 | success |
  | 1 | unexpected/unclassified error |
  | 2 | usage error (bad flags/args) or config error |
  | 3 | auth error |
  | 4 | not found |
  | 5 | rate limited or timeout (retryable) |

## Resource commands

Resources (`datasets`, `monitors` — plus nested `monitors templates` and `monitors downtimes` — `dashboards`, `metrics definitions` (the saved queries widgets plot), `widgets` (dashboard components; create and update both require `name` and `type` — update is a full replacement — with `metric_ids`/`widget_ids`/`aux` passed as `-f` JSON or `--input body.json`), the read-only template catalogs `dashboards templates` and `widgets templates`, `parsers`, `exports`, `api-keys`, `saved-searches`, `users`, `groups`, `roles`, `webhooks`, `slack` — plus nested `slack workspaces` (list and delete only: the workspaces a `slack` integration's `workspace_id` names) — `providers` (alert integrations for AWS DevOps Agent, PagerDuty, JSM, Rootly; `secret` is write-only), `limits`, `encryption-keys`, `forward-configs`, and read-only `collections` / `log-views` / `metrics`, list-only `permissions`) share one pattern (list-only where the API documents no other verbs):

```
bronto <resource> list
bronto <resource> get <id-or-name>
bronto <resource> create -f key=value -f other=value    # or --input body.json / --input -
bronto <resource> update <id-or-name> -f key=value
bronto <resource> delete <id-or-name> --yes              # --yes skips the confirmation prompt
```

`monitors delete` and `dashboards delete` take `--cascade`: with it, a monitor delete also removes the monitor's metric definition, and a dashboard delete also removes its widgets, including nested container widgets. Without it they stay behind.

Exceptions: no `get` for `parsers`, `api-keys`, `forward-configs`, `slack workspaces`, `monitors downtimes`; no `update` for `slack workspaces`, `dashboards templates`, `widgets templates`, `metrics`, `metrics definitions`, `exports`.

`<resource> create --help` shows an example with the fields the API requires. `update` is a full-replacement PUT for `monitors`, `monitors templates`, `monitors downtimes`, `widgets`, `datasets`, `forward-configs`, `webhooks`, `slack`, `providers`, `roles`: send every field to keep (`--input body.json`). `groups update` must pass both `name` and `description` (the API blanks an omitted one), `datasets update` both `collection` and `dataset`; the CLI refuses either without them. `dashboards update` takes exactly one of `name` or `layout` per call (the CLI refuses both or neither); `saved-searches update` needs `name`, `log_ids`, `search_details`.

Composition actions beyond CRUD: `monitors events <id>` / `monitors mute <id> [--until <future-epoch-ms>|--unmute]` (exit 2 for a past `--until` or both flags); `dashboards attach-widgets <dashboard> --widget-ids <widget,…>` / `dashboards remove-widget <dashboard> <widget>` / `dashboards detach-from-template <dashboard>` (confirms on stderr); `widgets attach-widgets <group-widget> --widget-ids <widget,…>` / `widgets remove-widget <group-widget> <widget>` (only `group` widgets hold other widgets). Parents and widgets take an id or a unique name; `--widget-ids` is comma-separated or repeated. All honor `--dry-run`. `dashboards create` refuses `widget_ids` in the body (the API drops them): create, then `attach-widgets`. `dashboards update`, `attach-widgets` and `remove-widget` confirm on stderr, or with `-o json`/`--jq` print the updated dashboard (or group widget). To build a whole dashboard, use `dashboards apply` (see "Building a dashboard" below) instead of wiring these by hand.

Terraform export: `monitors|dashboards|users|groups|webhooks|slack|providers export <id-or-name> --format terraform` (`--format opentofu` also works; `terraform` is the default everywhere except `dashboards export`, whose default is the apply manifest) prints the resource as HCL text on stdout. `-o` does not apply; `--jq` and `--fields` are refused (exit 2). `monitors export` and `dashboards export --format terraform` take `--include-dependencies` to export what they reference too. `sso idps export <idp-name>` and `sso mappings export` (always the whole mapping list; both answer 404 while the organization has no SSO set up) do the same for single sign-on; `sso` has no other verbs. Secrets are never exported. Not to be confused with `exports`, the log-export jobs.

Dashboard templates: `dashboards templates list` (name, parameters, widget count, id); `dashboards templates show <template>` renders one without saving anything: its `parameters`, each widget's name and type, and each query's select/where/from_expr/groups (`-o json`: the rendered preview plus `parameters`; unset parameters appear as `{{name}}` placeholders, `--param k=v` fills them in). `dashboards create --template <template> --param k=v [--param …]` creates the dashboard in one call: Bronto copies the template's widgets and metric definitions into new objects and records `template.id` on the dashboard. Every declared parameter needs a `--param`, and an undeclared key exits 2 with the valid keys. The dashboard takes the template's name (no override; `-f`/`--input` are refused with `--template`), and a template-linked dashboard can't be renamed until `dashboards detach-from-template`. Deleting the dashboard leaves the copied widgets and definitions behind. `dashboards delete --cascade` removes the widgets but not their definitions; otherwise collect `widget_ids` from the create output and delete them yourself. `widgets templates list|get` shows the widget templates.

Org record: `org show` prints the organization's customer record (ids, name, region, billing emails, and the organizations of the same customer); `org update -f customer_name=… -f 'billing_emails=[…]'` changes it (both fields are required: without one the CLI exits 2 with `usage_missing_fields` before any request; take the value you keep from `org show`). Both honor `--jq`; `update` honors `--dry-run`.

A unique name resolves anywhere an id is accepted (users match by email; datasets support `collection/name`). Ambiguous names error with the candidate ids.

Org access: `access list` / `access check (--user <id|email> | --group <id|name>)` / `access grant (--user …|--group …) --roles <id|name,…> [--status active|invited]` / `access revoke (--user …|--group …) --yes` manage the access granted to an organization; `--org <id>` targets another organization than the key's own (without it: the key's active or only organization; several with none active is exit 2, never a guess; the `org_id` config is for web-app links and is ignored here). `access list` shows granted access only (the organization's own users are in `users list`, and `access check` answers `is_authorised: false` for them); `users access <user>` lists the organizations a user was granted.

`api-keys create` is the only chance to capture a new key: its output (the piped JSON too) holds the full `<id>.<secret>` key, never returned again, so store it from that response. `roles` on `api-keys create`/`update` must be `IngestionApi`, `SearchApi`, `AdminApi`, `AgentReadOnlyApi` or a custom role's UUID; any other name exits 2 (`usage_invalid_role`) before the request, since the API would accept it and return a key without that role. `api-keys list` shows only the id part, masked in **every** format (including json/jsonl) so it doesn't leak into pipelines or CI logs; `--reveal` unmasks it.

Tags: `tags list [--name n] [--value v] [--entity-type t]` (table: name, value, type, entity count; `-o json` keeps the API rows with the entity ids, where `--fields` selects only `name` and `value`); `tags create|update <entity-type> <entity> <name>=<value>`; `tags delete <entity-type> <entity> <name> --yes`. Entity types are the API's (`log` for a dataset, `dashboard`, `monitor`, `widget`, `saved_search`, `user`, `api_key`, `slo`, `integration`); any case is accepted; the entity is an id or, except for `slo` and `integration`, a name.

Extras beyond the uniform pattern: `monitors events|mute|check` (`check --input monitor.json` lints definitions — query syntax, window bounds, dataset existence — with non-zero exit for CI), `users deactivate|reactivate|resend-invite|groups`, `groups members|add-members|remove-members` (`add-members <group> --users <email,…> --groups <name,…>`), `monitors notifications <id> [--since 7d]`, `metrics top-keys <metric> [--since 1h]` (attribute keys, like `fields` for a dataset), `datasets parser get|set|unset <dataset> [<parser>]`, `datasets monitors|dashboards <dataset>` (what queries a dataset; check before deleting it), `forward-configs test [<forward-config>] [--bucket <b>] [--prefix <p>]` (Bronto writes and deletes a test object; exit 1 with `forward_destination_failed` when it can't).

More account commands: `policies list <resource-type> <resource-id>` lists the access policies on a resource (ids only; a dataset's type is `logset`). `datasets resolve --from-expr <expr> [--where <filter>] [--since 1h]` (`--from-expr` is required: the API answers 500 to `--where` alone) prints the ids of the datasets a query would read. `widgets patch <widget> -f …` changes one of `name`, `aux`, `layout`, or `display`/`sort` without resending the widget (`widgets update` replaces it); like it, it confirms on stderr, or with `-o json`/`--jq` prints the updated widget. User preferences have no command: the API refuses API keys (403).

`roles` ids for system roles are readable strings (`Admin`, `ReadOnly`), and a role also resolves by `display_name`. `roles update` replaces the whole role: always pass `display_name` and the exact `permissions` to grant (omitted fields are cleared; the CLI refuses a body without them). Don't copy permissions from `roles get` — reads return the full catalog. `permissions list` prints the permission names a role's `permissions` array takes (`-f 'permissions=["logs_read","dashboards_read"]'`).

## Building a dashboard: use `dashboards apply`

To build or change a dashboard, write a manifest and run `bronto dashboards apply -f <file>`. Don't wire definition and widget ids by hand: apply creates the metric definitions, widgets and dashboard, matches them by name on the next run, and makes no API writes when nothing changed. Workflow: `dashboards validate -f d.yaml --live` (runs every query once over `--since 24h`; a `!` warning means a widget would be empty; exit 0 with warnings, 2 for an invalid file, 1 for a missing dataset or rejected query) → `dashboards apply -f d.yaml --dry-run` (the plan; `-o json` has a `writes` count) → `dashboards apply -f d.yaml` → `widgets query "<widget name>"` to see the data. `-f` takes a file, a directory of `.yaml`/`.yml` (one dashboard per file) or `-`. `dashboards export <dashboard>` (YAML; `-o json`) writes an existing dashboard as a manifest that applies with zero writes.

```yaml
name: Checkout API health              # required; the identity: apply finds the dashboard by name
description: Requests, latency, errors # only set when the dashboard is created (the API can't change it)
tags: {team: checkout}                 # optional; when present it's the full tag set
widgets:
  - name: Request rate                 # required, unique in the file
    type: line                         # line (default) | bar | area | score | top-list | table | pie | donut | treemap
    queries:
      - name: requests                 # default q1, q2…; no spaces when a formula uses it
        dataset: .traces/checkout-service   # like -d: name, collection/name or id; or a list [a, b]
        select: count(*)               # count(*)/p95(x) aggregate with their function; don't set a different agg
        where: Span:kind = 'SPAN_KIND_SERVER'   # default "" (everything)
  - name: p95 latency
    unit: nanoseconds                  # see units below; the UI shows "640 ms"
    queries:
      - {name: p95, dataset: .traces/checkout-service, select: Span:duration_nano, agg: p95,
         where: "Span:kind = 'SPAN_KIND_SERVER'", group_by: [Span:name]}   # a bare field needs agg
  - name: Error rate %
    unit: percent                      # values 0-100 (fraction: 0-1), shown as a percentage
    queries:
      - {name: errors, dataset: .traces/checkout-service, select: count(*), where: "Span:status_code = 'STATUS_CODE_ERROR'"}
      - {name: total, dataset: .traces/checkout-service, select: count(*)}
    formula: errors / total * 100      # plotted alone, legend "value"; or {name: rate, expression: …}
  - name: Busiest operations
    type: top-list
    sort: value desc                   # default; value asc | name asc | name desc. Shows every group (no limit setting)
    queries:
      - {dataset: .traces/checkout-service, select: count(*), group_by: [Span:name]}
  - ref: Some shared widget            # existing widget by name or id: attached, never changed or deleted
```

Other query fields: `from_expr` (instead of `dataset`), `from` (dataset ids), `agg_params` (rate/histogram only), `unit_config`; widget fields `description`, `aux`, `unit_config`, `formulas: [{name, expression}]`; units: `nanoseconds` `microseconds` `milliseconds` `seconds` `minutes` `hours` `days`, `bytes` `kilobytes`…`yottabytes`, `kibibytes`…`yobibytes`, `percent` (0-100), `fraction` (0-1). No `reduce_to` but avg and no `agg: none` (the API never keeps them; validate refuses). A score widget shows the range total and the change vs the previous period. A formula over grouped queries has series only for groups every query returns: a service with zero errors gets no error-rate line, not 0% (the API has no fill option); dashboard `layout: [{widget, x, y, w, h}]` (leave it out: the web UI lays widgets out in two columns, ordered by widget id). Trace fields: `Resource:service.name`, `Span:name` (operation), `Span:kind = 'SPAN_KIND_SERVER'`, `Span:duration_nano` (ns), `Span:status_code = 'STATUS_CODE_ERROR'`; trace datasets are `.traces/<service.name>`. Ownership: apply tags the widgets it creates (`managed-by: bronto-cli`, `bronto-cli-owner: <dashboard id>`); remove an inline widget from the file and the next apply deletes it and its definition; a changed query gets a new definition (repoint, then delete the old one); a `ref:` or any other widget apply didn't create is only detached (an inline widget turned into a `ref:` loses its ownership tags); apply never deletes a dashboard. Applying the export of a dashboard apply didn't create adopts its widgets (a stderr note says so). Two dashboards with the manifest's name is an error listing both. A dashboard made from a template is detached from it (shown in the plan) before apply changes the dashboard, because the API rejects changes until then. A field left out (description, tags, layout, a widget's type/description/sort/aux) is kept as it is.

The pieces apply uses, for one-off changes: a widget plots the metric definitions in its `metric_ids`. `metrics definitions create --input def.json` (see `--help` for count, grouped p95 latency and error-rate formula bodies); each query needs `name`, `select`, `where` (`""` for none) and `from_expr`, e.g. `"collection" = '.traces' AND "dataset" = 'checkout-service'`. `metrics definitions query <definition> [--since 24h|--time-range "Last 7 days"] [--slices 24]` evaluates one (one row per series/group with value and sparkline; a formula's VALUE is the formula over the whole range, as the web UI shows it, stat `formula`, from one extra request with one slice — in the raw `-o json` a formula's aggregate is the mean of its bucket values, so add `--slices 1` there; a stderr warning when everything is zero — for data ingested minutes ago that can be a cached zero, and a definition whose query differs, even only in `where`, is evaluated fresh; `-o json` is the raw /timeseries response); `widgets query <widget>` evaluates every definition a widget plots. `metrics query --select 'count(*)' -d <dataset> [--where ..] [-g <key>] [--agg p95 for a bare field]` runs an ad-hoc query once (POST /timeseries/search, saves nothing) with the same output and time flags; `--input body.json|-` takes `{"queries": [...], "formulas": [...]}` instead. Definitions have no update (the API has none): create a new one, repoint the widget, delete the old. Deleting a widget leaves its definitions. `/metrics/definitions` is not in the published OpenAPI spec.

## Utility commands

`bronto ping` (reachability + latency), `bronto version` (`-o json` for machine parsing), `bronto config list` (resolved config with provenance), `bronto usage --since 7d` (ingestion/search volume).

## Query validation

`bronto query check "<expr>"` validates syntax client-side (caret-positioned errors) against the full search grammar (comparisons, `[NOT] IN (…)`, `[NOT] LIKE`/`ILIKE` with `%` wildcards, `REGEXP`/`~`, `IS [NOT] NULL`, `EXISTS f`, `LOWER(f)`, free-text terms like `slow` or `"slow to respond"`) and, with `-d <dataset>`, warns on fields not seen recently (did-you-mean included); `--strict` makes unknown fields fatal for CI. It also warns on unquoted values: `level = error` compares against the *field* `error` and matches nothing — strings take single quotes, double quotes name fields. `-o json` prints `{"valid":true,"fields":[…],"warnings":[…]}` (failures are the usual error envelope); `-` reads the expression from stdin. Server 400s on searches automatically carry the same local diagnosis when applicable.

## Escape hatch

Any endpoint without a dedicated command: `bronto api <METHOD> <path>`, e.g. `bronto api GET /monitors -f limit=10` or `bronto api POST /search --input query.json`. Auth and region are resolved the same way as every other command.

## Exports

```
bronto exports create --dataset <dataset> --since 1h --where "status=500" --wait
bronto exports create --dataset <dataset> --since 1h --download out.ndjson.zst
```

`--wait` polls until the export is `COMPLETE`/`FAILED`, giving up after `--wait-timeout` (default 15m) with a non-zero `export_wait_timeout` exit; `--download <path>` implies `--wait` and saves the result as zstd-compressed NDJSON (`zstd -dc out.ndjson.zst | bronto search --local - "<query>"`). Without `--since`/`--from` the export covers the last 15 minutes.

## Agent connections

`bronto setup <agent>` does both parts below in one plan and one confirmation: the MCP server, and, for Claude Code and Codex only, the agent's built-in OpenTelemetry export (its own logs, metrics and traces; prompts and responses, and for Claude Code tool details and tool output, only with `--content`: without a terminal or with `--yes` it stays off unless the flag is given, a rerun without the flag keeps the content settings as they are, and `--content`/`--content=false` reset them all to the on/off defaults; raw API bodies always stay off; Codex always logs full tool arguments, and setup sets `[otel].tool_result = { max_bytes = 0 }` without content, replacing any size; Claude Code always sends the account email; repeatable `--config key=value` sets one telemetry setting after the defaults (Claude Code `OTEL_*`/`CLAUDE_CODE_OTEL_*` variables, Codex dotted `[otel]` keys such as `tool_result.max_bytes=8192`), a rerun keeps it unless content is reset, `key=` restores the default, and endpoints, exporters, headers, the helper and raw API bodies are refused with `usage_invalid_flags`) pointed at Bronto with a 30-day ingestion-only API key named `bronto-otel-<agent>-<host>`. When the agent sends telemetry to another vendor now (its settings or the shell), replacing that is asked separately in a terminal, and with `--yes` or no terminal setup refuses with `usage_confirmation_required` unless `--force` is given; show the user the plan and suggest a collector sending to both before passing `--force`. Administrator-managed settings and collectors are never changed, `--force` included. A destination in a file that takes precedence over the one setup writes (Claude Code's `.claude/settings.local.json`) and isn't Bronto or the configured `ingest_url` makes setup refuse with `config_conflict`, `--force` included: remove it there first. `--trial` (30 days; `--trial=12h`, `--trial=5m`, up to `90d`, always with `=`) makes it temporary: the first headers-helper run after the end restores the agent's earlier telemetry settings, deletes the key and sends nothing; `setup remove` ends a trial now and restores the earlier settings; rerunning with `--trial` extends it (with a new key if the current one would expire first) and without makes it permanent; ending one puts back only settings that still have the trial's values; a trial over a setup that already reads its key through the helper is refused (`usage_invalid_flags`): `setup remove` first; trial state that can't be read makes the headers helper fail rather than hand out the key; `setup status` reports `trial_ends`; Codex before 0.170 refuses `--trial`. Claude Code settings also get per-signal endpoints, so a shell `OTEL_EXPORTER_OTLP_<SIGNAL>_ENDPOINT` can't divert a signal, and `OTEL_METRICS_INCLUDE_REPOSITORY=true` (repository identity on metrics and events; a hand-set `false` is kept). The key is kept in the OS keychain (or the owner-only credentials file where there is none), and the agent's settings get a headers helper that runs the hidden `bronto setup headers <agent>`: `otelHeadersHelper` in `~/.claude/settings.json`, `[otel].headers_helper` in `$CODEX_HOME/config.toml` for Codex 0.170 and later (from `codex --version`). For an older Codex, or when its version can't be read, the key is in `config.toml`, made readable by the owner only. It needs a signed-in profile because it creates that key; `--dry-run` doesn't. Rerunning it reuses a valid key and replaces an expired one; `--rotate-key` replaces a valid one too (the old key is left to expire, never revoked; with a headers helper only the keychain changes). `setup remove` also deletes the keychain entry, even when the settings are already gone. Cursor has no OpenTelemetry settings, so it gets MCP only. `bronto setup verify <agent>` (setup prints it as the next step) sends one OTLP test record with the agent's own settings and key (running its headers helper), waits up to `--wait` until it is searchable, and reports the collection/dataset it landed in (logs only; it expects the `x-bronto-collection` header's collection, which overrides `service.namespace`; Codex logs land in a dataset named after the Codex client, e.g. `codex_cli_rs`); it fails with `auth_invalid_key`, `telemetry_not_configured`, `telemetry_helper_failed`, `telemetry_send_failed`, `telemetry_not_received` or `telemetry_misrouted` at the broken step; it always sends, so it refuses `--dry-run` (`usage_invalid_flags`). `bronto setup status [agent]` shows each agent's MCP connection and where its telemetry goes, from the settings that take effect (managed, then local over user, ignoring a Claude Code project file, then the shell; switched-off exporting reports `off`) (`bronto`, `other`, `collector`, `managed`, `off`, `unsupported`). `bronto setup remove <agent>` removes both (exporters for Bronto or the configured `ingest_url`) and leaves the key to expire. Confirmation works as for `bronto mcp` below.

`bronto mcp` adds only the Bronto MCP server to a coding agent: `claude-code`, `codex` or `cursor`. It needs no sign-in or API key; the agent signs in to the server itself with OAuth afterwards.

- `bronto mcp status [agent]`: whether each agent has the server and whether it matches the active profile. No agent scans this machine.
- `bronto mcp print <agent>`: the command or config entry to add by hand. Changes nothing.
- `bronto mcp add <agent>` / `bronto mcp remove <agent>`: show the change plan, then ask. `--dry-run` shows the plan only. Without a terminal they return `usage_confirmation_required` (exit 2): show the complete plan to the user and get their approval before rerunning with `--yes`. A dry-run plan never authorizes applying changes.

Claude Code changes go through `claude` when installed (not on Windows); everything else goes straight to the config file: `~/.claude.json` (or `$CLAUDE_CONFIG_DIR`), `$CODEX_HOME/config.toml` (default `~/.codex`), `~/.cursor/mcp.json`. The server is named after the MCP host (`bronto-eu`); for a non-Bronto host `--name` is required. Names take letters, digits, `-` and `_`. `mcp_url` / `BRONTO_MCP_URL` (user config or environment only) points at another server: https, or http for localhost.

After an applied add, tell the user how to sign in, as the CLI's note says: Claude Code `/mcp`, `codex mcp login <name>`, or Cursor Settings > MCP. With `--yes` the CLI never starts a sign-in itself; only a person answering the prompts in a terminal is offered the Codex sign-in.

## Plugins

An executable named `bronto-<name>` anywhere on `PATH` is invoked when `<name>` is the first argument — e.g. `bronto deploy` invokes a `bronto-deploy` executable found on PATH. <!-- skilldoc:ignore: illustrative plugin name, not a real subcommand -->
Discover installed plugins with `bronto plugins list`. Plugins do **not** inherit keychain-stored credentials — only environment variables are passed through. A plugin needing API access should call `bronto auth token` itself or require the caller to set `BRONTO_API_KEY` directly.
