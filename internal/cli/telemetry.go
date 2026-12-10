package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var otelInspect = currentOTel
var otelHostname = os.Hostname

const cursorTelemetryNote = "Cursor has no local telemetry settings; Cursor Enterprise can export OpenTelemetry: https://cursor.com/docs/enterprise/opentelemetry-export"

// telemetryOptions: remove Bronto's settings; rotate the key even if valid;
// content also sends prompts, responses and tool content; keepContent leaves
// the content settings already there (a rerun without --content); config:
// --config settings.
type telemetryOptions struct {
	remove, rotate, content, contentSet, keepContent, force bool
	trial                                                   time.Duration // 0: no time limit
	config                                                  []configSetting
	mcpKey                                                  bool // --mcp-auth key
}

// telemetryChange is a planned telemetry add or remove: show Changes, then apply.
type telemetryChange struct {
	agent, endpoint string
	// replaces is the other vendor's endpoint the agent sends to now, which
	// this change stops: it needs --force or a yes to its own question.
	replaces                     string
	remove, content, keepContent bool
	config                       []configSetting
	trial                        time.Duration // a trial's length; 0 makes the settings permanent
	ongoing                      *trialState   // the trial already running, if any
	before, after                []byte        // the settings file around apply, for recording a trial
	helper                       bool          // the agent reads its key through bronto setup headers
	file                         *plannedFile  // nil when there's nothing to write
	key                          otelKeyPlan
	api                          *App // signed in; nil for a dry run or a remove
	Changes                      []fileChange
}

// edit is the settings edit this change makes, sending with key.
func (t *telemetryChange) edit(key string) otelEdit {
	return otelEdit{agent: t.agent, endpoint: t.endpoint, key: key, content: t.content, keepContent: t.keepContent, config: t.config, helper: t.helper}
}

// telemetryPath is the settings file an agent reads telemetry from.
func telemetryPath(agent string) (string, error) {
	home, err := agentHomeDir()
	if err != nil {
		return "", err
	}
	path := agentConfigPath(home, agentHomeOverride(agent), agent)
	if agent == "claude-code" {
		path = claudeSettingsPath(home, agentHomeOverride(agent))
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
func planTelemetry(cmd *cobra.Command, app *App, agent string, o telemetryOptions) (*telemetryChange, error) {
	remove, rotate := o.remove, o.rotate
	t := &telemetryChange{agent: agent, endpoint: ingestionEndpoint(app), remove: remove, content: o.content, keepContent: o.keepContent, config: o.config, trial: o.trial}
	if agent == "cursor" {
		t.Changes = []fileChange{{File: "Cursor telemetry", Action: "none", After: "not set up", Note: cursorTelemetryNote}}
		return t, nil
	}
	path, err := telemetryPath(agent)
	if err != nil {
		return nil, err
	}
	if s, ok, err := activeTrial(agent); err != nil {
		return nil, err
	} else if ok {
		t.ongoing = &s
	}
	if remove {
		change := fileChange{File: path, Action: "remove", Before: "Bronto telemetry settings", After: "removed; other settings kept", Note: "The API key is left to expire."}
		if t.ongoing != nil {
			change.After = "your telemetry settings from before the trial"
			change.Note = "Ends the Bronto trial now; its key is forgotten and left to expire."
		}
		t.file, err = prepareFileChange(change, configValidator(agent), func(b []byte) ([]byte, error) { return t.removeEdit(b) })
		if err != nil {
			return nil, err
		}
		t.Changes = []fileChange{t.file.Change}
		// The settings may be gone already while the key is still stored: its
		// own row, so removing it is still a change to confirm.
		if key, _ := otelKeyLoad(agent); key != "" && t.file.Change.Action == "none" {
			t.Changes = append(t.Changes, fileChange{File: "Stored telemetry key", Action: "remove", Before: "in the OS keychain or credentials file", After: "forgotten", Note: "The API key is left to expire."})
		}
		if c, ok := t.trialChange(); ok {
			t.Changes = append(t.Changes, c)
		}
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
	t.helper = agent == "claude-code" || codexHasHeadersHelper()
	// The helper is what ends a trial: an agent that can't run it never would.
	if t.trial > 0 && !t.helper {
		return nil, clierr.New("usage_invalid_flags", "this Codex can't run the headers helper (that needs Codex 0.170 or later), so a trial couldn't end by itself").
			WithHint("Upgrade Codex and rerun, or set it up without --trial.")
	}
	// Already Bronto: a real run reuses the key if it's still valid or plans a
	// new one. A dry run can't check the key, so it shows no change only when
	// the settings would stay as they are with the current key.
	if app.DryRun && !rotate && t.trial == 0 && t.ongoing == nil && slices.ContainsFunc(findings, func(v otelFinding) bool { return v.Class == "bronto" && v.Scope == "user" }) {
		old, _, _, err := readPlanFile(path)
		if err != nil {
			return nil, err
		}
		next, err := editTelemetry(old, t.edit(telemetrySecret(old, agent)))
		if err == nil && bytes.Equal(next, old) && (!t.ownerOnly() || !looseMode(path)) {
			return unchanged("Telemetry already goes to Bronto. Without --dry-run, the key is checked and replaced if it has expired.")
		}
	}
	switch otelAddPolicy(findings) {
	case "managed":
		return unchanged("Your administrator manages this agent's telemetry.")
	case "collector":
		return unchanged("A collector is configured or listening. To send to Bronto, add an OTLP/HTTP exporter to " + safeEndpoint(t.endpoint) + " with an ingestion key and the header x-bronto-collection: " + agent + ".")
	}
	ours := otelEdit{endpoint: t.endpoint}.ours
	// A file that wins over the one setup writes would send there instead,
	// with Bronto's key: setup doesn't change it, so it refuses.
	if over := overridingDestinations(agent, findings, ours); len(over) > 0 {
		f := over[0]
		return nil, clierr.New("config_conflict", fmt.Sprintf("%s sets %s to %s, which takes precedence over %s", f.Source, f.Name, safeEndpoint(f.Value), path)).
			WithHint("Remove the telemetry settings from " + f.Source + ", then rerun.")
	}
	// A trial ends by forgetting its key: over a setup that already reads the
	// key through the helper, that setup would be left without one.
	if t.trial > 0 && t.ongoing == nil {
		old, _, _, err := readPlanFile(path)
		if err != nil {
			return nil, err
		}
		if usesOurHelper(old, agent) {
			return nil, clierr.New("usage_invalid_flags", "telemetry already goes to Bronto with no end date, and ending a trial would leave that setup without its key").
				WithHint("Keep it as it is, or run bronto setup remove " + agent + " first and then start the trial.")
		}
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
		local := telemetrySecret(old, agent)
		if rotate {
			local = "" // no key to reuse, so a new one is planned
		}
		if t.key, err = resolveOTelKey(cmd.Context(), t.api, agent, host, local); err != nil {
			return nil, err
		}
		// A key that expires before the trial ends would stop telemetry early,
		// and nothing renews it during a trial.
		if !t.key.Create && t.trial > 0 && t.key.Expiry < timeNow().Add(t.trial).Unix() {
			if t.key, err = resolveOTelKey(cmd.Context(), t.api, agent, host, ""); err != nil {
				return nil, err
			}
			t.key.Note = "the current key expires before the trial ends, so a new one is created and the old key left to expire"
		}
	}
	t.key = t.key.withTrial(t.trial)
	if rotate {
		t.key.Note = "replaces the current key, which is left to expire; revoke it in Bronto if it may have leaked"
	}
	secret := t.key.Secret
	if t.key.Create {
		secret = "<key after confirmation>" // #nosec G101 -- placeholder in the plan, not a credential
	}
	t.file, err = prepareFileChange(fileChange{File: path}, configValidator(agent), func(b []byte) ([]byte, error) {
		return editTelemetry(b, t.edit(secret))
	})
	if err != nil {
		return nil, err
	}
	c := &t.file.Change
	c.After = safeEndpoint(t.endpoint) + ": logs, metrics and traces" + describeContent(agent, t.file.updated)
	if len(t.config) > 0 {
		c.After += "; --config: " + configSummary(t.config)
	}
	c.Note = map[string]string{
		"claude-code": "The key is kept in the OS keychain, not this file; Claude Code reads it through otelHeadersHelper.",
		"codex": "The key is kept in the OS keychain, not this file; Codex reads it through [otel].headers_helper. " +
			"A Codex older than 0.170 that reads this file (an IDE extension or the desktop app may bundle one) sends without a key and is rejected.",
	}[agent]
	if !t.helper {
		c.Note = "Codex before 0.170 can't read the key from the OS keychain, so it is kept in this file, readable only by you."
	} else if !t.remove && !otelKeychain() {
		c.Note = strings.Replace(c.Note, "The key is kept in the OS keychain, not this file;",
			"The OS keychain can't be reached from here (a sandbox?), so the key is kept in the bronto credentials file, readable only by you, not this file; "+
				"run this command outside the sandbox to keep it in the keychain instead;", 1)
	}
	if c.Action == "" {
		c.Action = "add"
	}
	if t.ownerOnly() && looseMode(path) {
		if c.Action == "none" {
			c.Action, c.Before = "replace", "readable by others"
		}
		c.Note += " Others can read it now, so it is made readable only by you."
	}
	elsewhere, attrs := false, false
	for _, v := range findings {
		// Settings replace, not merge, the shell's resource attributes.
		if agent == "claude-code" && !attrs && v.Name == "OTEL_RESOURCE_ATTRIBUTES" && v.Value != "" && (v.Scope == "shell" || v.Scope == "environment") {
			attrs = true
			c.Note += " " + v.Source + " sets OTEL_RESOURCE_ATTRIBUTES; Claude Code will use the value in this file instead, so add any attributes you want kept here."
		}
		switch {
		case (v.Class == "vendor" || v.Class == "bronto") && v.Scope == "user" && c.Action == "add":
			c.Action, c.Before = "replace", safeEndpoint(v.Value)
			if v.Class == "vendor" {
				c.Note += " A collector can send to both."
			}
		case !elsewhere && (v.Scope == "shell" || v.Scope == "environment"):
			elsewhere = true
			c.Note += " Telemetry is also set in " + v.Source + ". These settings are used instead, but headers set there may still be added to every request: remove it there."
		case !elsewhere && v.Scope == "project":
			elsewhere = true
			c.Note += " Telemetry is also set in " + v.Source + "; the agent ignores exporter settings there."
		case !elsewhere && v.Scope == "local":
			elsewhere = true
			c.Note += " Telemetry is also set in " + v.Source + ", whose settings take precedence over these."
		}
	}
	// The agent sends a signal to another vendor now (from its settings or the
	// shell): this plan stops that, so it is asked about on its own.
	if foreign := foreignDestinations(agent, findings, ours); len(foreign) > 0 {
		t.replaces = strings.Join(foreign, ", ")
		c.Note += " This stops the agent's telemetry to " + t.replaces + "; replacing it needs --force, or a yes when asked."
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
	if app.DryRun && !rotate {
		key.Note += "; whether an existing key can be reused is checked when you run it"
	}
	t.Changes = []fileChange{t.file.Change, key}
	if c, ok := t.trialChange(); ok {
		t.Changes = append(t.Changes, c)
	}
	return t, nil
}

// removeEdit takes Bronto's settings out, or during a trial puts back the
// ones it replaced.
func (t *telemetryChange) removeEdit(b []byte) ([]byte, error) {
	if t.ongoing != nil {
		return restoreTrial(t.agent, b, *t.ongoing)
	}
	return editTelemetry(b, otelEdit{agent: t.agent, endpoint: t.endpoint, remove: true})
}

func formatTrialEnd(at time.Time) string { return at.UTC().Format("2 Jan 2006 15:04 UTC") }

// trialChange is the plan's row for the trial itself, so starting, extending
// or ending one is always shown and confirmed, even when no file changes.
func (t *telemetryChange) trialChange() (fileChange, bool) {
	c := fileChange{File: "Bronto trial"}
	if t.ongoing != nil {
		c.Before = "ends " + formatTrialEnd(t.ongoing.ends())
	}
	switch {
	case t.trial > 0 && t.ongoing != nil:
		c.Action, c.After = "replace", "ends "+formatTrialEnd(timeNow().Add(t.trial))
	case t.trial > 0:
		c.Action, c.After = "add", "ends "+formatTrialEnd(timeNow().Add(t.trial))
		c.Note = "Then the telemetry settings from before it come back by themselves; bronto setup remove " + t.agent + " ends it now."
	case t.ongoing != nil && t.remove:
		c.Action, c.After = "remove", "ended now"
	case t.ongoing != nil:
		c.Action, c.After = "remove", "ended; the settings stay"
	default:
		return c, false
	}
	return c, true
}

// recordTrial keeps the trial's state once its settings are written: what it
// replaced (a trial that's extended keeps what it first replaced), and when
// it ends. A permanent setup forgets a trial; a remove has ended it.
func (t *telemetryChange) recordTrial() error {
	if t.file == nil {
		return nil
	}
	m, err := loadTrials()
	if err != nil {
		return err
	}
	account := otelKeyAccount(t.agent)
	switch {
	case t.remove || t.trial == 0:
		if _, ok := m[account]; !ok {
			return nil
		}
		delete(m, account)
	default:
		before, after := t.before, t.after
		if before == nil && after == nil {
			before, after = t.file.original, t.file.updated
		}
		var s trialState
		if t.ongoing != nil {
			s, err = extendTrial(t.agent, *t.ongoing, before, after)
		} else {
			s, err = captureTrial(t.agent, before, after)
		}
		if err != nil {
			return err
		}
		s.Agent, s.Settings, s.Endpoint = t.agent, t.file.Change.File, t.endpoint
		s.EndsAt = timeNow().Add(t.trial).Unix()
		m[account] = s
	}
	return saveTrials(m)
}

func (t *telemetryChange) changed() bool {
	return t.file != nil && !bytes.Equal(t.file.original, t.file.updated)
}

// ownerOnly: an older Codex keeps the key in config.toml, so the file must be
// readable by the owner only.
func (t *telemetryChange) ownerOnly() bool {
	return t.agent == "codex" && !t.remove && !t.helper && runtime.GOOS != "windows"
}

// looseMode reports whether path exists and others can read or write it.
func looseMode(path string) bool {
	_, mode, exists, err := readPlanFile(path)
	return err == nil && exists && mode&0o077 != 0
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
		Env    map[string]any `json:"env"`
		Helper any            `json:"otelHeadersHelper"`
	}
	_ = json.Unmarshal(b, &doc)
	for k := range doc.Env {
		if !strings.HasPrefix(k, "OTEL_") && !strings.HasPrefix(k, "CLAUDE_CODE_") {
			delete(doc.Env, k)
		}
	}
	s, _ := json.Marshal(doc)
	return string(s)
}

func (t *telemetryChange) apply(ctx context.Context) error {
	// A new key (renewal or rotation) may change nothing in Claude Code's
	// file: the keychain entry changes instead.
	if t.file == nil { // Cursor: nothing to write
		return nil
	}
	path := t.file.Change.File
	newKey := !t.remove && t.key.Create
	if work := t.changed() || newKey || t.remove || t.ownerOnly() && looseMode(path); !work {
		return nil
	}
	// The same file may just have had its MCP entry changed (Codex), so only
	// the telemetry settings have to be as the plan showed them. Check before
	// creating a key, and again in the bytes being written.
	planned := telemetrySnapshot(t.file.original, t.agent)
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
		// Before the settings point at the helper, so it never runs without a key.
		if t.helper {
			if _, err := otelKeyStore(t.agent, t.key.Secret); err != nil {
				return clierr.New("auth_key_unavailable", "could not store the telemetry key: "+err.Error()+"; the new key will expire unused")
			}
		}
	}
	fresh, err := prepareFileChange(fileChange{File: path}, configValidator(t.agent), func(old []byte) ([]byte, error) {
		if telemetrySnapshot(old, t.agent) != planned {
			return nil, stale
		}
		if t.remove {
			return t.removeEdit(old)
		}
		return editTelemetry(old, t.edit(t.key.Secret))
	})
	if err != nil {
		return err
	}
	t.before, t.after = fresh.original, fresh.updated
	fresh.Change = t.file.Change
	if t.ownerOnly() {
		fresh.writeMode = 0o600 // written that way: never readable by others, even briefly
	}
	if !bytes.Equal(fresh.original, fresh.updated) {
		if _, err = fresh.Apply(); err != nil {
			return err
		}
	}
	if t.remove {
		return otelKeyDelete(t.agent)
	}
	// An unchanged file that others can read is narrowed in place.
	if t.ownerOnly() && looseMode(path) {
		if err := os.Chmod(path, 0o600); err != nil {
			return planFileError(path, err)
		}
	}
	return nil
}

// currentContent reports whether the agent's own settings already send to
// Bronto (or the configured ingestion endpoint), and whether they send content.
func currentContent(agent, endpoint string) (configured, on bool, err error) {
	ours := otelEdit{endpoint: endpoint}.ours
	path, err := telemetryPath(agent)
	if err != nil {
		return false, false, err
	}
	b, _, _, err := readPlanFile(path)
	if err != nil {
		return false, false, err
	}
	if agent == "codex" {
		var doc map[string]any
		_ = toml.Unmarshal(b, &doc)
		ot, _ := doc["otel"].(map[string]any)
		return ours(exporterEndpoint(ot["exporter"])), ot["log_user_prompt"] == true, nil
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	_ = json.Unmarshal(b, &doc)
	return ours(doc.Env["OTEL_EXPORTER_OTLP_ENDPOINT"]), doc.Env["OTEL_LOG_USER_PROMPTS"] == "1", nil
}

const contentQuestion = "Also send prompts, responses and tool output? They can contain code and secrets. [y/N]: "

// chooseContent: --content or --content=false decides; otherwise an existing
// Bronto setup keeps its choice, and a new one is asked in a terminal (No by
// default) and left off elsewhere.
func chooseContent(flagSet, flag, configured, current, interactive bool, ask func() (bool, error)) (bool, error) {
	switch {
	case flagSet:
		return flag, nil
	case configured:
		return current, nil
	case interactive:
		return ask()
	}
	return false, nil
}
