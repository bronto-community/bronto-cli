package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	old := stdoutIsTTY
	stdoutIsTTY = func() bool { return true }
	t.Cleanup(func() { stdoutIsTTY = old })

	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "bronto ") {
		t.Fatalf("human version output = %q", out.String())
	}

	out.Reset()
	root = NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"version", "-o", "json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	var v map[string]string
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v["version"] == "" {
		t.Fatalf("json version output = %q err=%v", out.String(), err)
	}
}

// TestVersionCSV pins that version -o csv renders a CSV row like every
// other single-record command instead of printing the human text.
func TestVersionCSV(t *testing.T) {
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"version", "-o", "csv"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "commit,date,version\n") {
		t.Fatalf("version -o csv = %q", out.String())
	}
}

// runVersion runs `bronto version` with args and the given stdout TTY state.
func runVersion(t *testing.T, tty bool, args ...string) string {
	t.Helper()
	old := stdoutIsTTY
	stdoutIsTTY = func() bool { return tty }
	t.Cleanup(func() { stdoutIsTTY = old })
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(append([]string{"version"}, args...))
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestVersionVerboseTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	got := runVersion(t, true, "--verbose", "--profile", "default", "--region", "us")
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 lines, got %q", got)
	}
	for i, art := range mascotMini {
		if !strings.HasPrefix(lines[i], art) {
			t.Errorf("line %d = %q, want the mascot %q first", i, lines[i], art)
		}
	}
	if strings.Contains(got, "\x1b[") {
		t.Errorf("NO_COLOR output has escapes: %q", got)
	}
	for _, want := range []string{"bronto ", runtime.Version(), "profile default · region us · https://api.us.bronto.io", "(not created yet)"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func TestVersionVerboseColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("COLORTERM", "")
	got := runVersion(t, true, "--verbose")
	if !strings.HasPrefix(got, "\x1b[38;5;220m"+mascotMini[0]+mascotReset) {
		t.Fatalf("colored output = %q", got)
	}
}

// TestVersionVerboseNoMascot pins that the mascot only shows on a terminal:
// piped or quiet table output, and JSON, are plain.
func TestVersionVerboseNoMascot(t *testing.T) {
	for _, tc := range []struct {
		tty  bool
		args []string
	}{
		{false, []string{"--verbose", "-o", "table"}},
		{true, []string{"--verbose", "--quiet"}},
	} {
		got := runVersion(t, tc.tty, tc.args...)
		if !strings.HasPrefix(got, "bronto ") || strings.Contains(got, "█") {
			t.Errorf("%v (tty=%v) = %q", tc.args, tc.tty, got)
		}
	}

	var v map[string]any
	got := runVersion(t, true, "--verbose", "-o", "json", "--region", "us")
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"go": runtime.Version(), "os": runtime.GOOS, "region": "us",
		"api_url": "https://api.us.bronto.io", "config_file_exists": false} {
		if v[k] != want {
			t.Errorf("json %s = %v, want %v", k, v[k], want)
		}
	}
}

// TestVersionVerboseBrokenConfig pins that a config that can't be loaded is
// reported in the output rather than failing the command.
func TestVersionVerboseBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, ".bronto.toml"), []byte("api_key = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runVersion(t, false, "--verbose", "-o", "table")
	if !strings.Contains(got, "config can't be read") || strings.Contains(got, "profile ") {
		t.Fatalf("broken config output = %q", got)
	}
}
