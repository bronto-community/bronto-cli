package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The agent runs the headers helper through a shell, so a path character the
// shell reads as syntax (a pipe, a quote, a space) must reach the program as
// part of the path. Running the command through sh proves it, for the
// executable and for the credentials directory alike.
func TestHeadersHelperSurvivesTheShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	old := brontoExecutable
	t.Cleanup(func() { brontoExecutable = old })
	for _, name := range []string{"bronto|prod", "bronto<in>out", `bronto|prod it's "here"`} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(dir, "bronto")
		// Prints each argument on its own line, so the test sees how sh split them.
		if err := os.WriteFile(exe, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"), 0o700); err != nil { // #nosec G306 -- an executable test script
			t.Fatal(err)
		}
		brontoExecutable = func() (string, error) { return exe, nil }
		helperRunsInShell(t, dir)
	}
}

func helperRunsInShell(t *testing.T, dir string) {
	t.Helper()
	for _, configDir := range []string{"", filepath.Join(dir, "config|$HOME")} {
		t.Setenv("BRONTO_CONFIG_DIR", configDir)
		cmd, err := headersHelperCommand("codex")
		if err != nil {
			t.Fatal(err)
		}
		if !isOurHeadersHelper(cmd, "codex") || isOurHeadersHelper(cmd, "claude-code") {
			t.Fatalf("not recognized as ours: %s", cmd)
		}
		out, err := exec.Command("sh", "-c", cmd).Output() // #nosec G204 -- the command under test
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		want := []string{"setup", "headers", "codex"}
		if configDir != "" {
			want = append(want, "--config-dir", configDir)
		}
		if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("%s\nran with %q, want %q", cmd, got, want)
		}
	}
}

// cmd.exe drops ^ and expands %NAME% even inside double quotes: such a path is
// refused before any setting is written, and any other path is quoted.
func TestHeadersHelperWindowsPaths(t *testing.T) {
	old, oldGOOS := brontoExecutable, helperGOOS
	t.Cleanup(func() { brontoExecutable, helperGOOS = old, oldGOOS })
	helperGOOS = "windows"
	t.Setenv("BRONTO_CONFIG_DIR", "")
	for _, exe := range []string{`C:\tools^dev\bronto.exe`, `C:\%TEMP%\bronto.exe`} {
		brontoExecutable = func() (string, error) { return exe, nil }
		if _, err := headersHelperCommand("codex"); codeOf(err) != "config_io_error" {
			t.Fatalf("%s: %v", exe, err)
		}
	}
	brontoExecutable = func() (string, error) { return `C:\Program Files (x86)\bronto\bronto.exe`, nil }
	cmd, err := headersHelperCommand("codex")
	if err != nil || cmd != `"C:\Program Files (x86)\bronto\bronto.exe" setup headers codex` {
		t.Fatalf("%q %v", cmd, err)
	}
}

// Without a keychain (an agent's sandbox), the key goes in the credentials
// file and the helper reads it there only: an older key still in the
// keychain, which the agent itself can reach, must not be sent instead.
func TestHeadersHelperWithoutAKeychainReadsTheFileOnly(t *testing.T) {
	oldExe, oldGOOS, oldKC := brontoExecutable, helperGOOS, otelKeychain
	t.Cleanup(func() {
		brontoExecutable, helperGOOS, otelKeychain = oldExe, oldGOOS, oldKC
		delete(fakeKeychain, "claude-code")
		delete(fakeKeyFile, "claude-code")
	})
	helperGOOS = "linux"
	t.Setenv("BRONTO_CONFIG_DIR", "")
	brontoExecutable = func() (string, error) { return "/usr/local/bin/bronto", nil }

	otelKeychain = func() bool { return true }
	with, _ := headersHelperCommand("claude-code")
	otelKeychain = func() bool { return false }
	without, err := headersHelperCommand("claude-code")
	if err != nil || with != "'/usr/local/bin/bronto' setup headers claude-code" ||
		without != "'/usr/local/bin/bronto' setup headers claude-code --key-store file" {
		t.Fatalf("with a keychain %q, without %q, %v", with, without, err)
	}
	if !isOurHeadersHelper(without, "claude-code") {
		t.Fatal("the file-store helper isn't recognised as setup's own")
	}

	fakeKeychain["claude-code"] = "older-key"
	fakeKeyFile["claude-code"] = "new-key"
	out := new(strings.Builder)
	cmd := newSetupHeadersCmd()
	cmd.SetArgs([]string{"claude-code", "--key-store", "file"})
	cmd.SetOut(out)
	if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), `"new-key"`) {
		t.Fatalf("%v: %s", err, out)
	}
}

// The helper reads the fallback credentials file setup wrote to, even when the
// agent runs it without setup's BRONTO_CONFIG_DIR.
func TestSetupHeadersReadsTheConfigDirItWasGiven(t *testing.T) {
	old := otelKeyLoad
	t.Cleanup(func() { otelKeyLoad = old })
	var seen string
	otelKeyLoad = func(string) (string, error) {
		seen = os.Getenv("BRONTO_CONFIG_DIR")
		return "secret", nil
	}
	t.Setenv("BRONTO_CONFIG_DIR", "")
	cmd := newSetupHeadersCmd()
	cmd.SetArgs([]string{"codex", "--config-dir", "/custom"})
	cmd.SetOut(new(strings.Builder))
	if err := cmd.Execute(); err != nil || seen != "/custom" {
		t.Fatalf("%v, read from %q", err, seen)
	}
}
