package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMCPEditors(t *testing.T) {
	for _, agent := range []string{"claude-code", "cursor", "codex"} {
		t.Run(agent, func(t *testing.T) {
			old := []byte(`{"other":1,"mcpServers":{"other":{"url":"https://other"}}}`)
			if agent == "codex" {
				old = []byte("# keep\nmodel = 'x'\n[mcp_servers.other]\nurl = 'https://other'\n")
			}
			added, c, err := editMCP(old, agent, "bronto-eu", "https://mcp.eu.bronto.io/mcp", false)
			if err != nil || c.Action != "add" {
				t.Fatalf("%s %v", c.Action, err)
			}
			same, c, err := editMCP(added, agent, "bronto-eu", "https://mcp.eu.bronto.io/mcp", false)
			if err != nil || c.Action != "none" || !bytes.Equal(added, same) {
				t.Fatalf("no-op %s %v", same, err)
			}
			replaced, c, err := editMCP(added, agent, "bronto-eu", "https://mcp.us.bronto.io/mcp", false)
			if err != nil || c.Action != "replace" || !strings.Contains(c.Before, "eu.bronto") {
				t.Fatalf("%+v %v", c, err)
			}
			removed, c, err := editMCP(replaced, agent, "bronto-eu", "", true)
			if err != nil || c.Action != "remove" || strings.Contains(string(removed), "bronto-eu") || !strings.Contains(string(removed), "https://other") {
				t.Fatalf("%s %v", removed, err)
			}
			again, c, err := editMCP(removed, agent, "bronto-eu", "", true)
			if err != nil || c.Action != "none" || !bytes.Equal(removed, again) {
				t.Fatalf("%s %v", again, err)
			}
		})
	}
}
func TestMCPJSONReordered(t *testing.T) {
	old := []byte(`{ "mcpServers": {"bronto-eu": {"url":"u", "type":"http"}}, "keep":42 }`)
	out, _, err := editMCP(old, "claude-code", "bronto-eu", "u", false)
	if err != nil || !bytes.Equal(old, out) {
		t.Fatalf("%s %v", out, err)
	}
}
func TestMCPTOMLReplaceInPlace(t *testing.T) {
	old := []byte("# keep\n[mcp_servers.'bronto.eu']\nurl = 'old'\n[mcp_servers.'bronto.eu'.headers]\nsecret='hidden'\n# inside removed table\n[mcp_servers.other]\n# other comment\nurl='other'\n")
	out, _, err := editMCP(old, "codex", "bronto.eu", "new", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(out), "# keep\n[mcp_servers.\"bronto.eu\"]") || !strings.Contains(string(out), "[mcp_servers.other]\n# other comment\nurl='other'\n") || strings.Contains(string(out), "hidden") {
		t.Fatal(string(out))
	}
}
func TestMCPInvalid(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		if _, _, err := editMCP([]byte("[broken"), agent, "n", "u", false); err == nil {
			t.Fatal(agent)
		}
	}
	for _, old := range []string{"", "null", `{"mcpServers":null}`, `{"mcpServers":[]}`} {
		if _, _, err := editMCP([]byte(old), "cursor", "n", "u", false); err == nil {
			t.Fatal(old)
		}
	}
}
func TestAgentConfigPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	custom := filepath.Join(t.TempDir(), "codex")
	if got := agentConfigPath(home, custom, "codex"); got != filepath.Join(custom, "config.toml") {
		t.Fatal(got)
	}
	if got := agentConfigPath(home, "", "claude-code"); got != filepath.Join(home, ".claude.json") {
		t.Fatal(got)
	}
	claudeDir := filepath.Join(t.TempDir(), "claude")
	if got := agentConfigPath(home, claudeDir, "claude-code"); got != filepath.Join(claudeDir, ".claude.json") {
		t.Fatal(got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", custom)
	if agentHomeOverride("claude-code") != claudeDir || agentHomeOverride("codex") != custom {
		t.Fatal("agentHomeOverride doesn't read the agent's own variable")
	}
}

func TestMCPLocalCommandNeverLoadsCredentials(t *testing.T) {
	oldLookup, oldHome := secretLookup, agentHomeDir
	secretLookup = func(string) (string, bool, error) {
		t.Fatal("credential lookup for local command")
		return "", false, nil
	}
	home := t.TempDir()
	agentHomeDir = func() (string, error) { return home, nil }
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Cleanup(func() { secretLookup = oldLookup; agentHomeDir = oldHome })
	for _, verb := range []string{"add", "remove", "print"} {
		root := NewRootCmd()
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs([]string{"mcp", verb, "claude-code", "--dry-run"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMCPSameURLKeepsAgentOptions(t *testing.T) {
	for _, agent := range []string{"claude-code", "cursor", "codex"} {
		old := []byte(`{"mcpServers":{"bronto-eu":{"url":"u","enabled":true}}}`)
		if agent == "codex" {
			old = []byte("[mcp_servers.bronto-eu]\nurl='u'\nstartup_timeout_sec=60\n")
		}
		next, change, err := editMCP(old, agent, "bronto-eu", "u", false)
		if err != nil || change.Action != "none" || !bytes.Equal(old, next) {
			t.Fatalf("%s: %s %v", agent, next, err)
		}
	}
}

func TestMCPCLIPlanAndConfirmation(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		for _, mode := range []string{"dry", "unconfirmed", "apply", "fallback", "noop", "failure", "remove"} {
			t.Run(agent+"/"+mode, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
				setAgentCLIs(t, true)
				oldHome, oldLook, oldRun := agentHomeDir, agentLookPath, runAgentMCP
				agentHomeDir = func() (string, error) { return home, nil }
				t.Setenv("CLAUDE_CONFIG_DIR", "")
				agentLookPath = func(s string) (string, error) {
					if mode == "fallback" {
						return "", os.ErrNotExist
					}
					return s, nil
				}
				calls := 0
				runAgentMCP = func(_ context.Context, _ string, argv []string) error {
					calls++
					if mode == "failure" {
						return errors.New("failed")
					}
					if argv[0] != "mcp" {
						t.Fatal(argv)
					}
					return nil
				}
				t.Cleanup(func() { agentHomeDir = oldHome; agentLookPath = oldLook; runAgentMCP = oldRun })
				path := agentConfigPath(home, agentHomeOverride(agent), agent)
				if mode == "noop" || mode == "remove" {
					b, _, err := editMCP(nil, agent, "test", "https://mcp.eu.bronto.io/mcp", false)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, b, 0600); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("BRONTO_MCP_URL", "https://mcp.eu.bronto.io/mcp")
				verb := "add"
				if mode == "remove" {
					verb = "remove"
				}
				args := []string{"mcp", verb, agent, "--name", "test", "-o", "json"}
				if mode == "dry" {
					args = append(args, "--dry-run")
				} else if mode != "unconfirmed" {
					args = append(args, "--yes")
				}
				var out, notes bytes.Buffer
				root := NewRootCmd()
				root.SetOut(&out)
				root.SetErr(&notes)
				root.SetArgs(args)
				err := root.Execute()
				// Only Claude Code's changes go through its CLI; Codex's are
				// always a file edit.
				viaCLI := agent == "claude-code"
				if mode == "unconfirmed" || (mode == "failure" && viaCLI) {
					if err == nil {
						t.Fatal("expected error")
					}
				} else if err != nil {
					t.Fatal(err)
				}
				want := 0
				if viaCLI && (mode == "apply" || mode == "remove" || mode == "failure") {
					want = 1
				}
				if calls != want {
					t.Fatalf("calls %d want %d", calls, want)
				}
				note := strings.Contains(notes.String(), "After adding")
				if note != (mode == "apply" || mode == "fallback" || (mode == "failure" && !viaCLI)) {
					t.Fatalf("notes: %s", notes.String())
				}
				if mode == "fallback" || (!viaCLI && (mode == "apply" || mode == "remove")) {
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if has := strings.Contains(string(b), "mcp.eu.bronto.io"); has != (mode != "remove") {
						t.Fatalf("%s: file after %s: %s", agent, mode, b)
					}
				}
			})
		}
	}
}
func TestMCPCLIArguments(t *testing.T) {
	setAgentCLIs(t, true)
	old := agentLookPath
	agentLookPath = func(s string) (string, error) { return s, nil }
	t.Cleanup(func() { agentLookPath = old })
	for _, tc := range []struct {
		agent, verb string
		want        []string
	}{
		{"claude-code", "add", []string{"mcp", "add", "--transport", "http", "--scope", "user", "n", "u"}},
		{"claude-code", "remove", []string{"mcp", "remove", "--scope", "user", "n"}},
		{"codex", "add", nil},
		{"codex", "remove", nil},
	} {
		_, got := mcpCLI(tc.agent, tc.verb, "n", "u")
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatal(got)
		}
	}
}

// Claude Code rewrites ~/.claude.json while it runs: changes elsewhere in the
// file must not block applying the plan; a change to our entry must.
func TestMCPEntryUnchangedIgnoresUnrelatedRewrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude.json")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shown := `{"numStartups":1,"mcpServers":{"other":{"url":"https://other"},"bronto-eu":{"type":"http","url":"https://mcp.eu.bronto.io/mcp","headers":{"X-A":"1"}}}}`
	planned, err := mcpEntrySnapshot([]byte(shown), "claude-code", "bronto-eu")
	if err != nil || planned == "" {
		t.Fatal(planned, err)
	}
	write(`{"projects":{"/a":{}},"numStartups":7,"mcpServers":{"other":{"url":"https://changed"},"bronto-eu":{"headers":{"X-A":"1"},"url":"https://mcp.eu.bronto.io/mcp","type":"http"}}}`)
	if err := mcpEntryUnchanged(path, "claude-code", "bronto-eu", planned); err != nil {
		t.Fatalf("an unrelated rewrite blocked the change: %v", err)
	}
	for _, changed := range []string{
		`{"mcpServers":{"bronto-eu":{"type":"http","url":"https://elsewhere.example/mcp","headers":{"X-A":"1"}}}}`,
		// Same URL, but a header changed after the plan was shown.
		`{"mcpServers":{"bronto-eu":{"type":"http","url":"https://mcp.eu.bronto.io/mcp","headers":{"X-A":"2"}}}}`,
		`{"mcpServers":{"bronto-eu":{"type":"http","url":"https://mcp.eu.bronto.io/mcp"}}}`,
		`{"mcpServers":{}}`,
	} {
		write(changed)
		if err := mcpEntryUnchanged(path, "claude-code", "bronto-eu", planned); err == nil {
			t.Fatalf("a changed bronto-eu entry must require a fresh plan: %s", changed)
		}
	}
	// No entry when planned, and one appeared since.
	write(`{"mcpServers":{"bronto-eu":{"url":"https://x"}}}`)
	if err := mcpEntryUnchanged(path, "claude-code", "bronto-eu", ""); err == nil {
		t.Fatal("an entry that appeared after the plan must require a fresh plan")
	}
	// Codex: nested header tables are part of the entry.
	codex := "[mcp_servers.b]\nurl = 'https://mcp.eu.bronto.io/mcp'\n[mcp_servers.b.http_headers]\nX = '1'\n"
	p, err := mcpEntrySnapshot([]byte(codex), "codex", "b")
	if err != nil {
		t.Fatal(err)
	}
	if q, _ := mcpEntrySnapshot([]byte(strings.Replace(codex, "X = '1'", "X = '2'", 1)), "codex", "b"); p == q {
		t.Fatal("a Codex header change wasn't seen")
	}
}

// Replacing an entry with another URL must never leave the agent without it:
// it's one backed-up file write, not the agent CLI's remove and then add.
func TestMCPReplaceIsOneFileWrite(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		t.Run(agent, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("BRONTO_MCP_URL", "https://mcp.eu.bronto.io/mcp")
			oldHome, oldLook, oldRun := agentHomeDir, agentLookPath, runAgentMCP
			t.Cleanup(func() { agentHomeDir, agentLookPath, runAgentMCP = oldHome, oldLook, oldRun })
			agentHomeDir = func() (string, error) { return home, nil }
			agentLookPath = func(s string) (string, error) { return s, nil }
			runAgentMCP = func(_ context.Context, _ string, argv []string) error {
				t.Errorf("agent CLI called for a replacement: %v", argv)
				return nil
			}
			path := agentConfigPath(home, agentHomeOverride(agent), agent)
			old := `{"mcpServers":{"test":{"type":"http","url":"https://mcp.us.bronto.io/mcp"},"keep":{"url":"https://k"}}}`
			if agent == "codex" {
				old = "[mcp_servers.test]\nurl = 'https://mcp.us.bronto.io/mcp'\n[mcp_servers.keep]\nurl = 'https://k'\n"
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, notes bytes.Buffer
			root := NewRootCmd()
			root.SetOut(&out)
			root.SetErr(&notes)
			root.SetArgs([]string{"mcp", "add", agent, "--name", "test", "--yes", "-o", "json"})
			if err := root.Execute(); err != nil {
				t.Fatal(err, notes.String())
			}
			if !strings.Contains(out.String(), `"replace"`) {
				t.Fatalf("expected a replacement plan: %s", out.String())
			}
			b, _ := os.ReadFile(path)
			if !strings.Contains(string(b), "https://mcp.eu.bronto.io/mcp") || strings.Contains(string(b), "mcp.us.bronto.io") || !strings.Contains(string(b), "https://k") {
				t.Fatalf("replacement wrong: %s", b)
			}
			if backups, _ := filepath.Glob(path + ".bak-*"); len(backups) != 1 {
				t.Fatalf("want one backup, got %v", backups)
			}
		})
	}
}

func TestCheckMCPTarget(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		ok        bool
	}{
		{"bronto-eu", "https://mcp.eu.bronto.io/mcp", true},
		{"bronto_us-2", "https://mcp.us.bronto.io/mcp", true},
		{"local", "http://localhost:8080/mcp", true},
		{"local", "http://127.0.0.1:8080/mcp", true},
		{"local", "https://[::1]:8443/mcp", false}, // [ ] would be a shell glob in printed commands
		{"-bronto", "https://mcp.eu.bronto.io/mcp", false},
		{"", "https://mcp.eu.bronto.io/mcp", false},
		{"a&calc", "https://mcp.eu.bronto.io/mcp", false},
		{"a b", "https://mcp.eu.bronto.io/mcp", false},
		{"a%PATH%", "https://mcp.eu.bronto.io/mcp", false},
		{strings.Repeat("a", 65), "https://mcp.eu.bronto.io/mcp", false},
		{"bronto", "https://mcp.eu.bronto.io/mcp?x=1&y=2", false},
		{"bronto", "https://mcp.eu.bronto.io/mcp^&calc", false},
		{"bronto", `https://mcp.eu.bronto.io/"mcp`, false},
		{"bronto", "http://mcp.eu.bronto.io/mcp", false},
		{"bronto", "ftp://mcp.eu.bronto.io/mcp", false},
		{"bronto", "https:///mcp", false},
	} {
		if err := checkMCPTarget(tc.name, tc.url); (err == nil) != tc.ok {
			t.Errorf("checkMCPTarget(%q, %q) = %v, want ok %v", tc.name, tc.url, err, tc.ok)
		}
	}
}

// After an interactive Codex add, the CLI offers to run codex mcp login. With
// --yes (how agents and scripts run it) or a declined prompt it only prints
// the command, and a failed sign-in doesn't fail the add.
func TestMCPAddCodexOffersSignIn(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		yes         bool
		loginErr    error
		wantLogin   bool
		wantNote    string
	}{
		{name: "accept", input: "y\n\n", wantLogin: true},
		{name: "accept-explicit", input: "y\nyes\n", wantLogin: true},
		{name: "decline", input: "y\nn\n", wantNote: "After adding, run: codex mcp login test"},
		{name: "login-fails", input: "y\n\n", loginErr: errors.New("killed"), wantLogin: true, wantNote: "Sign-in didn't finish"},
		{name: "yes-flag", input: "", yes: true, wantNote: "After adding, run: codex mcp login test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			t.Setenv("BRONTO_MCP_URL", "https://mcp.eu.bronto.io/mcp")
			setAgentCLIs(t, true)
			oldHome, oldLook, oldRun, oldLogin, oldIn, oldOut := agentHomeDir, agentLookPath, runAgentMCP, runAgentLogin, stdinIsTTY, stdoutIsTTY
			t.Cleanup(func() {
				agentHomeDir, agentLookPath, runAgentMCP, runAgentLogin, stdinIsTTY, stdoutIsTTY = oldHome, oldLook, oldRun, oldLogin, oldIn, oldOut
			})
			agentHomeDir = func() (string, error) { return home, nil }
			agentLookPath = func(s string) (string, error) { return s, nil }
			runAgentMCP = func(context.Context, string, []string) error { return nil }
			stdinIsTTY = func() bool { return true }
			stdoutIsTTY = func() bool { return true }
			var login []string
			runAgentLogin = func(_ context.Context, _ string, argv []string) error {
				login = argv
				return tc.loginErr
			}
			args := []string{"mcp", "add", "codex", "--name", "test"}
			if tc.yes {
				args = append(args, "--yes")
			}
			var out, notes bytes.Buffer
			root := NewRootCmd()
			root.SetOut(&out)
			root.SetErr(&notes)
			root.SetIn(strings.NewReader(tc.input)) // both answers arrive at once
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatal(err, notes.String())
			}
			if tc.wantLogin != (login != nil) {
				t.Fatalf("login ran: %v, want %v; %s", login, tc.wantLogin, notes.String())
			}
			if login != nil && strings.Join(login, " ") != "mcp login test" {
				t.Fatal(login)
			}
			if !strings.Contains(notes.String(), tc.wantNote) {
				t.Fatalf("notes %q, want %q", notes.String(), tc.wantNote)
			}
			if tc.yes && strings.Contains(notes.String(), "Sign in to") {
				t.Fatal("--yes must not prompt")
			}
		})
	}
}

// Plans, errors and status must never show a token or password from a URL:
// they end up in terminal logs and agent transcripts.
func TestMCPURLsShownWithoutSecrets(t *testing.T) {
	for _, raw := range []string{
		"https://user:SECRET@mcp.example.com/mcp",
		"https://mcp.example.com/mcp?api_key=SECRET",
		"https://mcp.example.com/mcp#SECRET",
	} {
		if got := displayURL(raw); strings.Contains(got, "SECRET") || !strings.Contains(got, "mcp.example.com/mcp") {
			t.Errorf("displayURL(%q) = %q", raw, got)
		}
		if err := checkMCPTarget("bronto", raw); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("checkMCPTarget(%q) = %v", raw, err)
		}
	}
	// A replacement or removal plan shows the existing entry's URL.
	old := []byte(`{"mcpServers":{"b":{"url":"https://u:SECRET@mcp.example.com/mcp?api_key=SECRET"}}}`)
	for _, remove := range []bool{false, true} {
		_, c, err := editMCP(old, "claude-code", "b", "https://mcp.eu.bronto.io/mcp", remove)
		if err != nil || strings.Contains(c.Before+c.After+c.Note, "SECRET") {
			t.Errorf("remove=%v: plan shows a secret: %+v %v", remove, c, err)
		}
	}
	if s := inspectMCP(old, "claude-code", "b", "https://mcp.eu.bronto.io/mcp"); strings.Contains(s.URL, "SECRET") {
		t.Errorf("status shows a secret: %q", s.URL)
	}
}

func runMCP(t *testing.T, home string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	// A shell that exports OTEL_* (an agent session, a collector) must not
	// change what setup detects.
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "") // registers the restore
			_ = os.Unsetenv(k)
		}
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("BRONTO_MCP_URL", "https://mcp.eu.bronto.io/mcp")
	for k, v := range env {
		t.Setenv(k, v)
	}
	oldHome, oldLook := agentHomeDir, agentLookPath
	t.Cleanup(func() { agentHomeDir, agentLookPath = oldHome, oldLook })
	agentHomeDir = func() (string, error) { return home, nil }
	agentLookPath = func(string) (string, error) { return "", os.ErrNotExist }
	var out, notes bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&notes)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// A server that isn't a Bronto host has no default name: it must never take
// over bronto-eu.
func TestMCPNonBrontoHostNeedsName(t *testing.T) {
	env := map[string]string{"BRONTO_MCP_URL": "http://localhost:8080/mcp"}
	if _, err := runMCP(t, t.TempDir(), env, "mcp", "add", "cursor", "--yes"); err == nil || !strings.Contains(err.Error(), "default server name") {
		t.Fatalf("want a --name error, got %v", err)
	}
	if _, err := runMCP(t, t.TempDir(), env, "mcp", "add", "cursor", "--name", "bronto-local", "--yes"); err != nil {
		t.Fatal(err)
	}
}

// Printed commands must paste into cmd.exe as well as a POSIX shell.
func TestMCPPrintIsUnquoted(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex"} {
		out, err := runMCP(t, t.TempDir(), nil, "mcp", "print", agent, "-o", "json")
		if err != nil || strings.Contains(out, "'") || !strings.Contains(out, "bronto-eu") {
			t.Fatalf("%s: %s %v", agent, out, err)
		}
	}
}

// A symlinked config is edited where it points; the link stays. Other
// settings keep their & < > as written.
func TestMCPAddThroughSymlinkKeepsFile(t *testing.T) {
	home := t.TempDir()
	real := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(real, []byte(`{"note":"a & b <c>","mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if _, err := runMCP(t, home, nil, "mcp", "add", "cursor", "--yes"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced: %v", err)
	}
	b, _ := os.ReadFile(real)
	if !strings.Contains(string(b), "mcp.eu.bronto.io") || !strings.Contains(string(b), "a & b <c>") {
		t.Fatalf("target file: %s", b)
	}
}

func setAgentCLIs(t *testing.T, on bool) {
	t.Helper()
	old := runAgentCLIs
	runAgentCLIs = on
	t.Cleanup(func() { runAgentCLIs = old })
}

// On Windows the agents' commands aren't run (npm .cmd shims): Claude Code's
// config is edited directly and the Codex sign-in is printed, not offered.
func TestMCPWithoutAgentCLIs(t *testing.T) {
	setAgentCLIs(t, false)
	oldRun, oldLogin, oldIn, oldOut := runAgentMCP, runAgentLogin, stdinIsTTY, stdoutIsTTY
	t.Cleanup(func() { runAgentMCP, runAgentLogin, stdinIsTTY, stdoutIsTTY = oldRun, oldLogin, oldIn, oldOut })
	runAgentMCP = func(_ context.Context, _ string, argv []string) error {
		t.Errorf("agent command run: %v", argv)
		return nil
	}
	runAgentLogin = runAgentMCP
	stdinIsTTY = func() bool { return true }
	stdoutIsTTY = func() bool { return true }
	home := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("BRONTO_MCP_URL", "https://mcp.eu.bronto.io/mcp")
	oldHome, oldLook := agentHomeDir, agentLookPath
	t.Cleanup(func() { agentHomeDir, agentLookPath = oldHome, oldLook })
	agentHomeDir = func() (string, error) { return home, nil }
	agentLookPath = func(s string) (string, error) { return s, nil }
	for _, agent := range []string{"claude-code", "codex"} {
		var out, notes bytes.Buffer
		root := NewRootCmd()
		root.SetOut(&out)
		root.SetErr(&notes)
		root.SetIn(strings.NewReader("y\n\n"))
		root.SetArgs([]string{"mcp", "add", agent})
		if err := root.Execute(); err != nil {
			t.Fatal(agent, err, notes.String())
		}
		b, err := os.ReadFile(agentConfigPath(home, agentHomeOverride(agent), agent))
		if err != nil || !strings.Contains(string(b), "mcp.eu.bronto.io") {
			t.Fatalf("%s: config not written: %s %v", agent, b, err)
		}
		if agent == "codex" && !strings.Contains(notes.String(), "codex mcp login bronto-eu") {
			t.Fatalf("codex: sign-in command not printed: %s", notes.String())
		}
	}
}

// --fields works on mcp status, piped or in a terminal.
func TestMCPStatusFields(t *testing.T) {
	oldOut := stdoutIsTTY
	t.Cleanup(func() { stdoutIsTTY = oldOut })
	for _, tty := range []bool{false, true} {
		stdoutIsTTY = func() bool { return tty }
		out, err := runMCP(t, t.TempDir(), nil, "mcp", "status", "codex", "--fields", "agent")
		if err != nil || !strings.Contains(out, "codex") || strings.Contains(out, "matches_profile") || strings.Contains(out, "present") {
			t.Fatalf("tty=%v: %q %v", tty, out, err)
		}
	}
}

// Switching an entry from --auth key to OAuth drops the key header and keeps
// the entry's other options and headers; adding a key keeps them too.
func TestMCPAuthSwitchKeepsOptions(t *testing.T) {
	const url = "https://mcp.eu.bronto.io/mcp"
	cases := map[string]string{
		"codex":       "[mcp_servers.b]\nurl = '" + url + "'\nstartup_timeout_sec = 60\nhttp_headers = { X-BRONTO-API-KEY = 'old', X-Other = '1' }\n",
		"claude-code": `{"mcpServers":{"b":{"type":"http","url":"` + url + `","timeout":60,"headers":{"X-BRONTO-API-KEY":"old","X-Other":"1"}}}}`,
	}
	for agent, old := range cases {
		t.Run(agent, func(t *testing.T) {
			out, c, err := editMCPEntry([]byte(old), agent, "b", url, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if c.Action != "replace" {
				t.Fatalf("switching to OAuth must change the entry, got %q", c.Action)
			}
			s, _ := mcpEntrySnapshot(out, agent, "b")
			if strings.Contains(s, "old") || !strings.Contains(s, "X-Other") || !strings.Contains(s, "60") {
				t.Fatalf("want the key header gone and other options kept, got %s", s)
			}
			// Already OAuth: nothing to do.
			if _, c, _ := editMCPEntry(out, agent, "b", url, nil, false); c.Action != "none" {
				t.Fatalf("an OAuth entry was changed again: %q", c.Action)
			}
			// Back to a key: the options stay.
			out, _, err = editMCPEntry(out, agent, "b", url, map[string]string{mcpKeyHeader: "new"}, false)
			if err != nil {
				t.Fatal(err)
			}
			s, _ = mcpEntrySnapshot(out, agent, "b")
			if !strings.Contains(s, "new") || !strings.Contains(s, "X-Other") || !strings.Contains(s, "60") {
				t.Fatalf("want the new key and other options, got %s", s)
			}
			if _, c, _ := editMCPEntry(out, agent, "b", url, map[string]string{mcpKeyHeader: "new"}, false); c.Action != "none" {
				t.Fatalf("the same key was written again: %q", c.Action)
			}
		})
	}
}
