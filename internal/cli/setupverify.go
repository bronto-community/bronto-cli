package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/bronto"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/timerange"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

// verifyPoll is how often verify searches for its record; a var for tests.
var verifyPoll = 5 * time.Second

type verifyStep struct {
	Step   string `json:"step"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type verifyResult struct {
	Agent   string       `json:"agent"`
	OK      bool         `json:"ok"`
	Dataset string       `json:"dataset,omitempty"` // collection/dataset the record landed in
	Steps   []verifyStep `json:"steps"`
}

func newSetupVerifyCmd() *cobra.Command {
	var timeout time.Duration
	var check checkOptions
	cmd := &cobra.Command{
		Use:   "verify [agent]",
		Short: "Check that telemetry reaches Bronto: the last setup's services, an agent's test record, or a service's spans",
		Long: "With an agent: reads the agent's telemetry settings the way the agent does, running its\n" +
			"headers helper (which reads the key from the OS keychain), sends one OTLP log record with\n" +
			"them, then searches Bronto until the record appears, and says which collection and dataset\n" +
			"it landed in. It doesn't run the agent, so also check bronto setup status for settings\n" +
			"elsewhere that may take precedence.\n\n" +
			"With no agent and no flags: checks the services the last bronto setup app, compose or\n" +
			"cluster instrumented, for the spans they sent since then, and GenAI spans from those\n" +
			"where it found an agent framework or LLM client. With --service (repeatable, or\n" +
			"comma-separated) or --run: checks those services' spans instead; --run matches the\n" +
			"resource attribute bronto.instrument.run_id. --expect genai also checks for GenAI spans\n" +
			"(invoke_agent, chat, execute_tool) and gen_ai.request.model and gen_ai.usage.*, from\n" +
			"every service, or only from the --genai-service ones (which implies --expect genai);\n" +
			"--expect no-content checks that no message content arrived. Prints a report with a fix\n" +
			"hint for each failed check and exits 0 when healthy, 7 when something needs attention\n" +
			"and 6 when no data has arrived yet (--wait polls until it does).",
		Example: "  bronto setup verify\n  bronto setup verify claude-code\n  bronto setup verify codex --wait 5m\n" +
			"  bronto setup verify --service support-agent,research-agent --expect genai\n" +
			"  bronto setup verify --service web,api,support-agent --genai-service support-agent\n" +
			"  bronto setup verify --service support-agent --since 1h -o json",
		Args:      cobra.MaximumNArgs(1),
		ValidArgs: []string{"claude-code", "codex"},
		RunE: func(cmd *cobra.Command, args []string) error {
			checkMode := len(check.services) > 0 || check.runID != ""
			if len(check.genaiServices) > 0 {
				for _, s := range check.genaiServices {
					if !contains(check.services, s) {
						return clierr.New("usage_invalid_flags", "--genai-service "+s+" isn't one of the --service services")
					}
				}
				if !contains(check.expect, "genai") {
					check.expect = append(check.expect, "genai")
				}
			}
			if !checkMode && len(args) == 0 {
				// The last setup's services, since it ran.
				rec, err := readLastSetup()
				if err != nil {
					return clierr.New("config_parse_error", "can't read the last setup record: "+err.Error()).
						WithHint("Pass --service <name>, or rerun bronto setup app, compose or cluster.")
				}
				if rec == nil {
					return clierr.New("usage_invalid_args", "nothing to verify: no bronto setup app, compose or cluster has run here yet").
						WithHint("Pass an agent (bronto setup verify claude-code), or --service <name>.")
				}
				checkMode = true
				check.services, check.runID, check.target = rec.Services, rec.RunID, rec.label()
				check.genaiServices = rec.GenAIServices
				check.code = rec.Kind == instrument.KindApp
				if !cmd.Flags().Changed("since") {
					// Since the setup, but no more than a day back.
					check.from = rec.AppliedAt.Add(-watchSkew)
					if day := timeNow().Add(-24 * time.Hour); check.from.Before(day) {
						check.from = day
					}
				}
				// Spans from every service; GenAI spans from those the
				// setup found an agent framework or LLM client in.
				if len(check.expect) == 0 && len(rec.GenAIServices) > 0 {
					check.expect = []string{"genai"}
				}
			}
			switch {
			case checkMode && len(args) == 1:
				return clierr.New("usage_conflicting_flags", "pass an agent or --service/--run, not both").
					WithHint("bronto setup verify <agent> checks an agent's settings; --service and --run check a service's telemetry.")
			case !checkMode && (len(check.expect) > 0 || cmd.Flags().Changed("since")):
				return clierr.New("usage_invalid_flags", "--expect and --since need --service or --run, or no agent")
			}
			if err := validateExpect(check.expect); err != nil {
				return err
			}
			if !checkMode {
				if err := checkAgent(args[0]); err != nil {
					return err
				}
			}
			app, err := NewApp(cmd)
			if err != nil {
				return err
			}
			if checkMode {
				// Check mode only reads; --dry-run changes nothing.
				if cmd.Flags().Changed("wait") {
					check.wait = timeout
				}
				return runCheck(cmd.Context(), app, check)
			}
			// Verifying is sending: there is no plan to show, and the headers
			// helper would already read the key.
			if app.DryRun {
				return clierr.New("usage_invalid_flags", "setup verify does not support --dry-run").
					WithHint("Rerun without --dry-run to send a test record and search for it.")
			}
			return runVerify(cmd.Context(), app, args[0], timeout)
		},
	}
	cmd.Flags().DurationVar(&timeout, "wait", 2*time.Minute, "how long to wait for the record (without an agent: for any spans; default no wait) to be searchable")
	cmd.Flags().StringSliceVar(&check.services, "service", nil, "check the telemetry of this service.name; repeatable")
	cmd.Flags().StringVar(&check.runID, "run", "", "check the telemetry tagged with this "+instrument.RunIDAttribute)
	cmd.Flags().StringSliceVar(&check.expect, "expect", nil, "also check for: genai (GenAI spans and attributes), no-content (no message content); repeatable")
	cmd.Flags().StringSliceVar(&check.genaiServices, "genai-service", nil, "with --service: expect GenAI spans from this one only (implies --expect genai); repeatable")
	cmd.Flags().StringVar(&check.since, "since", "1h", "without an agent: how far back to look (default for the last setup: since it ran, at most a day)")
	_ = cmd.RegisterFlagCompletionFunc("expect", cobra.FixedCompletions([]string{"genai", "no-content"}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

func runVerify(ctx context.Context, app *App, agent string, timeout time.Duration) error {
	r := verifyResult{Agent: agent}
	err := verifyTelemetry(ctx, app, agent, timeout, &r)
	r.OK = err == nil
	lines := make([]string, 0, len(r.Steps))
	for _, s := range r.Steps {
		mark := "✓"
		if !s.OK {
			mark = "✗"
		}
		lines = append(lines, mark+" "+s.Step+": "+s.Detail)
	}
	if oerr := onboardingOutput(app, r, strings.Join(lines, "\n")); oerr != nil {
		return oerr
	}
	return err
}

// verifyTelemetry fills r.Steps as it goes; the error is the failed step.
func verifyTelemetry(ctx context.Context, app *App, agent string, timeout time.Duration, r *verifyResult) error {
	step := func(name string, err error, detail string) error {
		if err != nil {
			r.Steps = append(r.Steps, verifyStep{Step: name, Detail: err.Error()})
			return err
		}
		r.Steps = append(r.Steps, verifyStep{Step: name, OK: true, Detail: detail})
		return nil
	}
	if agent == "cursor" {
		return step("settings", clierr.New("usage_invalid_args", "Cursor has no telemetry settings to verify"), "")
	}
	exp, err := agentExport(ctx, agent)
	if err := step("settings", err, "endpoint "+safeEndpoint(exp.url)+", key from "+exp.keySource); err != nil {
		return err
	}
	if err := step("environment", envHeaderConflict(os.Getenv), "no Bronto headers inherited from the environment"); err != nil {
		return err
	}
	id := randomVerifyID()
	status, err := sendVerifyRecord(ctx, exp, id)
	if err := step("send", err, fmt.Sprintf("accepted (%d)", status)); err != nil {
		return err
	}
	start := time.Now()
	where, err := waitForRecord(ctx, app, exp, id, timeout)
	if err := step("search", err, fmt.Sprintf("found after %s in %s", time.Since(start).Round(time.Second), where)); err != nil {
		return err
	}
	r.Dataset = where
	if collection, _, _ := strings.Cut(where, "/"); collection != exp.collection {
		r.Steps = append(r.Steps, verifyStep{Step: "collection", Detail: "expected collection " + exp.collection + ", landed in " + collection})
		return clierr.New("telemetry_misrouted", "the record landed in "+where+", not the "+exp.collection+" collection")
	}
	return nil
}

// agentExport is what the agent sends logs with: the URL, every header
// (key included) and the resource attributes Bronto routes on.
type agentExportSettings struct {
	url, keySource, service, collection string
	headers, attrs                      map[string]string
}

func agentExport(ctx context.Context, agent string) (agentExportSettings, error) {
	// Interactive Codex sends service.name codex_cli_rs (codex exec: codex_exec).
	service := map[string]string{"claude-code": "claude-code", "codex": "codex_cli_rs"}[agent]
	e := agentExportSettings{service: service, headers: map[string]string{}, attrs: map[string]string{}}
	path, err := telemetryPath(agent)
	if err != nil {
		return e, err
	}
	b, _, _, err := readPlanFile(path)
	if err != nil {
		return e, err
	}
	notSet := clierr.New("telemetry_not_configured", "telemetry isn't set up in "+path).WithHint("Run: bronto setup " + agent)
	if agent == "codex" {
		var doc struct {
			OTel struct {
				Helper   string `toml:"headers_helper"`
				Exporter map[string]struct {
					Endpoint string            `toml:"endpoint"`
					Headers  map[string]string `toml:"headers"`
				} `toml:"exporter"`
			} `toml:"otel"`
		}
		if err := toml.Unmarshal(b, &doc); err != nil {
			return e, clierr.New("config_parse_error", "invalid Codex TOML in "+path)
		}
		h, ok := doc.OTel.Exporter["otlp-http"]
		if !ok || h.Endpoint == "" {
			return e, notSet
		}
		e.url, e.keySource = h.Endpoint, path
		for k, v := range h.Headers {
			e.headers[k] = v
		}
		if doc.OTel.Helper != "" {
			// Codex runs it from CODEX_HOME.
			out, err := runHeadersHelper(ctx, doc.OTel.Helper, filepath.Dir(path))
			if err != nil {
				return e, err
			}
			for k, v := range out {
				e.headers[k] = v
			}
			e.keySource = "[otel].headers_helper"
		}
	} else {
		var doc struct {
			Env    map[string]string `json:"env"`
			Helper string            `json:"otelHeadersHelper"`
		}
		if err := json.Unmarshal(b, &doc); err != nil && len(b) > 0 {
			return e, clierr.New("config_parse_error", "invalid JSON in "+path)
		}
		e.url = doc.Env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"]
		if e.url == "" && doc.Env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "" {
			e.url = strings.TrimRight(doc.Env["OTEL_EXPORTER_OTLP_ENDPOINT"], "/") + "/v1/logs"
		}
		if e.url == "" {
			return e, notSet
		}
		e.headers = parseOTelPairs(doc.Env["OTEL_EXPORTER_OTLP_HEADERS"])
		for k, v := range parseOTelPairs(doc.Env["OTEL_EXPORTER_OTLP_LOGS_HEADERS"]) {
			e.headers[k] = v // the logs exporter's own headers win
		}
		e.keySource = path
		if doc.Helper != "" {
			out, err := runHeadersHelper(ctx, doc.Helper, "")
			if err != nil {
				return e, err
			}
			for k, v := range out {
				e.headers[k] = v
			}
			e.keySource = "otelHeadersHelper"
		}
		e.attrs = parseOTelPairs(doc.Env["OTEL_RESOURCE_ATTRIBUTES"])
	}
	if e.headers["x-bronto-api-key"] == "" {
		return e, clierr.New("auth_key_unavailable", "no x-bronto-api-key header in the agent's telemetry settings").WithHint("Run: bronto setup " + agent)
	}
	if v := e.attrs["service.name"]; v != "" {
		e.service = v
	}
	e.attrs["service.name"] = e.service
	// x-bronto-collection overrides service.namespace as the log collection.
	switch {
	case e.headers["x-bronto-collection"] != "":
		e.collection = e.headers["x-bronto-collection"]
	case e.attrs["service.namespace"] != "":
		e.collection = e.attrs["service.namespace"]
	default:
		e.collection = agent
	}
	return e, nil
}

func parseOTelPairs(s string) map[string]string {
	m := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(pair, "="); ok && strings.TrimSpace(k) != "" {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

// runHeadersHelper runs an agent's headers helper as the agent does (in dir,
// when set): through the shell, expecting a JSON object of headers.
func runHeadersHelper(ctx context.Context, helper, dir string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := shellCommand(ctx, helper)
	c.Dir = dir
	// Its error output isn't shown: a helper may print the secrets it handles.
	out, err := c.Output()
	if err != nil {
		return nil, clierr.New("telemetry_helper_failed", "the headers helper in the agent's settings failed ("+err.Error()+")").
			WithHint("Run that command by hand to see its error output.")
	}
	var h map[string]string
	if json.Unmarshal(out, &h) != nil {
		return nil, clierr.New("telemetry_helper_failed", "the headers helper didn't print a JSON object of headers")
	}
	return h, nil
}

func randomVerifyID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "bronto-setup-verify-" + hex.EncodeToString(b)
}

func sendVerifyRecord(ctx context.Context, e agentExportSettings, id string) (int, error) {
	attrs := make([]*common.KeyValue, 0, len(e.attrs))
	for k, v := range e.attrs {
		attrs = append(attrs, &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}})
	}
	now := uint64(time.Now().UnixNano()) // #nosec G115 -- current time is positive
	body, err := proto.Marshal(&collogs.ExportLogsServiceRequest{ResourceLogs: []*logs.ResourceLogs{{
		Resource: &resource.Resource{Attributes: attrs},
		ScopeLogs: []*logs.ScopeLogs{{
			Scope: &common.InstrumentationScope{Name: "bronto setup verify"},
			LogRecords: []*logs.LogRecord{{
				TimeUnixNano: now, ObservedTimeUnixNano: now,
				SeverityNumber: logs.SeverityNumber_SEVERITY_NUMBER_INFO, SeverityText: "INFO",
				Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: id + ": test record from bronto setup verify"}},
			}},
		}},
	}}})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	// The key is a custom header, which net/http keeps on a redirect to another host.
	resp, err := (&http.Client{Timeout: 30 * time.Second, CheckRedirect: api.RefuseCrossHostRedirect}).Do(req)
	if err != nil {
		return 0, clierr.New("network_error", "couldn't reach "+safeEndpoint(e.url)+": "+err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, clierr.New("auth_invalid_key", fmt.Sprintf("ingestion rejected the key (%d): it may have expired or been revoked", resp.StatusCode)).WithHint("Run: bronto setup <agent> --rotate-key")
	case resp.StatusCode/100 != 2:
		return resp.StatusCode, clierr.New("telemetry_send_failed", fmt.Sprintf("ingestion answered %d", resp.StatusCode))
	}
	return resp.StatusCode, nil
}

// waitForRecord searches the datasets the record can land in (the expected
// collection, or a dataset named after service.name anywhere) until it shows
// up, and returns where: collection/dataset.
func waitForRecord(ctx context.Context, app *App, e agentExportSettings, id string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := bronto.NewClient(app.HTTPClient, app.Config.BaseURL())
	newest := true
	for {
		ds, err := listDatasets(ctx, app)
		if err != nil && ctx.Err() == nil {
			return "", err
		}
		for _, d := range ds {
			if d.collection != e.collection && d.name != e.service {
				continue
			}
			resp, err := client.Search(ctx, bronto.SearchRequest{
				From: []string{d.id}, Time: timerange.Spec{TimeRange: "Last 15 minutes"},
				Where: "@raw ILIKE '%" + id + "%'", Select: []string{"@time", "@raw"}, Limit: 1, MostRecentFirst: &newest,
			})
			if err != nil && ctx.Err() == nil {
				return "", err
			}
			if err == nil && len(resp.EventRows()) > 0 {
				return d.qualified(), nil
			}
		}
		select {
		case <-ctx.Done():
			return "", clierr.New("telemetry_not_received", fmt.Sprintf("the record wasn't searchable after %s in collection %s or a dataset named %s", timeout, e.collection, e.service)).
				WithHint("Ingestion accepted it, so check the datasets in Bronto, or rerun with a longer --wait.")
		case <-time.After(verifyPoll):
		}
	}
}

// envHeaderConflict: the agent adds OTEL_EXPORTER_OTLP_HEADERS (and the logs
// variant) from its environment to every request, so Bronto headers there can
// replace the key or the collection setup configured.
func envHeaderConflict(getenv func(string) string) error {
	for _, name := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS"} {
		if strings.Contains(strings.ToLower(getenv(name)), "x-bronto-") {
			return clierr.New("telemetry_env_conflict", name+" in your environment sets Bronto headers, which the agent adds to every request and which can replace the key or collection setup configured").
				WithHint("Remove it from your shell profile and open a new terminal, or unset it, before starting the agent.")
		}
	}
	return nil
}
