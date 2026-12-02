package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var otelInspect = currentOTel
var otelHostname = os.Hostname

const cursorTelemetryNote = "Cursor has no local telemetry settings; Cursor Enterprise can export OpenTelemetry: https://cursor.com/docs/enterprise/opentelemetry-export"

// telemetryChange is a planned telemetry add or remove: show Changes, then apply.
type telemetryChange struct {
	agent, endpoint string
	remove          bool
	file            *plannedFile // nil when there's nothing to write
	key             otelKeyPlan
	api             *App // signed in; nil for a dry run or a remove
	Changes         []fileChange
}

// telemetryPath is the settings file an agent reads telemetry from.
func telemetryPath(agent string) (string, error) {
	home, err := agentHomeDir()
	if err != nil {
		return "", err
	}
	path := agentConfigPath(home, agentHomeOverride(agent), agent)
	if agent == "claude-code" {
		dir := agentHomeOverride(agent)
		if dir == "" {
			dir = filepath.Join(home, ".claude")
		}
		path = filepath.Join(dir, "settings.json")
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return path, nil
}

func ingestionEndpoint(app *App) string {
	if v, ok := app.Config.Get("ingest_url"); ok {
		return strings.TrimRight(v.Val, "/")
	}
	r, _ := app.Config.Get("region")
	return "https://ingestion." + r.Val + ".bronto.io"
}

// planTelemetry plans sending an agent's logs, metrics and traces to Bronto
// with a 30-day ingestion key, or (remove) taking Bronto's settings out.
// Prompts, responses and tool content stay off.
func planTelemetry(cmd *cobra.Command, app *App, agent string, remove bool) (*telemetryChange, error) {
	t := &telemetryChange{agent: agent, endpoint: ingestionEndpoint(app), remove: remove}
	if agent == "cursor" {
		t.Changes = []fileChange{{File: "Cursor telemetry", Action: "none", After: "not set up", Note: cursorTelemetryNote}}
		return t, nil
	}
	path, err := telemetryPath(agent)
	if err != nil {
		return nil, err
	}
	if remove {
		t.file, err = prepareFileChange(fileChange{File: path, Action: "remove", Before: "Bronto telemetry settings", After: "removed; other settings kept", Note: "The API key is left to expire."},
			configValidator(agent), func(b []byte) ([]byte, error) { return editTelemetry(b, agent, "", "", true) })
		if err != nil {
			return nil, err
		}
		t.Changes = []fileChange{t.file.Change}
		return t, nil
	}
	findings, err := otelInspect(agent)
	if err != nil {
		return nil, err
	}
	unchanged := func(note string) (*telemetryChange, error) {
		t.Changes = []fileChange{{File: path, Action: "none", After: "telemetry unchanged", Note: note}}
		return t, nil
	}
	// Already Bronto: a real run reuses the key if it's still valid (no
	// change) or plans a new one; a dry run can't check the key.
	for _, v := range findings {
		if v.Class == "bronto" && v.Scope == "user" && app.DryRun {
			return unchanged("Telemetry already goes to Bronto. Without --dry-run, the key is checked and replaced if it has expired.")
		}
	}
	switch otelAddPolicy(findings) {
	case "managed":
		return unchanged("Your administrator manages this agent's telemetry.")
	case "collector":
		return unchanged("A collector is configured or listening. To send to Bronto, add an OTLP/HTTP exporter to " + safeEndpoint(t.endpoint) + " with an ingestion key and the header x-bronto-collection: " + agent + ".")
	}
	host, err := otelHostname()
	if err != nil {
		return nil, err
	}
	host = strings.SplitN(host, ".", 2)[0]
	t.key = otelKeyPlan{Name: "bronto-otel-" + agent + "-" + host, Role: "IngestionApi", Create: true, Expiry: timeNow().Add(otelKeyTTL * time.Second).Unix()}
	if !app.DryRun {
		if t.api, err = NewApp(cmd); err != nil {
			return nil, err
		}
		old, _, _, err := readPlanFile(path)
		if err != nil {
			return nil, err
		}
		if t.key, err = resolveOTelKey(cmd.Context(), t.api, agent, host, telemetrySecret(old, agent)); err != nil {
			return nil, err
		}
	}
	secret := t.key.Secret
	if t.key.Create {
		secret = "<key after confirmation>" // #nosec G101 -- placeholder in the plan, not a credential
	}
	t.file, err = prepareFileChange(fileChange{File: path}, configValidator(agent), func(b []byte) ([]byte, error) {
		return editTelemetry(b, agent, t.endpoint, secret, false)
	})
	if err != nil {
		return nil, err
	}
	c := &t.file.Change
	c.After = safeEndpoint(t.endpoint) + ": logs, metrics and traces; no prompts, responses or tool content"
	c.Note = "The key is kept in this file."
	if c.Action == "" {
		c.Action = "add"
	}
	for _, v := range findings {
		switch {
		case (v.Class == "vendor" || v.Class == "bronto") && v.Scope == "user" && c.Action == "add":
			c.Action, c.Before = "replace", safeEndpoint(v.Value)
			if v.Class == "vendor" {
				c.Note += " A collector can send to both."
			}
		case v.Scope == "shell" || v.Scope == "environment" || v.Scope == "project" || v.Scope == "local":
			if !strings.Contains(c.Note, "bronto setup status") {
				c.Note += " Telemetry is also set in " + v.Source + ", which may take precedence; see bronto setup status."
			}
		}
	}
	if agent == "codex" {
		c.Note += " " + codexLogsWarning
	}
	keyAction := "none"
	if t.key.Create {
		keyAction = "add"
	}
	key := fileChange{File: "Bronto API key", Action: keyAction, After: t.key.Name,
		Note: fmt.Sprintf("ingestion only; expires %s", time.Unix(t.key.Expiry, 0).UTC().Format("2 Jan 2006"))}
	if t.key.Note != "" {
		key.Note += "; " + t.key.Note
	}
	if app.DryRun {
		key.Note += "; whether an existing key can be reused is checked when you run it"
	}
	t.Changes = []fileChange{t.file.Change, key}
	return t, nil
}

func (t *telemetryChange) changed() bool {
	return t.file != nil && !bytes.Equal(t.file.original, t.file.updated)
}

// telemetrySnapshot is the telemetry part of an agent's settings: Codex's
// [otel] table, or Claude Code's OTEL_* and CLAUDE_CODE_* env settings.
func telemetrySnapshot(b []byte, agent string) string {
	if agent == "codex" {
		var doc map[string]any
		_ = toml.Unmarshal(b, &doc)
		s, _ := json.Marshal(doc["otel"])
		return string(s)
	}
	var doc struct {
		Env map[string]any `json:"env"`
	}
	_ = json.Unmarshal(b, &doc)
	for k := range doc.Env {
		if !strings.HasPrefix(k, "OTEL_") && !strings.HasPrefix(k, "CLAUDE_CODE_") {
			delete(doc.Env, k)
		}
	}
	s, _ := json.Marshal(doc.Env)
	return string(s)
}

func (t *telemetryChange) apply(ctx context.Context) error {
	if !t.changed() {
		return nil
	}
	// The same file may just have had its MCP entry changed (Codex), so only
	// the telemetry settings have to be as the plan showed them. Check before
	// creating a key, and again in the bytes being written.
	path, planned := t.file.Change.File, telemetrySnapshot(t.file.original, t.agent)
	stale := clierr.New("config_changed", "telemetry settings in "+path+" changed after the plan was shown; rerun to review a fresh plan")
	current, _, _, err := readPlanFile(path)
	if err != nil {
		return err
	}
	if telemetrySnapshot(current, t.agent) != planned {
		return stale
	}
	if !t.remove {
		if t.key, err = createOTelKey(ctx, t.api, t.key); err != nil {
			return err
		}
	}
	fresh, err := prepareFileChange(fileChange{File: path}, configValidator(t.agent), func(old []byte) ([]byte, error) {
		if telemetrySnapshot(old, t.agent) != planned {
			return nil, stale
		}
		return editTelemetry(old, t.agent, t.endpoint, t.key.Secret, t.remove)
	})
	if err != nil {
		return err
	}
	fresh.Change = t.file.Change
	_, err = fresh.Apply()
	return err
}
