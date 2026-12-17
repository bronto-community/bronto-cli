package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bronto-community/bronto-cli/internal/instrument"
)

// The last-setup record: what the last bronto setup app, compose or
// cluster set up, so bronto setup verify without flags checks those
// services. It lives next to the CLI's config, at
// <config dir>/bronto/last-setup.json (BRONTO_CONFIG_DIR, else the OS
// user config directory), holds no secrets, and its top-level fields are
// replaced by each run that applies a plan (never by --dry-run). Under
// "targets" it keeps each target's manifest (setupmanifest.go): what
// setup created or changed there, for reruns and --undo.

const lastSetupFile = "last-setup.json"

// lastSetup is the record.
type lastSetup struct {
	Kind instrument.TargetKind `json:"kind"`
	// Target is the absolute path of the directory or compose file, or the
	// kube context ("" is the context that was current).
	Target   string   `json:"target"`
	Services []string `json:"services"`
	// GenAIServices are those of Services expected to send GenAI spans:
	// an agent framework or LLM client was found in them.
	GenAIServices []string  `json:"genai_services,omitempty"`
	AppliedAt     time.Time `json:"applied_at"`
	Profile       string    `json:"profile,omitempty"`
	Region        string    `json:"region,omitempty"`
	// Collection is the service.namespace the plan set (the log
	// collection), when it set one.
	Collection string `json:"collection,omitempty"`
	// RunID is set only by the hidden --run-id (CI).
	RunID string `json:"run_id,omitempty"`
	// Targets are the per-target manifests, by "<kind> <target>".
	Targets map[string]*setupManifest `json:"targets,omitempty"`
}

// label is the record's target for a report: "compose /src/app/compose.yaml".
func (r lastSetup) label() string {
	t := r.Target
	if t == "" && r.Kind == instrument.KindCluster {
		t = "(current context)"
	}
	return string(r.Kind) + " " + t
}

func lastSetupPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bronto", lastSetupFile), nil
}

func writeLastSetup(r lastSetup) error {
	path, err := lastSetupPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), lastSetupFile+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// readLastSetup returns the record, or nil when there is none.
func readLastSetup() (*lastSetup, error) {
	path, err := lastSetupPath()
	if err != nil {
		return nil, nil //nolint:nilerr // no config dir: no record
	}
	b, err := os.ReadFile(path) // #nosec G304 -- fixed file under the user's config dir
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r lastSetup
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// saveSetupRecord records a plan that was just applied; failing to write
// it is a warning, not an error: the setup itself worked.
func saveSetupRecord(app *App, p instrument.Plan, appliedAt time.Time) lastSetup {
	r := lastSetup{
		Kind: p.Target.Kind, Target: p.Target.Location, Services: append([]string{}, p.Verify.Services...),
		GenAIServices: append([]string(nil), p.Verify.GenAIServices...),
		AppliedAt:     appliedAt.UTC().Truncate(time.Second), Region: regionOf(app),
		Collection: p.Export.ServiceNamespace, RunID: p.RunID,
	}
	if r.Services == nil {
		r.Services = []string{}
	}
	if v, ok := app.Config.Get("profile"); ok {
		r.Profile = v.Val
	}
	if r.Kind != instrument.KindCluster {
		if abs, err := filepath.Abs(r.Target); err == nil {
			r.Target = abs
		}
	}
	// Keep the per-target manifests.
	if old, err := readLastSetup(); err == nil && old != nil {
		r.Targets = old.Targets
	}
	if err := writeLastSetup(r); err != nil {
		app.Notef("! couldn't record this setup for bronto setup verify: %v\n", err)
	}
	return r
}
