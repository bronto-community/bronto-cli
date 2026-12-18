package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/query"
)

// resourceDesc describes one uniform Bronto management resource: the
// paths its list/get/create/update/delete verbs hit, and how to shape its
// list output. One table entry replaces what would otherwise be five
// hand-written, near-identical commands per resource (see the "Architecture
// note" in the plan: a descriptor registry + generic factory instead of
// codegen, with resourcespec_test.go as the spec-conformance tripwire).
type resourceDesc struct {
	Name     string // subcommand name, e.g. "monitors"
	Singular string // human name for messages, e.g. "monitor"; defaults from Name
	Base     string // list/collection path, e.g. "/monitors"

	IDBase       string // get/update/delete path prefix; defaults to Base
	CreatePath   string // create path; defaults to Base
	UpdateMethod string // "PATCH" (default) or "PUT"

	ListRowKeys []string // payload keys to try for the list rows array; nil = auto

	// ListLimit is the largest page the list endpoint serves, sent as
	// ?limit= because its default page is smaller. The endpoints that take
	// a limit have no cursor or offset, so a full page means rows may be
	// missing: list warns, and name resolution says so on a miss.
	ListLimit int
	// CollectionFilter adds `list --collection <name>`, which keeps only
	// rows whose "collection" equals one of the names (client-side: the
	// list endpoint takes no such parameter).
	CollectionFilter bool
	Columns          []string // table/csv columns; nil = auto via bronto.EventColumns

	// ListTransform, if set, enriches list rows for the human formats
	// (table/csv) only — e.g. deriving a readable last_activity column.
	// json/jsonl keep the API payload untouched. The format lets a
	// transform render human-relative values for table but absolute
	// machine-friendly ones for csv.
	ListTransform func(rows []map[string]any, format output.Format) []map[string]any

	NoCreate bool
	NoUpdate bool
	NoDelete bool
	NoGet    bool

	// Export adds the export verb: GET IDBase/{id}/export writes the
	// resource as Terraform or OpenTofu. ExportDeps adds its
	// --include-dependencies flag, for the endpoints that take
	// include_dependencies.
	Export     bool
	ExportDeps bool

	// Cascade adds delete's --cascade flag for the endpoints whose DELETE
	// takes a cascade query parameter. The text says what the flag also
	// deletes, e.g. "the monitor's metric definition"; empty
	// means the endpoint has no such parameter. resourcespec_test.go keeps
	// it in step with api/openapi.yaml.
	Cascade string

	// AttachTo nests this resource's command under a parent command name
	// instead of the root (e.g. templates/downtimes under monitors).
	AttachTo string

	// NameKeys are the list-row fields resolveResourceRef matches a
	// non-UUID reference against (default: ["name"]; users use email).
	NameKeys []string
	// IDKey is the list-row field carrying the resource id when it is not
	// plain "id" (e.g. groups' group_id, datasets' log_id).
	IDKey string

	// UpdateRequires are body fields update refuses to send without. For
	// full-replacement PUTs where the API blanks an omitted field or fails
	// with a 500 instead of a 400 (roles), this catches it client-side.
	// UpdateRequiresHint tells the user how to build a complete body.
	UpdateRequires     []string
	UpdateRequiresHint string

	// CreateFields and UpdateFields are the key=value pairs the generated
	// create/update Example passes with -f, for resources whose request
	// body needs more than a name. nil means name=<name>.
	// resourceexample_test.go checks they cover the spec's required fields.
	CreateFields []string
	UpdateFields []string

	// SecretKeys are list-row fields holding key material that must be
	// masked in EVERY output format by default (json/jsonl are the piped/CI
	// default, so verbatim keys land in build logs). When set, `list` gains
	// a --reveal flag to opt back into full values.
	SecretKeys []string

	// CreateNotice is printed on stderr (unless --quiet) after a
	// successful create: api-keys warns that the response is the only
	// time the full key is shown.
	CreateNotice string

	// CheckBody, if set, validates a create ("create") or update
	// ("update") body before any request is made, for request shapes the
	// API rejects unhelpfully or accepts and silently ignores. obj is nil
	// when the body isn't a JSON object.
	CheckBody func(verb string, obj map[string]any) error
	// Long is the resource command's help text, for resources that need
	// more than the generated Short (e.g. an endpoint missing from the
	// spec, or no update verb and what to do instead).
	Long string
	// CreateExample replaces the create Example generated from
	// CreateFields, for bodies too nested to write as -f flags.
	CreateExample string
}

func (d resourceDesc) nameKeys() []string {
	if len(d.NameKeys) > 0 {
		return d.NameKeys
	}
	return []string{"name"}
}

func (d resourceDesc) rowID(row map[string]any) string {
	if d.IDKey != "" {
		if v, _ := row[d.IDKey].(string); v != "" {
			return v
		}
	}
	v, _ := row["id"].(string)
	return v
}

// display is the human command path used in examples: "monitors templates"
// for attached resources, plain Name otherwise.
func (d resourceDesc) display() string {
	if d.AttachTo != "" {
		return d.AttachTo + " " + d.Name
	}
	return d.Name
}

// listPath is the GET path for the full list: Base, plus ?limit= when
// the endpoint pages (see ListLimit).
func (d resourceDesc) listPath() string {
	if d.ListLimit > 0 {
		return fmt.Sprintf("%s?limit=%d", d.Base, d.ListLimit)
	}
	return d.Base
}

// listTruncated reports whether a list came back as a full page of an
// endpoint that cannot page further, so rows beyond it may exist.
func (d resourceDesc) listTruncated(rows []map[string]any) bool {
	return d.ListLimit > 0 && len(rows) >= d.ListLimit
}

func (d resourceDesc) idBase() string {
	if d.IDBase != "" {
		return d.IDBase
	}
	return d.Base
}

func (d resourceDesc) createPath() string {
	if d.CreatePath != "" {
		return d.CreatePath
	}
	return d.Base
}

func (d resourceDesc) updateMethod() string {
	if d.UpdateMethod != "" {
		return d.UpdateMethod
	}
	return http.MethodPatch
}

func (d resourceDesc) singular() string {
	if d.Singular != "" {
		return d.Singular
	}
	return strings.TrimSuffix(d.Name, "s")
}

// aSingular is singular() with its indefinite article, for help text
// ("a monitor", "an API key"). "u" is left out on purpose: "a user".
func (d resourceDesc) aSingular() string {
	s := d.singular()
	if strings.ContainsRune("aeioAEIO", rune(s[0])) {
		return "an " + s
	}
	return "a " + s
}

// plural is the human plural for help text ("API keys", "saved searches",
// "monitor templates"), built from singular() rather than the command name.
func (d resourceDesc) plural() string {
	s := d.singular()
	if strings.HasSuffix(s, "s") || strings.HasSuffix(s, "ch") || strings.HasSuffix(s, "sh") {
		return s + "es"
	}
	return s + "s"
}

// resourceRegistry is the single source of truth for every uniform Bronto
// management resource. resourcespec_test.go asserts each entry's Base,
// CreatePath, and IDBase correspond to real api/openapi.yaml paths (modulo
// the documented exceptions there). Tags are not here: the API models
// them as base-path POST/PUT/DELETE plus /tags/search, which the factory
// can't express, so `bronto tags` is hand-written (tagscmd.go).
var resourceRegistry = []resourceDesc{
	{Name: "monitors", Base: "/monitors", UpdateMethod: http.MethodPut, Export: true, ExportDeps: true,
		Cascade:      "the monitor's metric definition",
		CreateFields: monitorExampleFields, UpdateFields: monitorExampleFields,
		Columns: []string{"name", "window", "threshold", "created", "id"}},
	// No widget count column: list rows carry an empty widget_ids even
	// when get shows attached widgets (live-verified 2026-10-15), so the
	// count always read 0. PATCH takes one of name or layout (spec oneOf;
	// live it ignores a description, 400s without either, and answers
	// both with "400: More than one schema valid"), so checkDashboardBody
	// refuses those client-side, plus a create carrying widget_ids, which
	// the API silently drops (live-verified 2026-10-21).
	// The export verb is hand-written (newDashboardExportCmd): it writes
	// an apply manifest by default and calls the export endpoint for
	// --format terraform|opentofu.
	{Name: "dashboards", Base: "/dashboards", CheckBody: checkDashboardBody, Export: true,
		Cascade: "the dashboard's widgets, including nested container widgets",
		Columns: []string{"name", "description", "created", "id"}},
	// updateWidget is PUT (204, no body) and a full replacement: the API
	// rejects a create or update without both `name` and `type` (live-
	// verified 2026-10-01). PATCH /widgets/{id} exists but takes exactly
	// one of name/aux/layout per call, so it can't back a general update.
	// metric_ids/widget_ids/aux go through -f as JSON literals or
	// --input body.json (parseFieldArgs JSON-decodes -f values).
	{Name: "widgets", Base: "/widgets", UpdateMethod: http.MethodPut,
		CreateFields: []string{"name=<name>", "type=<type>"},
		UpdateFields: []string{"name=<name>", "type=<type>"},
		Columns:      []string{"name", "type", "description", "id"}},
	// Live (2026-10-15) create and update both refuse a body without
	// name, log_ids and search_details (a 500 without log_ids), so the
	// examples pass all three.
	{Name: "saved-searches", Base: "/saved-searches", Singular: "saved search",
		CreateFields: savedSearchExampleFields, UpdateFields: savedSearchExampleFields,
		Columns: []string{"name", "description", "created", "id"}},
	// The vendored spec has no GET /parsers/{parser_id}: only patch and
	// delete are documented for a single parser. The create fields are the
	// ones the live API names in its 400s (log_id, then a description of 8+
	// characters).
	{Name: "parsers", Base: "/parsers", NoGet: true,
		CreateFields: []string{"name=<name>", "log_id=<dataset-id>", "type=GROK",
			"pattern=<pattern>", "description=<description>"},
		Columns: []string{"name", "description", "type", "enabled", "created", "id"}},
	{Name: "api-keys", Base: "/api-keys", Singular: "API key", NoGet: true,
		// Key material is masked in every format by default (SecretKeys);
		// --reveal opts back in. Full keys were rendering into terminals,
		// scrollback, and — via the json/jsonl piped default — build logs.
		SecretKeys: []string{"api_key", "key"},
		// List rows carry only the key's public id part: create's
		// response is the one place the full <id>.<secret> key appears.
		CreateNotice: "Store this API key now: its secret part is shown only once, at creation.",
		CreateFields: []string{"name=<name>", `roles=["IngestionApi"]`},
		CheckBody:    checkAPIKeyBody,
		Columns:      []string{"name", "api_key", "created", "id"}},
	{Name: "datasets", Base: "/logs", CreatePath: "/datasets", UpdateMethod: http.MethodPut,
		IDKey:        "log_id",
		CreateFields: []string{"collection=<collection>", "dataset=<dataset>"},
		// PUT /logs/{id} is undocumented; live (2026-10-15) it renames with
		// collection and dataset and answers 400 or 500 without both.
		UpdateFields:   []string{"collection=<collection>", "dataset=<dataset>"},
		UpdateRequires: []string{"collection", "dataset"},
		UpdateRequiresHint: "Pass both: -f collection=<collection> -f dataset=<dataset> " +
			"(the current values for whichever you keep).",
		// The raw /logs rows are unreadable as a table (duplicate name
		// fields, a metadata blob with epoch floats); curate the human
		// view and derive LAST_ACTIVITY from metadata.last_heartbeat_at.
		Columns:          []string{"collection", "dataset", "last_activity", "log_id"},
		ListTransform:    datasetListRows,
		CollectionFilter: true},
	// Read-only catalogs: list is the only verb the API documents.
	{Name: "collections", Base: "/collections", Singular: "collection",
		NoCreate: true, NoUpdate: true, NoDelete: true, NoGet: true,
		// The API returns {collection: [datasets…]} maps; untransformed,
		// the table renderer turned collection names into column headers.
		Columns:       []string{"collection", "datasets", "names"},
		ListTransform: collectionListRows},
	{Name: "log-views", Base: "/logs/views", Singular: "log view",
		NoCreate: true, NoUpdate: true, NoDelete: true, NoGet: true,
		// Rows carry only components + this_template_tags; derive the
		// human columns from them.
		Columns:       []string{"log_type", "components_count"},
		ListTransform: logViewListRows},
	{Name: "limits", Base: "/limits", Singular: "limit",
		// Limits have no "name"; they're identified by category (also used by
		// resolveResourceRef and shell completion).
		NameKeys:     []string{"category"},
		CreateFields: limitExampleFields, UpdateFields: limitExampleFields,
		Columns: []string{"category", "description", "value", "unit", "created", "id"}},
	// The list defaults to 50 keys and serves at most 100 (live: limit=101
	// answers 400), with no cursor; the rows key is encryption_keys, though
	// the spec says keys.
	{Name: "encryption-keys", Base: "/encryption-keys", Singular: "encryption key",
		ListLimit:    100,
		CreateFields: []string{"name=<name>", "provider=AWS_KMS", `aws_kms={"alias_arn":"<alias-arn>"}`}},
	// Update is a full-body PUT for these three; forward-configs has no
	// per-ID GET in the spec.
	{Name: "forward-configs", Base: "/forward-configs", Singular: "forward config",
		UpdateMethod: http.MethodPut, NoGet: true,
		CreateFields: forwardConfigExampleFields, UpdateFields: forwardConfigExampleFields},
	{Name: "webhooks", Base: "/integrations/webhooks", Singular: "webhook",
		UpdateMethod: http.MethodPut, Export: true,
		CreateFields: []string{"name=<name>", "url=<url>"},
		UpdateFields: []string{"name=<name>", "url=<url>"}},
	{Name: "slack", Base: "/integrations/slack", Singular: "Slack integration",
		UpdateMethod: http.MethodPut, Export: true,
		CreateFields: slackExampleFields, UpdateFields: slackExampleFields},
	// The Slack workspaces the Bronto app is connected to: a slack
	// integration's workspace_id. They are connected in the web UI (an
	// OAuth flow), so the API only lists and deletes them; deleting one
	// does not uninstall the app from Slack.
	{Name: "workspaces", AttachTo: "slack", Base: "/integrations/slack/workspaces",
		Singular: "Slack workspace", NoGet: true, NoCreate: true, NoUpdate: true,
		Long: "Lists and removes the Slack workspaces connected to Bronto. Connect one in the web UI;\n" +
			"deleting one here does not uninstall the Bronto app from Slack."},
	// Integrations that send alerts to a provider (AWS DevOps Agent,
	// PagerDuty, JSM, Rootly). The secret is write-only: reads carry
	// has_secret instead, and an update without one keeps the stored secret.
	{Name: "providers", Base: "/integrations/providers", Singular: "provider integration",
		UpdateMethod: http.MethodPut, Export: true,
		CreateFields: []string{"provider=aws-devops-agent", "url=<url>", "secret=<secret>", "auth_type=hmac"},
		UpdateFields: []string{"url=<url>", "auth_type=hmac"},
		Columns:      []string{"name", "provider", "url", "auth_type", "has_secret", "id"}},
	{Name: "templates", AttachTo: "monitors", Base: "/monitors/templates",
		Singular: "monitor template", UpdateMethod: http.MethodPut,
		// Only create requires this_template_tags (an object there, an
		// array on update), so update leaves it out. Create types threshold
		// as a string (live: a number fails with "input don't match type
		// STRING"); update types it as a number.
		CreateFields: append(templateExampleFields("threshold=\"1000\""), "this_template_tags=<json>"),
		UpdateFields: templateExampleFields("threshold=1000"),
		Columns:      []string{"name", "description", "monitor_type", "window", "threshold", "id"}},
	// Bronto's shared template catalogs: read-only, not in the spec,
	// live-verified 2026-10-21 (EU). GET /dashboards/templates lists 30
	// full templates under "templates" and /widgets/templates 345 under
	// "widgets"; GET /{id} works for both. dashboards templates also has
	// a hand-written show, and dashboards create --template instantiates
	// one (dashtemplates.go).
	{Name: "templates", AttachTo: "dashboards", Base: "/dashboards/templates",
		Singular: "dashboard template", NoCreate: true, NoUpdate: true, NoDelete: true,
		ListRowKeys: []string{"templates"}, ListTransform: templateListRows,
		Columns: []string{"name", "parameters", "widgets", "id"}},
	{Name: "templates", AttachTo: "widgets", Base: "/widgets/templates",
		Singular: "widget template", NoCreate: true, NoUpdate: true, NoDelete: true,
		ListRowKeys: []string{"widgets"}, ListTransform: templateListRows,
		Columns: []string{"name", "type", "parameters", "id"}},
	// Create and update need one of the spec's oneOf variants: name,
	// description, from (monitor ids) and a static_time_range or
	// dynamic_time_range. Live rows carry downtime_id, though the spec's
	// Downtime schema says id (2026-10-15).
	{Name: "downtimes", AttachTo: "monitors", Base: "/monitors/downtimes",
		Singular: "downtime", UpdateMethod: http.MethodPut, NoGet: true,
		IDKey:        "downtime_id",
		CreateFields: downtimeExampleFields, UpdateFields: downtimeExampleFields},
	{Name: "users", Base: "/users", Singular: "user", Export: true,
		Columns:       []string{"email", "first_name", "last_name", "status", "last_login", "id"},
		NameKeys:      []string{"email"},
		ListTransform: userListRows,
		CreateFields:  []string{"email=<email>", "first_name=<first-name>", "last_name=<last-name>", `roles=["ReadOnly"]`},
		UpdateFields:  []string{`roles=["Standard"]`}},
	// updateGroup is a PATCH that replaces the group: live (2026-10-15)
	// an omitted name or description is blanked, so update requires both.
	{Name: "groups", Base: "/groups", Singular: "group", Export: true,
		UpdateFields:   []string{"name=<name>", "description=<description>"},
		UpdateRequires: []string{"name", "description"},
		UpdateRequiresHint: "Pass both: -f name=<name> -f description=<description> " +
			"(the current value for whichever you keep, see 'bronto groups get'). An omitted field is cleared.",
		Columns: []string{"name", "description", "created_at", "group_id"}, IDKey: "group_id"},
	// System roles have readable, non-UUID ids ("Admin", "ReadOnly"), so a
	// role resolves by display_name or by its exact role_id. updateRole is a
	// full-replacement PUT answering with the updated Role. Live (2026-10-02)
	// it blanks an omitted display_name and 500s without permissions.
	{Name: "roles", Base: "/roles", Singular: "role", UpdateMethod: http.MethodPut,
		IDKey: "role_id", NameKeys: []string{"display_name"},
		UpdateRequires: []string{"display_name", "permissions"},
		CreateFields:   roleExampleFields, UpdateFields: roleExampleFields,
		// Not "start from roles get": reads return permission objects, and
		// live every role reads back with the full catalog, so round-
		// tripping a get could grant every permission.
		UpdateRequiresHint: "Pass the complete role: -f display_name=<name> -f 'permissions=[\"logs_read\",…]' " +
			"with exactly the permission names to grant (see 'bronto permissions list'). Omitted fields are cleared.",
		Columns: []string{"display_name", "role_type", "is_system_role", "description", "role_id"}},
	// GET /permissions is the catalog of permission names a role can grant,
	// grouped by resource. The human formats flatten it to one row per
	// permission; json keeps the grouped payload.
	{Name: "permissions", Base: "/permissions", Singular: "permission",
		NoCreate: true, NoUpdate: true, NoDelete: true, NoGet: true,
		ListRowKeys: []string{"resources"}, ListTransform: permissionListRows,
		Columns: []string{"group", "name", "type", "display_name"}},
	// Metric metadata is read-only: metrics are created by ingestion.
	{Name: "metrics", Base: "/metrics", Singular: "metric",
		NoCreate: true, NoUpdate: true, NoDelete: true,
		IDKey: "metric_id", NameKeys: []string{"metric_name"},
		Columns: []string{"metric_name", "type", "unit", "description", "metric_id"}},
	// Metric definitions are the saved queries widgets plot (a widget's
	// metric_ids). /metrics/definitions is not in the vendored spec, nor
	// upstream. Live-verified 2026-10-21 (EU): list, get, create and
	// delete work; there is no update (PUT and PATCH on /{id} and on the
	// collection, and POST /{id}, all answer 405, and a POST with an id in
	// the body creates a new definition); names are not unique; a GET of
	// a missing id answers 404 (it was 500 until re-verified 2026-12-15),
	// while DELETE of one answers 204. Deleting a widget leaves its
	// definitions in place.
	// from: [log_id] and from_expr returned identical data over established
	// datasets; the zeros #195 saw come from Bronto caching a saved query
	// by its content (see printTimeseries' zero warning).
	{Name: "definitions", AttachTo: "metrics", Base: "/metrics/definitions",
		Singular: "metric definition", NoUpdate: true,
		ListRowKeys: []string{"definitions"}, ListTransform: definitionListRows,
		Columns:       []string{"name", "description", "queries", "formulas", "created", "id"},
		Long:          definitionsLong,
		CreateExample: definitionCreateExample,
		CheckBody:     checkDefinitionBody},
	// exports has no update verb; its create is hand-written (exports.go) to
	// support the convenience flags / --wait / --download workflow and
	// replaces the generic factory create (see newResourceCmd's extras
	// override rule).
	{Name: "exports", Singular: "export", Base: "/exports", NoUpdate: true, IDKey: "export_id"},
}

// Example -f fields shared by a resource's create and update. Values in
// <angle brackets> are placeholders; <json> stands for a structured value
// (see the API reference for its shape) or use --input body.json.
var (
	monitorExampleFields = []string{"name=<name>", "window=Last 20 minutes", "threshold=1000",
		"comparison_operator=ABOVE", "queries=<json>", "actions=<json>"}
	limitExampleFields = []string{"category=INGESTION_LIMITS", "target=TEAM", "scope=<json>",
		"time_window=PER_MONTH", "unit=BYTES", "value=<bytes>"}
	forwardConfigExampleFields = []string{"name=<name>", "all_logs=true", "compression=GZIP",
		`destination={"destination_type":"S3","bucket":"<bucket>"}`}
	slackExampleFields       = []string{"name=<name>", "workspace_id=<workspace-id>", `channels=["<channel>"]`}
	roleExampleFields        = []string{"display_name=<name>", `permissions=["logs_read"]`}
	savedSearchExampleFields = []string{"name=<name>", `log_ids=["<dataset-id>"]`,
		`search_details={"from":"<dataset-id>","where":"","time_range":"Last 15 minutes"}`}
	downtimeExampleFields = []string{"name=<name>", "description=<description>", `from=["<monitor-id>"]`,
		`static_time_range={"from":<start-ms>,"to":<end-ms>}`}
)

// templateExampleFields are a monitor template's create/update fields
// around threshold, whose JSON type differs between the two.
func templateExampleFields(threshold string) []string {
	return []string{"name=<name>", "window=Last 20 minutes", threshold,
		"comparison_operator=ABOVE", "metric=<json>"}
}

// exampleFieldArgs renders fields as -f arguments for an Example line,
// single-quoting values the shell would split or expand (and <json>
// placeholders, whose replacement will need it), continuing
// onto a new line after every third field.
func exampleFieldArgs(fields []string) string {
	if fields == nil {
		fields = []string{"name=<name>"}
	}
	var b strings.Builder
	for i, f := range fields {
		if i > 0 && i%3 == 0 {
			b.WriteString(" \\\n     ")
		}
		if strings.ContainsAny(f, " \"[]{}") || strings.Contains(f, "<json>") {
			f = "'" + f + "'"
		}
		b.WriteString(" -f " + f)
	}
	return b.String()
}

// doJSONRequest issues an authenticated request against the resolved base
// URL and decodes a JSON response body (nil for empty bodies, e.g. 204).
// Non-2xx responses become a typed *clierr.Error via api.ErrorFromStatus.
// Shared by every generic resource verb and by the monitors extras
// (events/mute).
func doJSONRequest(ctx context.Context, app *App, method, path string, body []byte) (any, error) {
	if app.DryRun && method != http.MethodGet && method != http.MethodHead {
		return dryRunPlan(method, path, body), nil
	}
	raw, err := doRequest(ctx, app, method, path, body)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var doc any
	if err := bronto.DecodeJSON(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// doRequest is doJSONRequest without the dry-run plan and the JSON
// decoding: it returns the response body as sent, for the endpoints that
// answer text (export).
func doRequest(ctx context.Context, app *App, method, path string, body []byte) ([]byte, error) {
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, app.Config.BaseURL()+path, reqBody)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.Do(app.HTTPClient, req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// dryRunPlan is what doJSONRequest returns for a mutating call under
// --dry-run: the request that WOULD have been sent, with secrets shown as
// "REDACTED", since a plan ends up in terminals and CI logs. The body is
// decoded and masked by member name (api.RedactJSON, the --debug trace's
// rule), so a secret is hidden whatever its JSON type or the spelling of
// its name on the wire; so are secret-looking query values in the path.
// body itself is only read: the bytes a real run sends are these. Commands
// print the plan through the normal output engine, so -o json yields a
// stable, machine-checkable plan document.
func dryRunPlan(method, path string, body []byte) map[string]any {
	if p, q, ok := strings.Cut(path, "?"); ok {
		path = p + "?" + api.RedactQuery(q)
	}
	plan := map[string]any{"dry_run": true, "method": method, "path": path}
	if len(body) > 0 {
		var decoded any
		if err := bronto.DecodeJSON(body, &decoded); err == nil {
			plan["body"] = api.RedactJSON(decoded, false)
		} else { // not JSON (bronto api --content-type): mask what looks like it
			plan["body"] = api.RedactBody(string(body), false)
		}
	}
	return plan
}

// isDryRunPlan reports whether payload came from dryRunPlan — for commands
// whose success path prints a side-effect message ("Deleted X.") that
// would be a lie under --dry-run.
func isDryRunPlan(payload any) bool {
	m, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	v, _ := m["dry_run"].(bool)
	return v
}

// printDryRunPlan prints a --dry-run plan on stdout through the normal
// output engine, exactly as create/update do: verbs whose real success
// path is a stderr confirmation ("Deleted X.") still answer a dry run with
// the machine-readable request they would have sent, resolved ids included.
func printDryRunPlan(app *App, plan any) error {
	p, err := app.Printer(false)
	if err != nil {
		return err
	}
	return p.PrintJSON(plan)
}

// resourceRequestBody resolves the create/update request body from exactly
// one of --input (file or "-" for stdin) or -f k=v fields.
func resourceRequestBody(cmd *cobra.Command, input string, fields []string) ([]byte, error) {
	switch {
	case input != "" && len(fields) > 0:
		return nil, clierr.New("usage_conflicting_flags", "--input and --field are mutually exclusive")
	case input == "" && len(fields) == 0:
		return nil, clierr.New("usage_missing_body", "provide --input <file|-> or at least one -f key=value").
			WithHint("Example: --input body.json, or -f name=x -f limit=10")
	case input != "":
		body, err := readBodyInput(cmd, input)
		if err != nil {
			return nil, err
		}
		if err := validateJSONBody(body, input); err != nil {
			return nil, err
		}
		return body, nil
	default:
		obj, err := parseFieldArgs(fields)
		if err != nil {
			return nil, err
		}
		return json.Marshal(obj)
	}
}

// toRows converts a JSON array (as decoded into []any) into row maps,
// wrapping non-object elements so callers always get map[string]any rows.
func toRows(arr []any) []map[string]any {
	rows := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			rows = append(rows, m)
		} else {
			rows = append(rows, map[string]any{"value": item})
		}
	}
	return rows
}

// rowsFromPayload extracts a table-friendly []map[string]any view from an
// arbitrary decoded JSON payload, trying in order: each of keys as a
// top-level array-valued field; the payload itself if it's already a JSON
// array; the object's sole array-valued field if it has exactly one; and
// finally wrapping the payload (or a scalar) as a single row.
func rowsFromPayload(payload any, keys ...string) []map[string]any {
	if obj, ok := payload.(map[string]any); ok {
		for _, k := range keys {
			if arr, ok := obj[k].([]any); ok {
				return toRows(arr)
			}
		}
	}
	if arr, ok := payload.([]any); ok {
		return toRows(arr)
	}
	if obj, ok := payload.(map[string]any); ok {
		var onlyKey string
		count := 0
		for k, v := range obj {
			if _, ok := v.([]any); ok {
				onlyKey = k
				count++
			}
		}
		if count == 1 {
			return toRows(obj[onlyKey].([]any))
		}
		return []map[string]any{obj}
	}
	return []map[string]any{{"value": payload}}
}

// columnsFor resolves the table/csv columns for a resource's list output:
// the descriptor's explicit Columns if set, else an auto-derived set capped
// at 8 (bronto.EventColumns already prioritizes @time/@status/@raw and then
// sorts the rest, which reads fine for arbitrary resource rows too).
func columnsFor(desc resourceDesc, rows []map[string]any) []string {
	if desc.Columns != nil {
		return desc.Columns
	}
	return bronto.EventColumns(rows, 8)
}

// errAborted signals a user declined a destructive-action confirmation
// prompt; RunE handlers translate it into a clean exit-0 "Aborted." message.
var errAborted = errors.New("aborted")

// confirmDestructive implements the delete-confirmation contract shared by
// every resource's delete command:
//   - --yes: always proceeds, no prompt.
//   - stdout and stdin are both TTYs: prompt on stderr, proceed only on a
//     bare y/Y response, otherwise errAborted.
//   - non-TTY without --yes: refuses with usage_confirmation_required
//     (exit 2) — prompting on a non-interactive stream would hang forever.
func confirmDestructive(cmd *cobra.Command, app *App, prompt string, yes bool) error {
	if yes {
		return nil
	}
	if !stdoutIsTTY() || !stdinIsTTY() {
		return clierr.New("usage_confirmation_required",
			"refusing a destructive action without confirmation on a non-interactive session").
			WithHint("Pass --yes to proceed non-interactively.")
	}
	_, _ = fmt.Fprintf(app.Stderr, "%s [y/N]: ", prompt)
	line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	line = strings.TrimSpace(line)
	if line != "y" && line != "Y" {
		return errAborted
	}
	return nil
}

// newResourceCmd builds the "<name>" command with generic list/get/create/
// update/delete subcommands driven by desc. extras are hand-written
// subcommands (e.g. monitors' events/mute) to attach alongside the
// generated ones; an extra whose first Use word matches a generated verb
// (e.g. a hand-written "create" for exports, Task 4) REPLACES it instead of
// being added twice.
func newResourceCmd(desc resourceDesc, extras ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{
		Use:   desc.Name,
		Short: fmt.Sprintf("Manage %s", desc.plural()),
		Long:  desc.Long,
	}

	replaced := map[string]bool{}
	for _, e := range extras {
		replaced[firstWord(e.Use)] = true
	}

	type verb struct {
		name     string
		disabled bool
		build    func() *cobra.Command
	}
	verbs := []verb{
		{"list", false, func() *cobra.Command { return newResourceListCmd(desc) }},
		{"get", desc.NoGet, func() *cobra.Command { return newResourceGetCmd(desc) }},
		{"create", desc.NoCreate, func() *cobra.Command { return newResourceCreateCmd(desc) }},
		{"update", desc.NoUpdate, func() *cobra.Command { return newResourceUpdateCmd(desc) }},
		{"delete", desc.NoDelete, func() *cobra.Command { return newResourceDeleteCmd(desc) }},
		{"export", !desc.Export, func() *cobra.Command { return newResourceExportCmd(desc) }},
	}
	for _, v := range verbs {
		if v.disabled || replaced[v.name] {
			continue
		}
		cmd.AddCommand(v.build())
	}
	for _, e := range extras {
		cmd.AddCommand(e)
	}
	return cmd
}

// firstWord returns the leading whitespace-delimited token of a cobra Use
// string, e.g. "get <id>" -> "get".
func firstWord(use string) string {
	if i := strings.IndexAny(use, " \t"); i >= 0 {
		return use[:i]
	}
	return use
}

func newResourceListCmd(desc resourceDesc) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Short:   fmt.Sprintf("List %s", desc.plural()),
		Example: fmt.Sprintf("  bronto %s list", desc.display()),
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodGet, desc.listPath(), nil)
			if err != nil {
				return err
			}
			if rows := rowsFromPayload(payload, desc.ListRowKeys...); desc.listTruncated(rows) {
				app.Notef("Warning: the API returned its maximum of %d %s and cannot page further; any beyond them are not shown.\n",
					desc.ListLimit, desc.plural())
			}
			if desc.CollectionFilter {
				names, _ := cmd.Flags().GetStringSlice("collection")
				payload = filterByCollection(payload, desc, names)
			}
			return printResourceList(cmd, app, desc, payload)
		},
	}
	if desc.CollectionFilter {
		cmd.Flags().StringSlice("collection", nil, "only list items in this collection (comma-separated or repeated)")
		cmd.Example += "\n  bronto " + desc.display() + " list --collection prod"
	}
	if len(desc.SecretKeys) > 0 {
		cmd.Flags().Bool("reveal", false, "show full secret values instead of masking them")
	}
	return cmd
}

// filterByCollection keeps the rows of a list payload whose "collection"
// equals one of names. No names means no filtering.
func filterByCollection(payload any, desc resourceDesc, names []string) any {
	if len(names) == 0 {
		return payload
	}
	keep := make([]any, 0)
	for _, row := range rowsFromPayload(payload, desc.ListRowKeys...) {
		if c, _ := row["collection"].(string); slices.Contains(names, c) {
			keep = append(keep, row)
		}
	}
	return keep
}

// printResourceList prints a list payload of desc's kind the way
// "bronto <resource> list" does, so a filtered list from another endpoint
// (datasets monitors) renders like the resource's own list.
func printResourceList(cmd *cobra.Command, app *App, desc resourceDesc, payload any) error {
	rows := rowsFromPayload(payload, desc.ListRowKeys...)
	format, err := app.DetectFormat(false)
	if err != nil {
		return err
	}
	// Mask secret material in ALL formats (json/jsonl are the piped
	// default) unless the user explicitly asked to reveal it.
	if len(desc.SecretKeys) > 0 {
		if reveal, _ := cmd.Flags().GetBool("reveal"); !reveal {
			maskSecretRows(rows, desc.SecretKeys)
		}
	}
	switch {
	case format == output.FormatTable || format == output.FormatCSV:
		rows = humanListRows(desc, rows, format)
	case app.ListFieldsOnly:
		// json/jsonl stay raw, but `--fields ?` must list every name
		// --fields can select there: the raw keys plus the derived ones.
		rows = append(rows, humanListRows(desc, cloneRows(rows), output.FormatCSV)...)
	case len(app.FieldFilter) > 0:
		// A derived column (last_activity, created, ...) named in
		// --fields adds the derived values to json/jsonl rows, with csv's
		// machine-friendly absolute timestamps, instead of printing {}.
		human := humanListRows(desc, cloneRows(rows), output.FormatCSV)
		if needsDerivedFields(app.FieldFilter, rows, human) {
			rows = withDerivedFields(desc, rows)
		}
	}
	p, err := app.PrinterFor(format)
	if err != nil {
		return err
	}
	return p.PrintRows(columnsFor(desc, rows), rows)
}

// humanListRows applies the table/csv presentation passes for desc's list:
// the generic resourceListPolish, then the resource's ListTransform.
func humanListRows(desc resourceDesc, rows []map[string]any, format output.Format) []map[string]any {
	rows = resourceListPolish(rows, format)
	if desc.ListTransform != nil {
		rows = desc.ListTransform(rows, format)
	}
	return rows
}

// cloneRows shallow-copies each row so the presentation passes, which
// rewrite values in place, leave the raw rows untouched.
func cloneRows(rows []map[string]any) []map[string]any {
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = maps.Clone(r)
	}
	return out
}

// withDerivedFields adds the human view's derived keys to the raw rows
// without losing raw values: each raw row is transformed on its own, and
// every row it yields (permissions expand one group into one row per
// permission) is merged over a copy of that raw row. Raw keys keep their
// raw values; only keys the raw row lacks come from the human row.
func withDerivedFields(desc resourceDesc, rows []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, raw := range rows {
		human := humanListRows(desc, []map[string]any{maps.Clone(raw)}, output.FormatCSV)
		if len(human) == 0 {
			out = append(out, raw)
			continue
		}
		for _, h := range human {
			merged := maps.Clone(raw)
			for k, v := range h {
				if _, ok := merged[k]; !ok {
					merged[k] = v
				}
			}
			out = append(out, merged)
		}
	}
	return out
}

// needsDerivedFields reports whether some --fields name (or its top-level
// segment, for dotted paths) appears only in the human rows, never in the
// raw ones.
func needsDerivedFields(fields []string, raw, human []map[string]any) bool {
	has := func(rows []map[string]any, f string) bool {
		top, _, _ := strings.Cut(f, ".")
		for _, r := range rows {
			if _, ok := r[f]; ok {
				return true
			}
			if _, ok := r[top]; ok {
				return true
			}
		}
		return false
	}
	for _, f := range fields {
		if !has(raw, f) && has(human, f) {
			return true
		}
	}
	return false
}

// maskSecretRows masks the given secret-bearing keys in every row using the
// rune-safe maskSecret (short values reveal nothing). Applied before
// rendering in any format so key material never lands verbatim in json/
// jsonl output — the piped/CI default, i.e. build logs.
func maskSecretRows(rows []map[string]any, keys []string) {
	for _, row := range rows {
		for _, k := range keys {
			if s, ok := row[k].(string); ok && s != "" {
				row[k] = maskSecret(s)
			}
		}
	}
}

func newResourceGetCmd(desc resourceDesc) *cobra.Command {
	return &cobra.Command{
		Use:               "get <id>",
		Short:             fmt.Sprintf("Get %s by ID", desc.aSingular()),
		Example:           fmt.Sprintf("  bronto %s get <id>", desc.display()),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeResourceRef(desc),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			id, err := resolveResourceRef(cmd.Context(), app, desc, args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodGet, desc.idBase()+"/"+url.PathEscape(id), nil)
			if err != nil {
				return err
			}
			p, err := app.Printer(false)
			if err != nil {
				return err
			}
			return p.PrintJSON(payload)
		},
	}
}

func newResourceCreateCmd(desc resourceDesc) *cobra.Command {
	var fields []string
	var input string
	example := "  bronto " + desc.display() + " create" + exampleFieldArgs(desc.CreateFields) + "\n" +
		"  bronto " + desc.display() + " create --input body.json"
	if desc.CreateExample != "" {
		example = desc.CreateExample
	}
	cmd := &cobra.Command{
		Use:     "create",
		Short:   fmt.Sprintf("Create %s", desc.aSingular()),
		Example: example,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := resourceRequestBody(cmd, input, fields)
			if err != nil {
				return err
			}
			if err := checkBody(desc, "create", body); err != nil {
				return err
			}
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodPost, desc.createPath(), body)
			if err != nil {
				return err
			}
			p, err := app.Printer(false)
			if err != nil {
				return err
			}
			if err := p.PrintJSON(payload); err != nil {
				return err
			}
			if desc.CreateNotice != "" && !isDryRunPlan(payload) {
				app.Notef("%s\n", desc.CreateNotice)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&fields, "field", "f", nil, "request body field as key=value; values parse as JSON when possible (repeatable)")
	cmd.Flags().StringVar(&input, "input", "", "read the request body from a file, or - for stdin")
	return cmd
}

func newResourceUpdateCmd(desc resourceDesc) *cobra.Command {
	var fields []string
	var input string
	cmd := &cobra.Command{
		Use:   "update <id>",
		Short: fmt.Sprintf("Update %s", desc.aSingular()),
		Example: "  bronto " + desc.display() + " update <id>" + exampleFieldArgs(desc.UpdateFields) + "\n" +
			"  bronto " + desc.display() + " update <id> --input body.json",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeResourceRef(desc),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := resourceRequestBody(cmd, input, fields)
			if err != nil {
				return err
			}
			if err := checkUpdateRequires(desc, body); err != nil {
				return err
			}
			if err := checkBody(desc, "update", body); err != nil {
				return err
			}
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			id, err := resolveResourceRef(cmd.Context(), app, desc, args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, desc.updateMethod(), desc.idBase()+"/"+url.PathEscape(id), body)
			if err != nil {
				return err
			}
			// A 204 update (widgets, dashboards) has no body to print.
			// With -o json/jsonl or --jq, print the updated resource
			// instead; otherwise confirm on stderr like delete does,
			// rather than a bare "null" on stdout.
			if payload == nil {
				if wantsJSONResult(app) && !desc.NoGet {
					return printFetched(cmd.Context(), app, desc.idBase()+"/"+url.PathEscape(id))
				}
				app.Notef("Updated %s %s.\n", desc.singular(), args[0])
				return nil
			}
			p, err := app.Printer(false)
			if err != nil {
				return err
			}
			return p.PrintJSON(payload)
		},
	}
	cmd.Flags().StringArrayVarP(&fields, "field", "f", nil, "request body field as key=value; values parse as JSON when possible (repeatable)")
	cmd.Flags().StringVar(&input, "input", "", "read the request body from a file, or - for stdin")
	return cmd
}

// checkBody runs desc.CheckBody, if any, on a create/update body.
func checkBody(desc resourceDesc, verb string, body []byte) error {
	if desc.CheckBody == nil {
		return nil
	}
	var obj map[string]any
	_ = json.Unmarshal(body, &obj)
	return desc.CheckBody(verb, obj)
}

// apiKeyRoles are the system role ids an API key can carry. The vendored
// spec types an API key's roles loosely (no enum); these are the *Api ids
// in its system role list (grantAccess's roles pattern).
var apiKeyRoles = []string{"IngestionApi", "SearchApi", "AdminApi", "AgentReadOnlyApi"}

// checkAPIKeyBody refuses role names the API doesn't know: it accepts and
// echoes any name, and the key then lacks the role with nothing pointing
// at the typo (#263). A UUID passes, as the id of a custom role.
func checkAPIKeyBody(_ string, obj map[string]any) error {
	roles, _ := obj["roles"].([]any) // any other shape: let the API report it
	for _, r := range roles {
		role, ok := r.(string)
		if !ok || slices.Contains(apiKeyRoles, role) || uuidRe.MatchString(role) {
			continue
		}
		hint := "Valid roles: " + strings.Join(apiKeyRoles, ", ") + `. Example: -f 'roles=["IngestionApi","SearchApi"]'`
		if s := query.Suggest(role, apiKeyRoles); s != "" {
			hint = fmt.Sprintf("Did you mean %q? %s", s, hint)
		}
		return clierr.New("usage_invalid_role", fmt.Sprintf("unknown API key role %q", role)).WithHint(hint)
	}
	return nil
}

// checkDashboardBody refuses dashboard bodies the API mishandles: create
// drops widget_ids without a word, and PATCH takes exactly one of name or
// layout per call (a oneOf; both fail with "More than one schema valid").
func checkDashboardBody(verb string, obj map[string]any) error {
	if obj == nil {
		return nil // not a JSON object: let the API report it
	}
	switch verb {
	case "create":
		if _, ok := obj["widget_ids"]; ok {
			return clierr.New("usage_unsupported_field",
				"dashboards create can't attach widgets: the API ignores widget_ids on create").
				WithHint("Create the dashboard without widget_ids, then run " +
					"'bronto dashboards attach-widgets <dashboard> --widget-ids <id>,<id>'.")
		}
	case "update":
		_, hasName := obj["name"]
		_, hasLayout := obj["layout"]
		switch {
		case hasName && hasLayout:
			return clierr.New("usage_conflicting_fields",
				"dashboards update takes either name or layout, not both: one call carries one of them").
				WithHint("Run two updates: one with -f name=<name>, one with -f layout=<json> or --input.")
		case !hasName && !hasLayout:
			return clierr.New("usage_missing_fields",
				"dashboards update needs name or layout (the API changes nothing else)").
				WithHint("Example: bronto dashboards update <dashboard> -f name=<name>")
		}
	}
	return nil
}

// wantsJSONResult reports whether the user asked for machine output
// explicitly (-o json/jsonl, or --jq): commands whose API call returns no
// body then print the resulting object instead of a stderr sentence.
func wantsJSONResult(app *App) bool {
	if app.JQ != nil {
		return true
	}
	f, err := output.ParseFormat(app.OutputFlag)
	return err == nil && (f == output.FormatJSON || f == output.FormatJSONL)
}

// printFetched GETs path and prints it through the output engine: the
// JSON result for verbs whose API call answers 204 (dashboards update,
// attach-widgets, remove-widget).
func printFetched(ctx context.Context, app *App, path string) error {
	payload, err := doJSONRequest(ctx, app, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	p, err := app.Printer(false)
	if err != nil {
		return err
	}
	return p.PrintJSON(payload)
}

// checkUpdateRequires rejects an update body missing a field in
// desc.UpdateRequires, before any request is made.
func checkUpdateRequires(desc resourceDesc, body []byte) error {
	if len(desc.UpdateRequires) == 0 {
		return nil
	}
	var obj map[string]any
	_ = json.Unmarshal(body, &obj)
	if obj == nil {
		return nil // not a JSON object: let the API report it
	}
	var missing []string
	for _, k := range desc.UpdateRequires {
		if _, ok := obj[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return clierr.New("usage_missing_fields",
		fmt.Sprintf("%s update replaces the whole %s: the body must include %s",
			desc.display(), desc.singular(), strings.Join(missing, ", "))).
		WithHint(desc.UpdateRequiresHint)
}

func newResourceDeleteCmd(desc resourceDesc) *cobra.Command {
	var yes, cascade bool
	cmd := &cobra.Command{
		Use:               "delete <id>",
		Short:             fmt.Sprintf("Delete %s", desc.aSingular()),
		Example:           fmt.Sprintf("  bronto %s delete <id> --yes", desc.display()),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeResourceRef(desc),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			// Resolve before confirming: a typo'd name fails as not-found
			// (exit 4) instead of prompting first, and the prompt can show
			// which id a name resolved to.
			id, err := resolveResourceRef(cmd.Context(), app, desc, args[0])
			if err != nil {
				return err
			}
			if !app.DryRun {
				prompt := fmt.Sprintf("Delete %s %s?", desc.singular(), args[0])
				if id != args[0] {
					prompt = fmt.Sprintf("Delete %s %s (%s)?", desc.singular(), args[0], id)
				}
				if cascade {
					prompt = strings.TrimSuffix(prompt, "?") + ", and also " + desc.Cascade + "?"
				}
				if err := confirmDestructive(cmd, app, prompt, yes); err != nil {
					if errors.Is(err, errAborted) {
						_, _ = fmt.Fprintln(app.Stderr, "Aborted.")
						return nil
					}
					return err
				}
			}
			path := desc.idBase() + "/" + url.PathEscape(id)
			if cascade {
				path += "?cascade=true"
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodDelete, path, nil)
			if err != nil {
				return err
			}
			if isDryRunPlan(payload) {
				if cascade {
					app.Notef("With --cascade this also deletes %s.\n", desc.Cascade)
				}
				return printDryRunPlan(app, payload)
			}
			if cascade {
				app.Notef("Deleted %s %s and %s.\n", desc.singular(), args[0], desc.Cascade)
				return nil
			}
			app.Notef("Deleted %s %s.\n", desc.singular(), args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the confirmation prompt")
	if desc.Cascade != "" {
		cmd.Flags().BoolVar(&cascade, "cascade", false, "also delete "+desc.Cascade)
	}
	return cmd
}

// --- Monitors extras: events/mute have no place in the uniform
// list/get/create/update/delete shape, so they're hand-written and attached
// alongside the generated monitors subcommands (see root.go).

func newMonitorEventsCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "events <id>",
		Short:             "List recent events for a monitor",
		Example:           "  bronto monitors events <id>",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeKindRef("monitors"),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			id, err := resolveKindRef(cmd.Context(), app, "monitors", args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodGet, "/monitors/"+url.PathEscape(id)+"/events", nil)
			if err != nil {
				return err
			}
			// The payload also carries groups_history: without the key,
			// rowsFromPayload saw two arrays and printed one row of blobs.
			rows := rowsFromPayload(payload, "monitor_events")
			p, rows, err := humanRows(app, rows, eventTimeRows)
			if err != nil {
				return err
			}
			return p.PrintRows(bronto.EventColumns(rows, 8), rows)
		},
	}
}

func newMonitorMuteCmd() *cobra.Command {
	var until int64
	var unmute bool
	cmd := &cobra.Command{
		Use:   "mute <id>",
		Short: "Mute or unmute a monitor",
		Example: "  bronto monitors mute <id>\n" +
			"  bronto monitors mute <id> --until <epoch-ms>\n" +
			"  bronto monitors mute <id> --unmute",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeKindRef("monitors"),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The live status endpoint takes mute_until: -1 mutes forever,
			// 0 unmutes, a future epoch-millis timestamp mutes until then.
			// Anything else would print "Muted" while unmuting or muting
			// into the past, so refuse it before any request.
			if err := checkMuteFlags(until, unmute, cmd.Flags().Changed("until"), time.Now()); err != nil {
				return err
			}
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			muteUntil := until
			if unmute {
				muteUntil = 0
			}
			body, err := json.Marshal(map[string]int64{"mute_until": muteUntil})
			if err != nil {
				return err
			}
			id, err := resolveKindRef(cmd.Context(), app, "monitors", args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodPost, "/monitors/"+url.PathEscape(id)+"/status", body)
			if err != nil {
				return err
			}
			if isDryRunPlan(payload) {
				return printDryRunPlan(app, payload)
			}
			if unmute {
				app.Notef("Unmuted monitor %s.\n", args[0])
			} else {
				app.Notef("Muted monitor %s.\n", args[0])
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&until, "until", -1, "mute until this Unix timestamp in milliseconds (-1 mutes indefinitely)")
	cmd.Flags().BoolVar(&unmute, "unmute", false, "unmute the monitor")
	return cmd
}

// checkMuteFlags validates monitors mute's flags: --unmute takes no
// --until, and --until is -1 or a future epoch-millis timestamp.
func checkMuteFlags(until int64, unmute, untilSet bool, now time.Time) error {
	if unmute {
		if untilSet {
			return clierr.New("usage_conflicting_flags", "--unmute and --until are mutually exclusive")
		}
		return nil
	}
	if until == -1 || until > now.UnixMilli() {
		return nil
	}
	hint := "Pass a future Unix timestamp in milliseconds, or -1 to mute indefinitely."
	if until == 0 {
		hint = "To unmute, pass --unmute. " + hint
	} else if until > 0 && until < 1e11 && until*1000 > now.UnixMilli() {
		// Below 1e11 an epoch-ms value is 1973; an expired ms value must
		// not be told its units are wrong.
		hint = "That looks like seconds: --until takes milliseconds. " + hint
	}
	return clierr.New("usage_invalid_flags",
		fmt.Sprintf("--until %d is not in the future", until)).WithHint(hint)
}

// userActionDone is each users verb-action's confirmation, past tense.
var userActionDone = map[string]string{
	"deactivate":    "Deactivated",
	"reactivate":    "Reactivated",
	"resend-invite": "Resent the invitation to",
}

// newUserActionCmd builds one of the users verb-actions (deactivate,
// reactivate, resend-invite): POST /users/{id}/<action> with no body.
func newUserActionCmd(action, short string) *cobra.Command {
	return &cobra.Command{
		Use:               action + " <id>",
		Short:             short,
		Example:           "  bronto users " + action + " <id>",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeKindRef("users"),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			id, err := resolveKindRef(cmd.Context(), app, "users", args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodPost,
				"/users/"+url.PathEscape(id)+"/"+action, nil)
			if err != nil {
				return err
			}
			if isDryRunPlan(payload) {
				return printDryRunPlan(app, payload)
			}
			app.Notef("%s user %s.\n", userActionDone[action], args[0])
			return nil
		},
	}
}

// newGroupMembersCmd lists a group's members (GET /groups/{id}/members).
func newGroupMembersCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "members <id>",
		Short:             "List the members of a group",
		Example:           "  bronto groups members <id>",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeKindRef("groups"),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			id, err := resolveKindRef(cmd.Context(), app, "groups", args[0])
			if err != nil {
				return err
			}
			payload, err := doJSONRequest(cmd.Context(), app, http.MethodGet,
				"/groups/"+url.PathEscape(id)+"/members", nil)
			if err != nil {
				return err
			}
			rows := rowsFromPayload(payload)
			p, rows, err := humanRows(app, rows, resourceListPolish)
			if err != nil {
				return err
			}
			return p.PrintRows(bronto.EventColumns(rows, 8), rows)
		},
	}
}

// resolveResourceRef turns a get/update/delete argument into a resource
// id, mirroring the dataset UX everywhere: UUIDs pass through untouched;
// datasets delegate to resolveDatasetRef (collection/name aware); every
// other resource matches the reference against its list's name keys — a
// unique match resolves, ambiguity and misses error with what IS there.
func resolveResourceRef(ctx context.Context, app *App, desc resourceDesc, ref string) (string, error) {
	if uuidRe.MatchString(ref) {
		return ref, nil
	}
	if desc.Name == "datasets" {
		return resolveDatasetRef(ctx, app, ref)
	}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, desc.listPath(), nil)
	if err != nil {
		return "", err
	}
	return matchResourceRef(desc, rowsFromPayload(payload, desc.ListRowKeys...), ref)
}

// matchResourceRef resolves ref against an already-fetched list, so a
// command resolving many refs of one kind lists it once (resolveKindRefs).
func matchResourceRef(desc resourceDesc, rows []map[string]any, ref string) (string, error) {
	var matchIDs, available []string
	for _, row := range rows {
		// An exact id always wins: some ids aren't UUIDs (system roles'
		// "Admin"), so the short-circuit above doesn't catch them.
		if id := desc.rowID(row); id != "" && id == ref {
			return id, nil
		}
		for _, key := range desc.nameKeys() {
			if v, _ := row[key].(string); v != "" {
				// Emails are case-insensitive in practice (ADA@x is ada@x);
				// every other name matches exactly.
				if v == ref || (key == "email" && strings.EqualFold(v, ref)) {
					matchIDs = append(matchIDs, desc.rowID(row))
				}
				available = append(available, v)
				break
			}
		}
	}
	switch len(matchIDs) {
	case 1:
		if matchIDs[0] == "" {
			break // matched a row without a usable id: fall through to not-found
		}
		return matchIDs[0], nil
	case 0:
	default:
		return "", clierr.New(ambiguousCode(desc),
			fmt.Sprintf("%d %s are named %q", len(matchIDs), desc.plural(), ref)).
			WithHint("Pass the id instead: " + capList(matchIDs))
	}
	hint := fmt.Sprintf("Run 'bronto %s list' to see ids and names.", desc.display())
	if len(available) > 0 {
		sort.Strings(available)
		available = slices.Compact(available)
		hint = fmt.Sprintf("This account has: %s.", capList(available))
	}
	if desc.listTruncated(rows) {
		hint += fmt.Sprintf(" Only the first %d %s could be searched (the API's maximum); pass the id instead.",
			desc.ListLimit, desc.plural())
	}
	return "", clierr.New("resource_not_found",
		fmt.Sprintf("no %s named %q", desc.singular(), ref)).WithHint(hint)
}

// ambiguousCode is the lower_snake usage_ambiguous_<kind> error code for
// desc, e.g. usage_ambiguous_api_key for "API key".
func ambiguousCode(desc resourceDesc) string {
	return "usage_ambiguous_" + strings.ReplaceAll(strings.ToLower(desc.singular()), " ", "_")
}

// resolveKindRefs resolves several refs of one kind, fetching the kind's
// list at most once: a 100-member groups add-members would otherwise list
// users 100 times. UUIDs and datasets go through resolveKindRef.
func resolveKindRefs(ctx context.Context, app *App, kind string, refs []string) ([]string, error) {
	desc, ok := descByName(kind)
	if !ok || desc.Name == "datasets" {
		out := make([]string, 0, len(refs))
		for _, ref := range refs {
			id, err := resolveKindRef(ctx, app, kind, ref)
			if err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, nil
	}
	var rows []map[string]any
	fetched := false
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if uuidRe.MatchString(ref) {
			out = append(out, ref)
			continue
		}
		if !fetched {
			payload, err := doJSONRequest(ctx, app, http.MethodGet, desc.listPath(), nil)
			if err != nil {
				return nil, err
			}
			rows, fetched = rowsFromPayload(payload, desc.ListRowKeys...), true
		}
		id, err := matchResourceRef(desc, rows, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// resolveKindRef is resolveResourceRef for hand-written extras that know
// their registry entry only by name (monitors events/mute, groups
// members, users verb-actions).
func resolveKindRef(ctx context.Context, app *App, kind, ref string) (string, error) {
	for _, d := range resourceRegistry {
		if d.Name == kind {
			return resolveResourceRef(ctx, app, d, ref)
		}
	}
	return ref, nil
}
