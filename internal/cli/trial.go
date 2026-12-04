package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
)

// A trial is a time-boxed setup: telemetry goes to Bronto until it ends,
// then the agent's earlier telemetry settings come back. Nothing runs in the
// background: the agent runs the headers helper on its own schedule, and the
// first run after the end puts the settings back. bronto setup remove ends a
// trial at once.

const (
	defaultTrial = 30 * 24 * time.Hour
	minTrial     = time.Minute
	maxTrial     = 90 * 24 * time.Hour
	// A key outlives a short trial: the helper stops handing it out at the end.
	minTrialKeyTTL = time.Hour
)

// trialState is what a trial changed, kept in the CLI's config directory.
type trialState struct {
	Agent    string `json:"agent"`
	Settings string `json:"settings"` // the agent's settings file
	Endpoint string `json:"endpoint"` // where the trial sends
	EndsAt   int64  `json:"ends_at"`  // Unix seconds
	// Claude Code: each setting the trial changed, as it was (null: absent),
	// and as the trial set it.
	Env           map[string]*string `json:"env,omitempty"`
	Applied       map[string]*string `json:"env_applied,omitempty"`
	Helper        *string            `json:"otel_headers_helper,omitempty"`
	HelperChanged bool               `json:"otel_headers_helper_changed,omitempty"`
	AppliedHelper *string            `json:"otel_headers_helper_applied,omitempty"`
	// Codex: the [otel] table as it was, and as the trial set it, as TOML
	// ("" when there was none).
	OTel        string `json:"otel,omitempty"`
	OTelApplied string `json:"otel_applied,omitempty"`
}

func (s trialState) ends() time.Time { return time.Unix(s.EndsAt, 0) }

// parseTrial reads --trial: a number of days ("30d"), or a Go duration
// ("12h", "5m").
func parseTrial(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if days, ok := strings.CutSuffix(v, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(n) * 24 * time.Hour
	}
	if err != nil || d < minTrial || d > maxTrial {
		return 0, clierr.New("usage_invalid_flags", fmt.Sprintf("--trial %q is not a length between 1m and 90d", v)).
			WithHint("For example --trial 30d, --trial 12h or --trial 5m.")
	}
	return d, nil
}

func trialsPath() (string, error) {
	dir := os.Getenv("BRONTO_CONFIG_DIR")
	if dir == "" {
		d, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = d
	}
	return filepath.Join(dir, "bronto", "trials.json"), nil
}

// loadTrials reads every trial on this machine, keyed like the agent's key.
func loadTrials() (map[string]trialState, error) {
	path, err := trialsPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path) // #nosec G304 -- the CLI's own config directory
	if errors.Is(err, os.ErrNotExist) {
		return map[string]trialState{}, nil
	}
	if err != nil {
		return nil, planFileError(path, err)
	}
	m := map[string]trialState{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, clierr.New("config_parse_error", path+" does not parse; delete it to forget the trials it records")
	}
	return m, nil
}

// saveTrials writes the trials file owner-only, replacing it in one step.
func saveTrials(m map[string]trialState) error {
	path, err := trialsPath()
	if err != nil {
		return err
	}
	if len(m) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return planFileError(path, err)
		}
		return nil
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return planFileError(dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".trials-*")
	if err != nil {
		return planFileError(path, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return planFileError(path, err)
	}
	_, werr := tmp.Write(append(b, '\n'))
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return planFileError(path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return planFileError(path, err)
	}
	return nil
}

func activeTrial(agent string) (trialState, bool, error) {
	m, err := loadTrials()
	if err != nil {
		return trialState{}, false, err
	}
	s, ok := m[otelKeyAccount(agent)]
	return s, ok, nil
}

// captureTrial records the telemetry settings a trial's edit changes, from
// the file before (old) and after (updated) it: each as it was, and as the
// trial set it, so ending the trial puts back only what still has the
// trial's value.
func captureTrial(agent string, old, updated []byte) (trialState, error) {
	s := trialState{Agent: agent}
	if agent == "codex" {
		var err error
		if s.OTel, err = codexOTelTOML(old); err != nil {
			return s, err
		}
		return s, s.setApplied(agent, updated)
	}
	before, beforeHelper, err := claudeTelemetry(old)
	if err != nil {
		return s, err
	}
	after, afterHelper, err := claudeTelemetry(updated)
	if err != nil {
		return s, err
	}
	s.Env = map[string]*string{}
	for k := range mergeKeys(before, after) {
		b, hadB := before[k]
		a, hadA := after[k]
		if hadB == hadA && b == a {
			continue
		}
		s.Env[k] = nil
		if hadB {
			s.Env[k] = &b
		}
	}
	if string(beforeHelper) != string(afterHelper) {
		s.HelperChanged = true
		s.Helper = helperValue(beforeHelper)
	}
	return s, s.setApplied(agent, updated)
}

// extendTrial is an ongoing trial s rerun with --trial: settings it changes
// for the first time are recorded as they were, and every recorded setting's
// trial value is taken from the file now (updated).
func extendTrial(agent string, s trialState, old, updated []byte) (trialState, error) {
	n, err := captureTrial(agent, old, updated)
	if err != nil {
		return s, err
	}
	if agent == "claude-code" {
		if s.Env == nil {
			s.Env = map[string]*string{}
		}
		for k, v := range n.Env {
			if _, ok := s.Env[k]; !ok {
				s.Env[k] = v
			}
		}
		if !s.HelperChanged && n.HelperChanged {
			s.HelperChanged, s.Helper = true, n.Helper
		}
	}
	return s, s.setApplied(agent, updated)
}

// setApplied records the trial's own values from the settings it wrote.
func (s *trialState) setApplied(agent string, updated []byte) error {
	if agent == "codex" {
		var err error
		s.OTelApplied, err = codexOTelTOML(updated)
		return err
	}
	env, helper, err := claudeTelemetry(updated)
	if err != nil {
		return err
	}
	s.Applied = map[string]*string{}
	for k := range s.Env {
		s.Applied[k] = nil
		if v, ok := env[k]; ok {
			s.Applied[k] = &v
		}
	}
	if s.HelperChanged {
		s.AppliedHelper = helperValue(helper)
	}
	return nil
}

func helperValue(raw json.RawMessage) *string {
	if raw == nil {
		return nil
	}
	var h string
	_ = json.Unmarshal(raw, &h)
	return &h
}

func sameValue(cur *string, want *string) bool {
	return cur == nil && want == nil || cur != nil && want != nil && *cur == *want
}

// codexOTelTOML is the [otel] table of a Codex config as TOML ("" if none).
func codexOTelTOML(b []byte) (string, error) {
	var doc map[string]any
	if len(b) > 0 && toml.Unmarshal(b, &doc) != nil {
		return "", clierr.New("config_parse_error", "invalid Codex TOML")
	}
	ot, ok := doc["otel"]
	if !ok {
		return "", nil
	}
	out, err := toml.Marshal(map[string]any{"otel": ot})
	return string(out), err
}

func codexOTelTable(s string) (map[string]any, error) {
	var doc map[string]any
	if toml.Unmarshal([]byte(s), &doc) != nil {
		return nil, clierr.New("config_parse_error", "the trial's saved Codex settings do not parse")
	}
	ot, _ := doc["otel"].(map[string]any)
	return ot, nil
}

// usesOurHelper reports whether an agent's settings read its key through
// bronto setup headers.
func usesOurHelper(b []byte, agent string) bool {
	if agent == "codex" {
		var doc map[string]any
		if toml.Unmarshal(b, &doc) != nil {
			return false
		}
		ot, _ := doc["otel"].(map[string]any)
		h, _ := ot["headers_helper"].(string)
		return isOurHeadersHelper(h, agent)
	}
	_, raw, err := claudeTelemetry(b)
	h := helperValue(raw)
	return err == nil && h != nil && isOurHeadersHelper(*h, agent)
}

func mergeKeys(a, b map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func claudeTelemetry(b []byte) (map[string]string, json.RawMessage, error) {
	env := map[string]string{}
	if len(b) == 0 {
		return env, nil, nil
	}
	doc, err := jsonObject(b)
	if err != nil {
		return nil, nil, err
	}
	if raw, ok := doc["env"]; ok {
		if json.Unmarshal(raw, &env) != nil || env == nil {
			return nil, nil, clierr.New("config_parse_error", "env must be an object of strings")
		}
	}
	return env, doc["otelHeadersHelper"], nil
}

// trialStillSends reports whether the settings still send where the trial
// set them to: if someone changed them since, ending the trial leaves them be.
func trialStillSends(agent string, b []byte, s trialState) bool {
	e := otelEdit{agent: agent, endpoint: s.Endpoint}
	if agent == "codex" {
		var doc map[string]any
		if toml.Unmarshal(b, &doc) != nil {
			return false
		}
		ot, _ := doc["otel"].(map[string]any)
		return e.ours(exporterEndpoint(ot["exporter"]))
	}
	env, _, err := claudeTelemetry(b)
	return err == nil && e.ours(env["OTEL_EXPORTER_OTLP_ENDPOINT"])
}

// restoreTrial puts back the telemetry settings a trial replaced, each only
// while it still has the value the trial gave it: one changed since is kept.
// Settings that no longer send where the trial set them are returned
// unchanged.
func restoreTrial(agent string, b []byte, s trialState) ([]byte, error) {
	if !trialStillSends(agent, b, s) {
		return b, nil
	}
	if agent == "codex" {
		doc := map[string]any{}
		if toml.Unmarshal(b, &doc) != nil {
			return nil, clierr.New("config_parse_error", "invalid Codex TOML")
		}
		prev, err := codexOTelTable(s.OTel)
		if err != nil {
			return nil, err
		}
		applied, err := codexOTelTable(s.OTelApplied)
		if err != nil {
			return nil, err
		}
		cur, _ := doc["otel"].(map[string]any)
		ot := map[string]any{}
		for k, v := range cur {
			ot[k] = v
		}
		for k := range mergeAnyKeys(prev, applied) {
			if !reflect.DeepEqual(cur[k], applied[k]) {
				continue
			}
			if v, ok := prev[k]; ok {
				ot[k] = v
			} else {
				delete(ot, k)
			}
		}
		return setCodexOTelTable(b, doc, ot)
	}
	doc, err := jsonObject(b)
	if err != nil {
		return nil, err
	}
	env, rawHelper, err := claudeTelemetry(b)
	if err != nil {
		return nil, err
	}
	for k, prev := range s.Env {
		var cur *string
		if v, ok := env[k]; ok {
			cur = &v
		}
		if !sameValue(cur, s.Applied[k]) {
			continue
		}
		if prev == nil {
			delete(env, k)
		} else {
			env[k] = *prev
		}
	}
	if len(env) == 0 {
		delete(doc, "env")
	} else {
		doc["env"], _ = json.Marshal(env)
	}
	if s.HelperChanged && sameValue(helperValue(rawHelper), s.AppliedHelper) {
		if s.Helper == nil {
			delete(doc, "otelHeadersHelper")
		} else {
			doc["otelHeadersHelper"], _ = json.Marshal(*s.Helper)
		}
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	if sameJSONBytes(b, out) {
		return b, nil
	}
	return append(out, '\n'), nil
}

func mergeAnyKeys(a, b map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// endTrial puts back the settings a trial replaced, forgets the trial and its
// key, and says what it did. No trial: nothing to do.
func endTrial(agent string) (string, error) {
	m, err := loadTrials()
	if err != nil {
		return "", err
	}
	account := otelKeyAccount(agent)
	s, ok := m[account]
	if !ok {
		return "", nil
	}
	msg := "The Bronto trial for " + agent + " ended: its telemetry settings in " + s.Settings + " are back as they were."
	f, err := prepareFileChange(fileChange{File: s.Settings, Action: "replace", Before: "Bronto trial telemetry", After: "your earlier telemetry settings"},
		configValidator(agent), func(b []byte) ([]byte, error) {
			if !trialStillSends(agent, b, s) {
				msg = "The Bronto trial for " + agent + " ended. Its telemetry settings had been changed since, so they were left as they are."
			}
			return restoreTrial(agent, b, s)
		})
	if err != nil {
		return "", err
	}
	if _, err := f.Apply(); err != nil {
		return "", err
	}
	if err := otelKeyDelete(agent); err != nil {
		return "", err
	}
	delete(m, account)
	return msg, saveTrials(m)
}
