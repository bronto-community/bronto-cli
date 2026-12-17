package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var agentHomeDir = os.UserHomeDir
var agentLookPath = exec.LookPath
var runAgentMCP = func(ctx context.Context, path string, args []string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Do not echo agent output: it can contain unrelated server credentials.
	if err := exec.CommandContext(ctx, path, args...).Run(); err != nil { // #nosec G204 -- installed agent executable and structured arguments, no shell
		return clierr.New("config_io_error", "agent MCP command failed: "+err.Error())
	}
	return nil
}

// runAgentLogin runs the agent's OAuth sign-in in the user's terminal: it
// prints a URL, opens the browser and waits for the user, so it gets the
// terminal and minutes, not seconds. Only called after an interactive add.
var runAgentLogin = func(ctx context.Context, path string, args []string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, path, args...) // #nosec G204 -- installed agent executable and checked arguments, no shell
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stderr, os.Stderr
	return c.Run()
}

// askYesDefault asks a yes/no question whose default is yes: anything but
// n or no, including an empty line, is yes. EOF is no.
func askYesDefault(cmd *cobra.Command, app *App, question string) bool {
	if _, err := fmt.Fprint(app.Stderr, question); err != nil {
		return false
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "n", "no":
		return false
	}
	return true
}

var (
	mcpNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// The characters an MCP URL may hold here. On Windows the agents' CLIs
	// are often npm .cmd shims, which run through cmd.exe, where & | < > ^ %
	// and quotes are shell syntax, so they're refused on every OS.
	mcpURLRE = regexp.MustCompile(`^https?://[A-Za-z0-9.:/_~-]+$`)
)

// marshalJSON is json.MarshalIndent plus a final newline, without HTML
// escaping, so &, < and > in the user's file stay as they are.
func marshalJSON(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// displayURL is a URL as plans, errors and status may show it: without
// userinfo, query or fragment, where tokens and passwords live. A URL that
// doesn't parse isn't shown at all.
func displayURL(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil {
		return "(a URL that doesn't parse)"
	}
	u.User = nil
	u.RawQuery, u.ForceQuery = "", false
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// checkMCPTarget refuses a server name or MCP URL that isn't safe to write
// into every agent's config or to pass to its CLI, on any OS.
func checkMCPTarget(name, rawURL string) error {
	if !mcpNameRE.MatchString(name) {
		return clierr.New("usage_invalid_flags", fmt.Sprintf("invalid server name %q", name)).
			WithHint("Use letters, digits, - and _ (up to 64), starting with a letter or digit.")
	}
	u, err := neturl.Parse(rawURL)
	if err != nil || !mcpURLRE.MatchString(rawURL) || u.Hostname() == "" ||
		(u.Scheme == "http" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return clierr.New("config_invalid_url", fmt.Sprintf("invalid MCP URL %q", displayURL(rawURL))).
			WithHint("Set mcp_url (or BRONTO_MCP_URL) to an https URL with no query string, or unset it to use the region's.")
	}
	return nil
}

// runAgentCLIs is whether the CLI may run an agent's own command (claude mcp
// add, codex mcp login). Not on Windows, where npm installs them as .cmd
// shims that need a batch launcher; there the config file is edited
// directly and the sign-in command printed.
var runAgentCLIs = runtime.GOOS != "windows"

// mcpCLI is Claude Code's own command for the change, when claude is
// installed: the supported way to edit ~/.claude.json, which Claude Code
// rewrites while it runs. Codex and Cursor get a direct file edit (codex mcp
// add would start a browser sign-in).
func mcpCLI(agent, verb, name, url string) (string, []string) {
	if agent != "claude-code" || !runAgentCLIs {
		return "", nil
	}
	path, err := agentLookPath("claude")
	if err != nil {
		return "", nil
	}
	if verb == "remove" {
		return path, []string{"mcp", "remove", "--scope", "user", name}
	}
	return path, []string{"mcp", "add", "--transport", "http", "--scope", "user", name, url}
}

// agentHomeOverride is the agent's own setting for where it keeps its
// config: CODEX_HOME for Codex, CLAUDE_CONFIG_DIR for Claude Code.
func agentHomeOverride(agent string) string {
	if agent == "claude-code" {
		return os.Getenv("CLAUDE_CONFIG_DIR")
	}
	return os.Getenv("CODEX_HOME")
}

// agentConfigPath is the file an agent keeps its MCP servers in. override is
// agentHomeOverride's value.
func agentConfigPath(home, override, agent string) string {
	switch agent {
	case "codex":
		if override == "" {
			override = filepath.Join(home, ".codex")
		}
		return filepath.Join(override, "config.toml")
	case "claude-code":
		if override != "" {
			return filepath.Join(override, ".claude.json")
		}
		return filepath.Join(home, ".claude.json")
	default:
		return filepath.Join(home, ".cursor", "mcp.json")
	}
}
func checkAgent(agent string) error {
	switch agent {
	case "claude-code", "codex", "cursor":
		return nil
	}
	return clierr.New("usage_invalid_args", "unknown agent "+agent).WithHint("Use claude-code, codex or cursor.")
}
func newMCPCmd() *cobra.Command {
	parent := &cobra.Command{Use: "mcp", Short: "Connect coding agents to Bronto with OAuth"}
	parent.AddCommand(newMCPStatusCmd())
	short := map[string]string{
		"add":    "Add the Bronto MCP server to an agent, after showing the plan",
		"print":  "Print what to add by hand; changes nothing",
		"remove": "Remove the Bronto MCP server from an agent, after showing the plan",
	}
	for _, verb := range []string{"add", "print", "remove"} {
		var name, auth string
		var yes bool
		cmd := &cobra.Command{Use: verb + " <agent>", Short: short[verb], Args: cobra.ExactArgs(1), ValidArgs: []string{"claude-code", "codex", "cursor"}}
		cmd.Flags().StringVar(&name, "name", "", "server name (default from the MCP URL, e.g. bronto-eu or bronto-us)")
		if verb != "print" {
			cmd.Flags().BoolVar(&yes, "yes", false, "apply the displayed plan without prompting")
		}
		if verb == "add" {
			cmd.Flags().StringVar(&auth, "auth", "oauth", "how the agent signs in: oauth (in the agent, after adding) or key (a 30-day API key this command creates, sent in a header; nothing to sign in to)")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if err := checkAgent(args[0]); err != nil {
				return err
			}
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			server, url, err := mcpTarget(app, name)
			if err != nil {
				return err
			}
			if verb == "print" {
				return printMCP(app, args[0], server, url)
			}
			useKey, err := mcpAuthMode(auth)
			if err != nil {
				return err
			}
			var keyApp *App
			var key *mcpKeyPlan
			if useKey {
				if keyApp, key, err = planMCPKeyFor(cmd, app, args[0]); err != nil {
					return err
				}
			}
			m, err := planMCPWith(args[0], server, url, verb, key)
			if err != nil {
				return err
			}
			changes := m.changes()
			if key != nil {
				changes = append(changes, key.change())
			}
			ok, err := (changePlan{Changes: changes}).Confirm(cmd, app, yes)
			if err != nil || !ok {
				return err
			}
			if err := applyMCPKey(cmd.Context(), keyApp, args[0], m); err != nil {
				return err
			}
			if err := m.apply(cmd.Context()); err != nil {
				return err
			}
			switch {
			case verb == "remove":
			case key != nil && m.Change.Action != "none":
				app.Notef("%s sends its MCP key to Bronto: there's nothing to sign in to. Restart it to load %s.\n", agentDisplayName(args[0]), server)
			default:
				mcpSignIn(cmd, app, args[0], server, yes)
			}
			return nil
		}
		parent.AddCommand(cmd)
	}
	return parent
}

// mcpTarget is the server name (name, or one from the MCP URL's host) and URL.
func mcpTarget(app *App, name string) (string, string, error) {
	if name == "" {
		if name = defaultMCPName(app); name == "" {
			return "", "", clierr.New("usage_invalid_flags", "mcp_url isn't a Bronto MCP host, so there's no default server name").
				WithHint("Pass --name, for example --name bronto-local.")
		}
	}
	url := app.Config.MCPURL()
	return name, url, checkMCPTarget(name, url)
}

// mcpChange is a planned MCP add or remove: show Change, then apply.
type mcpChange struct {
	agent, server, url, path, planned, binary string
	remove                                    bool
	args                                      []string
	Change                                    fileChange
	// key, with --auth key: the API key the entry sends. A key still to be
	// created is created by the caller and set here before apply.
	key *mcpKeyPlan
	// tighten: the file holds a key and others can read it, so apply makes
	// it owner-only even when the entry is unchanged.
	tighten bool
	// dropKey: remove deletes the stored MCP key, entry present or not.
	dropKey bool
	extra   []fileChange
}

// changes is the plan to show: the entry, then permissions and the stored key.
func (m *mcpChange) changes() []fileChange {
	return append([]fileChange{m.Change}, m.extra...)
}

// mcpEntryHasKey reports whether an entry snapshot sends a Bronto MCP key.
func mcpEntryHasKey(snapshot string) bool {
	return strings.Contains(strings.ToUpper(snapshot), strings.ToUpper(mcpKeyHeader))
}

func (m *mcpChange) headers() map[string]string {
	if m.key == nil || m.remove {
		return nil
	}
	return m.key.headers()
}

// planMCPWith plans adding or removing the agent's MCP entry, with an MCP
// key (--auth key) or nil for OAuth.
func planMCPWith(agent, server, url, verb string, key *mcpKeyPlan) (*mcpChange, error) {
	home, err := agentHomeDir()
	if err != nil {
		return nil, err
	}
	m := &mcpChange{agent: agent, server: server, url: url, remove: verb == "remove", key: key}
	m.path = agentConfigPath(home, agentHomeOverride(agent), agent)
	// A symlinked config (dotfile managers) is edited where it points, which
	// keeps the link.
	if real, err := filepath.EvalSymlinks(m.path); err == nil {
		m.path = real
	}
	f, err := prepareFileChange(fileChange{File: m.path}, configValidator(agent), func(old []byte) ([]byte, error) {
		next, c, err := editMCPEntry(old, agent, server, url, m.headers(), m.remove)
		m.Change = c
		return next, err
	})
	if err != nil {
		return nil, err
	}
	// The target entry as the plan saw it, headers and options included.
	if m.planned, err = mcpEntrySnapshot(f.original, agent, server); err != nil {
		return nil, err
	}
	m.Change.File = m.path
	m.binary, m.args = mcpCLI(agent, verb, server, url)
	if m.Change.Action == "replace" || m.headers() != nil {
		// claude can only replace by removing first, which would lose the old
		// entry if the add then failed. One backed-up file write swaps it.
		m.binary = ""
	}
	if m.binary != "" && m.Change.Action != "none" {
		m.Change.Note += "; run " + strings.Join(append([]string{strings.TrimSuffix(filepath.Base(m.binary), filepath.Ext(m.binary))}, m.args...), " ")
	}
	// An unchanged entry that holds a key, in a file others can read.
	if !m.remove && m.Change.Action == "none" && mcpEntryHasKey(m.planned) && runtime.GOOS != "windows" && looseMode(m.path) {
		m.tighten = true
		m.extra = append(m.extra, fileChange{File: m.path, Action: "replace", Before: "readable by others", After: "readable only by you",
			Note: "the " + server + " entry holds an MCP API key"})
	}
	if m.remove {
		if k, err := mcpKeyLoad(agent); err == nil && k != "" {
			m.dropKey = true
			m.extra = append(m.extra, fileChange{File: "Bronto MCP API key", Action: "remove", Before: "stored", After: "absent",
				Note: "deleted from the keychain or credentials file"})
		}
	}
	return m, nil
}

func (m *mcpChange) apply(ctx context.Context) error {
	if err := m.applyEntry(ctx); err != nil {
		return err
	}
	if m.tighten {
		if err := os.Chmod(m.path, 0o600); err != nil {
			return planFileError(m.path, err)
		}
	}
	if m.dropKey {
		if err := mcpKeyDelete(m.agent); err != nil {
			return clierr.New("config_io_error", "the MCP entry was removed, but its stored key couldn't be deleted: "+err.Error()).
				WithHint("Rerun the remove to try again.")
		}
	}
	return nil
}

func (m *mcpChange) applyEntry(ctx context.Context) error {
	if m.Change.Action == "none" {
		return nil
	}
	if m.key != nil && !m.remove && m.key.Secret == "" {
		return clierr.New("auth_key_unavailable", "the MCP key wasn't created before the agent's config was written")
	}
	if err := mcpEntryUnchanged(m.path, m.agent, m.server, m.planned); err != nil {
		return err
	}
	if m.binary != "" {
		return runAgentMCP(ctx, m.binary, m.args)
	}
	// Agents rewrite their config often (Claude Code updates ~/.claude.json
	// during sessions), so plan the write again from the file as it is now.
	// Only the target entry has to be as it was shown: check it in the bytes
	// being edited.
	fresh, err := prepareFileChange(fileChange{File: m.path}, configValidator(m.agent), func(old []byte) ([]byte, error) {
		if err := mcpEntryMatches(old, m.path, m.agent, m.server, m.planned); err != nil {
			return nil, err
		}
		next, _, err := editMCPEntry(old, m.agent, m.server, m.url, m.headers(), m.remove)
		return next, err
	})
	if err != nil {
		return err
	}
	if m.headers() != nil {
		// The entry holds the key: readable only by the user.
		fresh.writeMode = 0o600
	}
	fresh.Change = m.Change
	_, err = fresh.Apply()
	return err
}

// mcpSignIn says how to sign in after an add, or for Codex in a terminal
// offers to do it now.
func mcpSignIn(cmd *cobra.Command, app *App, agent, server string, yes bool) {
	switch agent {
	case "codex":
		codex, lookErr := agentLookPath("codex")
		if lookErr == nil && runAgentCLIs && !yes && app.StdoutIsTTY && stdinIsTTY() && askYesDefault(cmd, app, fmt.Sprintf("Sign in to %s now? [Y/n]: ", server)) {
			if err := runAgentLogin(cmd.Context(), codex, []string{"mcp", "login", server}); err != nil {
				app.Notef("Sign-in didn't finish. The server is added; to sign in, run: codex mcp login %s\n", server)
			}
			return
		}
		app.Notef("After adding, run: codex mcp login %s\n", server)
	case "claude-code":
		app.Notef("After adding, restart Claude Code, run /mcp, choose %s and sign in.\n", server)
	default:
		app.Notef("After adding, open Cursor Settings > MCP and sign in to %s.\n", server)
	}
}

func configValidator(agent string) func([]byte) error {
	if agent == "codex" {
		return func(b []byte) error { var m map[string]any; return toml.Unmarshal(b, &m) }
	}
	return func(b []byte) error { _, err := jsonObject(b); return err }
}
func jsonObject(b []byte) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if b == nil {
		return m, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, clierr.New("config_parse_error", "config must be a JSON object")
	}
	if m == nil {
		return nil, clierr.New("config_parse_error", "config must be a JSON object, not null")
	}
	return m, nil
}
func sameJSONBytes(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// editMCP adapts the prototype's JSON and TOML editors: URL-only entries,
// semantic no-ops, and a verified in-place TOML edit that preserves other tables.
// mcpEntryUnchanged re-reads the agent's config just before its own CLI is
// run, and refuses only when our server's entry changed since the plan was
// shown. The rest of the file is not compared: Claude Code rewrites
// ~/.claude.json constantly while it runs (usually it's the agent running
// this command), so a whole-file check would fail almost every time.
// mcpEntrySnapshot is the named server entry in an agent's config, complete
// (URL, headers, every option), in a canonical form to compare; "" when
// there is no such entry. The rest of the file is ignored.
func mcpEntrySnapshot(data []byte, agent, name string) (string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return "", nil
	}
	var doc map[string]any
	key := "mcpServers"
	var err error
	if agent == "codex" {
		key = "mcp_servers"
		err = toml.Unmarshal(data, &doc)
	} else {
		err = json.Unmarshal(data, &doc)
	}
	if err != nil {
		return "", clierr.New("config_parse_error", "invalid agent configuration")
	}
	servers, _ := doc[key].(map[string]any)
	entry, ok := servers[name]
	if !ok {
		return "", nil
	}
	b, err := json.Marshal(entry) // map keys sorted: a canonical form
	if err != nil {
		return "", clierr.New("config_parse_error", "invalid agent configuration")
	}
	return string(b), nil
}

// mcpEntryUnchanged refuses to apply a plan when the target entry has
// changed in any way since the plan was shown. Changes elsewhere in the file
// don't matter.
func mcpEntryUnchanged(path, agent, name, planned string) error {
	current, _, _, err := readPlanFile(path)
	if err != nil {
		return err
	}
	return mcpEntryMatches(current, path, agent, name, planned)
}

// mcpEntryMatches is mcpEntryUnchanged for file contents already read.
func mcpEntryMatches(data []byte, path, agent, name, planned string) error {
	now, err := mcpEntrySnapshot(data, agent, name)
	if err != nil {
		return err
	}
	if now != planned {
		return clierr.New("config_changed", "the "+name+" entry in "+path+" changed after the plan was shown; rerun to review a fresh plan")
	}
	return nil
}

// editMCP adds, replaces or removes the agent's entry for name, signing in
// with OAuth.
func editMCP(old []byte, agent, name, url string, remove bool) ([]byte, fileChange, error) {
	return editMCPEntry(old, agent, name, url, nil, remove)
}

// editMCPEntry is editMCP with headers: when set (--auth key), they are sent
// on every request instead of an OAuth sign-in.
func editMCPEntry(old []byte, agent, name, url string, headers map[string]string, remove bool) ([]byte, fileChange, error) {
	c := fileChange{Action: "add", After: url, Note: "server " + name + "; the agent signs in with OAuth"}
	if headers != nil {
		c.Note = "server " + name + "; the agent sends an API key, no sign-in; this file is kept readable only by you"
	}
	var desired map[string]any
	// same reports whether an existing entry is already what is asked for.
	// Without a key, its URL with no Bronto key in its headers.
	same := func(prev any) bool {
		desired = mcpDesiredEntry(prev, agent, url, headers)
		if headers == nil && mcpHasURL(prev, url) && !mcpHasKeyHeader(prev, agent) {
			return true
		}
		a, _ := json.Marshal(prev)
		b, _ := json.Marshal(desired)
		return prev != nil && string(a) == string(b)
	}
	var prev any
	var out []byte
	if agent == "codex" {
		doc := map[string]any{}
		if err := toml.Unmarshal(old, &doc); err != nil {
			return nil, c, clierr.New("config_parse_error", "invalid Codex TOML")
		}
		servers, ok := doc["mcp_servers"].(map[string]any)
		if doc["mcp_servers"] != nil && !ok {
			return nil, c, clierr.New("config_parse_error", "mcp_servers must be a table")
		}
		if servers == nil {
			servers = map[string]any{}
		}
		prev = servers[name]
		if (!remove && same(prev)) || (remove && prev == nil) {
			c.Action = "none"
			c.Before = url
			return old, c, nil
		}
		if remove {
			delete(servers, name)
		} else {
			servers[name] = desired
		}
		doc["mcp_servers"] = servers
		block := ""
		if !remove {
			block = "[mcp_servers." + tomlKey(name) + "]\n" + tomlEntryLines(desired)
		}
		out = []byte(replaceTOMLTables(string(old), func(path []string) bool { return len(path) >= 2 && path[0] == "mcp_servers" && path[1] == name }, block))
		got := map[string]any{}
		if err := toml.Unmarshal(out, &got); err != nil || !equalTOMLMaps(got, doc) {
			return nil, c, clierr.New("config_parse_error", "cannot safely edit this TOML layout; use explicit MCP server tables")
		}
	} else {
		doc, err := jsonObject(old)
		if err != nil {
			return nil, c, err
		}
		servers, err := jsonObject(doc["mcpServers"])
		if err != nil {
			return nil, c, err
		}
		if raw, ok := servers[name]; ok {
			_ = json.Unmarshal(raw, &prev)
		}
		isSame := same(prev)
		raw, _ := json.Marshal(desired)
		if (!remove && (isSame || sameJSONBytes(servers[name], raw))) || (remove && prev == nil) {
			c.Action = "none"
			c.Before = url
			return old, c, nil
		}
		if remove {
			delete(servers, name)
		} else {
			servers[name] = raw
		}
		doc["mcpServers"], _ = marshalJSON(servers, "")
		out, err = marshalJSON(doc, "  ")
		if err != nil {
			return nil, c, err
		}
	}
	if prev != nil {
		c.Action = "replace"
		c.Before = "existing entry"
		if m, ok := prev.(map[string]any); ok {
			if u, ok := m["url"].(string); ok {
				c.Before = displayURL(u)
			}
		}
	}
	if remove {
		c.Action = "remove"
		c.After = "absent"
	}
	return out, c, nil
}

var tomlHeaderRE = regexp.MustCompile(`^\s*\[\[?\s*([^\]]+?)\s*\]\]?\s*(#.*)?$`)

func tomlKey(s string) string { b, _ := json.Marshal(s); return string(b) }
func tomlHeaderPath(line string) []string {
	if !tomlHeaderRE.MatchString(line) {
		return nil
	}
	var m map[string]any
	if toml.Unmarshal([]byte(line), &m) != nil {
		return nil
	}
	var path []string
	for len(m) == 1 {
		for k, v := range m {
			path = append(path, k)
			switch x := v.(type) {
			case map[string]any:
				m = x
			case []any:
				if len(x) != 1 {
					return nil
				}
				m, _ = x[0].(map[string]any)
			default:
				return nil
			}
		}
	}
	return path
}
func replaceTOMLTables(old string, drop func([]string) bool, block string) string {
	var out strings.Builder
	skipping, placed := false, false
	for _, line := range strings.SplitAfter(old, "\n") {
		if p := tomlHeaderPath(line); len(p) > 0 {
			skipping = drop(p)
			if skipping && !placed && block != "" {
				out.WriteString(block)
				placed = true
			}
		}
		if !skipping {
			out.WriteString(line)
		}
	}
	if !placed && block != "" {
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(block)
	}
	return out.String()
}
func equalTOMLMaps(a, b map[string]any) bool {
	// Removing the final server can remove its now-empty parent table too.
	for _, m := range []map[string]any{a, b} {
		if v, ok := m["mcp_servers"].(map[string]any); ok && len(v) == 0 {
			delete(m, "mcp_servers")
		}
	}
	return reflect.DeepEqual(a, b)
}

func mcpHasURL(entry any, url string) bool {
	m, ok := entry.(map[string]any)
	return ok && m["url"] == url
}

// mcpHeadersKey is where an agent's MCP entry keeps its HTTP headers.
func mcpHeadersKey(agent string) string {
	if agent == "codex" {
		return "http_headers"
	}
	return "headers"
}

// mcpHasKeyHeader reports whether an entry sends a Bronto MCP key.
func mcpHasKeyHeader(entry any, agent string) bool {
	m, _ := entry.(map[string]any)
	h, _ := m[mcpHeadersKey(agent)].(map[string]any)
	for k := range h {
		if strings.EqualFold(k, mcpKeyHeader) {
			return true
		}
	}
	return false
}

// mcpDesiredEntry is the entry asked for: the URL, and the Bronto key header
// with --auth key or none without. An entry for the same URL keeps its other
// options and headers; one for another URL is replaced.
func mcpDesiredEntry(prev any, agent, url string, headers map[string]string) map[string]any {
	out := map[string]any{}
	if m, ok := prev.(map[string]any); ok && mcpHasURL(prev, url) {
		for k, v := range m {
			out[k] = v
		}
	}
	out["url"] = url
	if agent == "claude-code" {
		out["type"] = "http"
	}
	hk := mcpHeadersKey(agent)
	h := map[string]any{}
	if old, ok := out[hk].(map[string]any); ok {
		for k, v := range old {
			if !strings.EqualFold(k, mcpKeyHeader) {
				h[k] = v
			}
		}
	}
	for k, v := range headers {
		h[k] = v
	}
	if len(h) == 0 {
		delete(out, hk)
	} else {
		out[hk] = h
	}
	return out
}

// tomlEntryLines is a TOML table's body for entry: url first, then the other
// keys sorted, tables written inline.
func tomlEntryLines(entry map[string]any) string {
	keys := make([]string, 0, len(entry))
	for k := range entry {
		if k != "url" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if _, ok := entry["url"]; ok {
		keys = append([]string{"url"}, keys...)
	}
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(tomlKey(k) + " = " + tomlValue(entry[k]) + "\n")
	}
	return b.String()
}

// tomlValue is v as a TOML value: strings quoted, tables inline.
func tomlValue(v any) string {
	switch x := v.(type) {
	case string:
		return tomlKey(x)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, tomlKey(k)+" = "+tomlValue(x[k]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, tomlValue(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		b, err := toml.Marshal(map[string]any{"v": v})
		if err != nil {
			return fmt.Sprint(v)
		}
		return strings.TrimSpace(strings.TrimPrefix(string(b), "v = "))
	}
}
