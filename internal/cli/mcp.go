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
	"runtime"
	"regexp"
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
	line, err := readLine(cmd.InOrStdin())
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
	mcpURLRE = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]/_~-]+$`)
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
		var name string
		var yes bool
		cmd := &cobra.Command{Use: verb + " <agent>", Short: short[verb], Args: cobra.ExactArgs(1), ValidArgs: []string{"claude-code", "codex", "cursor"}}
		cmd.Flags().StringVar(&name, "name", "", "server name (default from the MCP URL, e.g. bronto-eu or bronto-us)")
		if verb != "print" {
			cmd.Flags().BoolVar(&yes, "yes", false, "apply the displayed plan without prompting")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if err := checkAgent(args[0]); err != nil {
				return err
			}
			app, err := newApp(cmd, appOptions{noCredentials: true})
			if err != nil {
				return err
			}
			server := name
			if server == "" {
				if server = defaultMCPName(app); server == "" {
					return clierr.New("usage_invalid_flags", "mcp_url isn't a Bronto MCP host, so there's no default server name").
						WithHint("Pass --name, for example --name bronto-local.")
				}
			}
			url := app.Config.MCPURL()
			if err := checkMCPTarget(server, url); err != nil {
				return err
			}
			if verb == "print" {
				return printMCP(app, args[0], server, url)
			}
			home, err := agentHomeDir()
			if err != nil {
				return err
			}
			path := agentConfigPath(home, agentHomeOverride(args[0]), args[0])
			// A symlinked config (dotfile managers) is edited where it
			// points, which keeps the link.
			if real, err := filepath.EvalSymlinks(path); err == nil {
				path = real
			}
			var desc fileChange
			edit := func(old []byte) ([]byte, error) {
				next, c, err := editMCP(old, args[0], server, url, verb == "remove")
				desc = c
				return next, err
			}
			f, err := prepareFileChange(fileChange{File: path}, configValidator(args[0]), edit)
			if err != nil {
				return err
			}
			// The target entry as the plan saw it, headers and options included.
			planned, err := mcpEntrySnapshot(f.original, args[0], server)
			if err != nil {
				return err
			}
			desc.File = path
			binary, cliArgs := mcpCLI(args[0], verb, server, url)
			if desc.Action == "replace" {
				// claude can only replace by removing first, which would lose
				// the old entry if the add then failed. One backed-up file
				// write swaps it instead.
				binary = ""
			}
			if binary != "" && desc.Action != "none" {
				desc.Note += "; run " + strings.Join(append([]string{strings.TrimSuffix(filepath.Base(binary), filepath.Ext(binary))}, cliArgs...), " ")
			}
			f.Change = desc
			ok, err := (changePlan{Changes: []fileChange{desc}}).Confirm(cmd, app, yes)
			if err != nil {
				return err
			}
			if ok {
				if err := mcpEntryUnchanged(path, args[0], server, planned); err != nil {
					return err
				}
				if binary != "" {
					if err := runAgentMCP(cmd.Context(), binary, cliArgs); err != nil {
						return err
					}
				} else {
					// Agents rewrite their config often (Claude Code updates
					// ~/.claude.json during sessions), so plan the write again
					// from the file as it is now. Only the target entry has to
					// be as it was shown: check it in the bytes being edited.
					fresh, err := prepareFileChange(fileChange{File: path}, configValidator(args[0]), func(old []byte) ([]byte, error) {
						if err := mcpEntryMatches(old, path, args[0], server, planned); err != nil {
							return nil, err
						}
						next, _, err := editMCP(old, args[0], server, url, verb == "remove")
						return next, err
					})
					if err != nil {
						return err
					}
					fresh.Change = desc
					if _, err := fresh.Apply(); err != nil {
						return err
					}
				}
			}
			if ok && verb == "add" {
				switch args[0] {
				case "codex":
					codex, lookErr := agentLookPath("codex")
					if lookErr == nil && runAgentCLIs && !yes && app.StdoutIsTTY && stdinIsTTY() && askYesDefault(cmd, app, fmt.Sprintf("Sign in to %s now? [Y/n]: ", server)) {
						if err := runAgentLogin(cmd.Context(), codex, []string{"mcp", "login", server}); err == nil {
							return nil
						}
						app.Notef("Sign-in didn't finish. The server is added; to sign in, run: codex mcp login %s\n", server)
						return nil
					}
					app.Notef("After adding, run: codex mcp login %s\n", server)
				case "claude-code":
					app.Notef("After adding, restart Claude Code, run /mcp, choose %s and sign in.\n", server)
				default:
					app.Notef("After adding, open Cursor Settings > MCP and sign in to %s.\n", server)
				}
			}
			return nil
		}
		parent.AddCommand(cmd)
	}
	return parent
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

func editMCP(old []byte, agent, name, url string, remove bool) ([]byte, fileChange, error) {
	c := fileChange{Action: "add", After: url, Note: "server " + name + "; the agent signs in with OAuth"}
	desired := map[string]any{"url": url}
	if agent == "claude-code" {
		desired["type"] = "http"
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
		if (!remove && mcpHasURL(prev, url)) || (remove && prev == nil) {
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
			block = fmt.Sprintf("[mcp_servers.%s]\nurl = %q\n", tomlKey(name), url)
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
		raw, _ := json.Marshal(desired)
		if (!remove && (sameJSONBytes(servers[name], raw) || mcpHasURL(prev, url))) || (remove && prev == nil) {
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
