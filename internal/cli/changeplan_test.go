package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/spf13/cobra"
)

func TestChangePlanConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, input         string
		tty, yes, dry, want bool
		code                string
	}{
		{name: "terminal CRLF", input: "Y\r\n", tty: true, want: true},
		{name: "terminal yes", input: "y\n", tty: true, want: true},
		{name: "terminal no", input: "n\n", tty: true},
		{name: "terminal default", input: "\n", tty: true},
		{name: "terminal EOF", tty: true},
		{name: "yes flag", yes: true, want: true},
		{name: "no terminal", code: "usage_confirmation_required"},
		{name: "dry run", dry: true},
		{name: "dry run with yes", dry: true, yes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := stdinIsTTY
			stdinIsTTY = func() bool { return tc.tty }
			t.Cleanup(func() { stdinIsTTY = old })
			var out, prompt bytes.Buffer
			app := &App{Stdout: &out, Stderr: &prompt, StdoutIsTTY: tc.tty, DryRun: tc.dry}
			cmd := &cobra.Command{}
			cmd.SetIn(strings.NewReader(tc.input))
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(`{"v":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := prepareFileChange(fileChange{File: path, Action: "replace", Before: "old", After: "new", Note: "endpoint"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(`{"v":2}`), nil })
			if err != nil {
				t.Fatal(err)
			}
			plan := changePlan{Changes: []fileChange{f.Change}}
			ok, err := plan.Confirm(cmd, app, tc.yes)
			if ok != tc.want || codeOf(err) != tc.code {
				t.Fatalf("got %v, %v", ok, err)
			}
			if tc.code != "" {
				var ce *clierr.Error
				if !errors.As(err, &ce) {
					t.Fatalf("expected typed error: %v", err)
				}
				if ce.ExitCode() != 2 || ce.Hint != "show this plan to the user, then rerun with --yes" {
					t.Fatalf("error: %#v", ce)
				}
			}
			if ok {
				if _, err := f.Apply(); err != nil {
					t.Fatal(err)
				}
			}
			got, readErr := os.ReadFile(path)
			want := `{"v":1}`
			if tc.want {
				want = `{"v":2}`
			}
			if readErr != nil || string(got) != want {
				t.Fatalf("contents %s: %v", got, readErr)
			}
			backups, _ := filepath.Glob(path + ".bak-*")
			if (len(backups) > 0) != tc.want {
				t.Fatalf("backups: %v", backups)
			}
			if out.Len() == 0 {
				t.Fatal("missing plan")
			}
			if tc.tty && !strings.Contains(out.String(), "replaces your existing settings") {
				t.Fatal(out.String())
			}
			if (prompt.Len() > 0) != (tc.tty && !tc.yes && !tc.dry) {
				t.Fatalf("prompt: %q", prompt.String())
			}
		})
	}
}

func TestChangePlanJSONAndNoop(t *testing.T) {
	var out bytes.Buffer
	app := &App{Stdout: &out, Stderr: &bytes.Buffer{}, OutputFlag: "json"}
	plan := changePlan{Changes: []fileChange{{File: "config", Action: "none", Before: "same", After: "same", Note: "unchanged"}}}
	ok, err := plan.Confirm(&cobra.Command{}, app, false)
	if err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	var got changePlan
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Changes) != 1 || !reflect.DeepEqual(got.Changes[0], plan.Changes[0]) {
		t.Fatalf("%s", out.Bytes())
	}
}

func jsonConfig(b []byte) error { var v map[string]any; return json.Unmarshal(b, &v) }

func TestPlannedFileWrite(t *testing.T) {
	for _, tc := range []struct {
		name, old, next          string
		exists, invalid, changed bool
	}{
		{"CRLF", "{\r\n\"v\":1\r\n}", "{\r\n\"v\":2\r\n}", true, false, true},
		{"replace", `{"v":1}`, `{"v":2}`, true, false, true},
		{"remove", `{"v":1}`, `{}`, true, false, true},
		{"add", "", `{"v":1}`, false, false, true},
		{"unchanged", `{"v":1}`, `{"v":1}`, true, false, false},
		{"invalid old", `{`, `{}`, true, true, false},
		{"invalid new", `{}`, `{`, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if tc.exists {
				if err := os.WriteFile(path, []byte(tc.old), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f, err := prepareFileChange(fileChange{File: path, Action: "replace", Before: "redacted old", After: "redacted new"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(tc.next), nil })
			if tc.invalid {
				if codeOf(err) != "config_parse_error" {
					t.Fatalf("%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			backup, err := f.Apply()
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != tc.next {
				t.Fatalf("%s %v", got, err)
			}
			if (backup != "") != (tc.exists && tc.changed) {
				t.Fatalf("backup %q", backup)
			}
			if backup != "" {
				b, err := os.ReadFile(backup)
				if err != nil || string(b) != tc.old {
					t.Fatalf("backup %s %v", b, err)
				}
				if !strings.HasPrefix(backup, path+".bak-") {
					t.Fatal(backup)
				}
			}
			if !tc.changed && f.Change.Action != "none" {
				t.Fatal(f.Change)
			}
		})
	}
}

// Two changes to one file in the same clock tick, which Windows' coarse clock
// makes common, each keep their own backup.
func TestPlannedFileBackupsInOneClockTick(t *testing.T) {
	old := timeNow
	frozen := time.Date(2026, 12, 3, 16, 55, 23, 0, time.UTC)
	timeNow = func() time.Time { return frozen }
	t.Cleanup(func() { timeNow = old })
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var backups []string
	for _, next := range []string{`{"v":2}`, `{"v":3}`} {
		f, err := prepareFileChange(fileChange{File: path, Action: "replace"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(next), nil })
		if err != nil {
			t.Fatal(err)
		}
		backup, err := f.Apply()
		if err != nil {
			t.Fatal(err)
		}
		backups = append(backups, backup)
	}
	if backups[0] == backups[1] {
		t.Fatalf("same backup twice: %q", backups[0])
	}
	for i, want := range []string{`{"v":1}`, `{"v":2}`} {
		if b, err := os.ReadFile(backups[i]); err != nil || string(b) != want {
			t.Fatalf("backup %d: %s %v", i, b, err)
		}
	}
}

func TestPlannedFileRefusesStalePlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := prepareFileChange(fileChange{File: path, Action: "replace"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(`{"v":1}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"external":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Apply(); codeOf(err) != "config_changed" {
		t.Fatalf("%v", err)
	}
	backups, _ := filepath.Glob(path + ".bak-*")
	if len(backups) != 0 {
		t.Fatal(backups)
	}
}

func TestChangePlanRejectsHiddenOrInvalidChanges(t *testing.T) {
	for _, tc := range []struct {
		name, format, action string
		filter               bool
		code                 string
	}{
		{"invalid action", "json", "oops", false, "config_invalid_plan"},
		{"filtered plan", "json", "replace", true, "usage_invalid_flags"},
		{"unsupported output", "csv", "replace", false, "usage_invalid_flags"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, OutputFlag: tc.format}
			if tc.filter {
				app.FieldFilter = []string{"file"}
			}
			ok, err := (changePlan{Changes: []fileChange{{Action: tc.action}}}).Confirm(&cobra.Command{}, app, true)
			if ok || codeOf(err) != tc.code {
				t.Fatalf("%v %v", ok, err)
			}
		})
	}
}

func TestPlannedFileJSONContainsNoContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	f, err := prepareFileChange(fileChange{File: path, Action: "add", After: "redacted"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(`{"secret":"never-print"}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "never-print") {
		t.Fatal("file bytes leaked")
	}
}

func TestPlannedFileMissingThenCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	f, err := prepareFileChange(fileChange{File: path, Action: "add"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(`{}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Apply(); codeOf(err) != "config_changed" {
		t.Fatalf("%v", err)
	}
}

func TestPlannedFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "settings.json")
	f, err := prepareFileChange(fileChange{File: path, Action: "add"}, jsonConfig, func([]byte) ([]byte, error) { return []byte(`{}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Apply(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	if runtime.GOOS == "windows" && info.Mode().Perm()&0200 == 0 {
		t.Fatal("config must be writable")
	}
}

func TestChangePlanNewFileWithoutEmptyArrow(t *testing.T) {
	var out bytes.Buffer
	p := changePlan{Changes: []fileChange{{File: "metadata.json", Action: "add", After: "account reference"}}}
	_, err := p.Confirm(&cobra.Command{}, &App{Stdout: &out, OutputFlag: "table", DryRun: true}, false)
	if err != nil || !strings.Contains(out.String(), "added: account reference") || strings.Contains(out.String(), "→") {
		t.Fatal(out.String(), err)
	}
}
