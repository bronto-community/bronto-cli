package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var mcpAgents = []string{"claude-code", "codex", "cursor"}

func printMCP(app *App, agent, name, endpoint string) error {
	b, _, err := editMCP(nil, agent, name, endpoint, false)
	if err != nil {
		return err
	}
	text := string(b)
	if agent == "claude-code" {
		text = fmt.Sprintf("claude mcp add --transport http --scope user %s %s", shellArgument(name), shellArgument(endpoint))
	}
	if agent == "codex" {
		text = fmt.Sprintf("codex mcp add %s --url %s\ncodex mcp login %s", shellArgument(name), shellArgument(endpoint), shellArgument(name))
	}
	return onboardingOutput(app, map[string]any{"agent": agent, "name": name, "url": endpoint, "auth": "OAuth", "text": text}, text)
}

func shellArgument(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

type mcpState struct {
	Agent   string `json:"agent"`
	File    string `json:"file"`
	Name    string `json:"name"`
	Present bool   `json:"present"`
	Matches bool   `json:"matches_profile"`
	URL     string `json:"url,omitempty"`
	Error   string `json:"error,omitempty"`
}

// defaultMCPName is the server name used when --name isn't given. It follows
// the MCP URL, so a profile whose mcp_url names another Bronto host gets that
// host's name rather than its region's.
func defaultMCPName(app *App) string {
	if u, err := url.Parse(app.Config.MCPURL()); err == nil {
		h := u.Hostname()
		if mid := strings.TrimSuffix(strings.TrimPrefix(h, "mcp."), ".bronto.io"); strings.HasPrefix(h, "mcp.") && strings.HasSuffix(h, ".bronto.io") && mid != "" {
			return "bronto-" + strings.ReplaceAll(mid, ".", "-")
		}
	}
	region, _ := app.Config.Get("region")
	return "bronto-" + strings.ReplaceAll(region.Val, ".", "-")
}

func isBrontoMCPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return strings.HasPrefix(h, "mcp.") && strings.HasSuffix(h, ".bronto.io")
}

// inspectMCP reports the named server. With exact false (no --name given) and no
// entry of that name, it reports the first entry whose URL is a Bronto MCP server,
// whatever it's called.
func inspectMCP(data []byte, agent, name, endpoint string, exact ...bool) mcpState {
	s := mcpState{Agent: agent, Name: name}
	if data == nil {
		return s
	}
	var doc map[string]any
	var err error
	key := "mcpServers"
	if agent == "codex" {
		key = "mcp_servers"
		err = toml.Unmarshal(data, &doc)
	} else {
		err = json.Unmarshal(data, &doc)
	}
	if err != nil {
		s.Error = "invalid agent configuration"
		return s
	}
	servers, _ := doc[key].(map[string]any)
	entry, exists := servers[name]
	if !exists && (len(exact) == 0 || !exact[0]) {
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		// An entry with the profile's URL first, then any Bronto entry.
		for _, want := range []func(string) bool{
			func(u string) bool { return u == endpoint },
			isBrontoMCPURL,
		} {
			for _, n := range names {
				if e, ok := servers[n].(map[string]any); ok {
					if u, _ := e["url"].(string); want(u) {
						s.Name, entry, exists = n, e, true
						break
					}
				}
			}
			if exists {
				break
			}
		}
	}
	s.Present = exists
	if entry, ok := entry.(map[string]any); ok {
		actual, _ := entry["url"].(string)
		s.Matches = actual == endpoint
		if u, err := url.Parse(actual); err == nil {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			s.URL = u.String()
		}
	}
	return s
}

func newMCPStatusCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{Use: "status [agent]", Short: "Inspect installed MCP connections and their profile URLs", Args: cobra.MaximumNArgs(1), ValidArgs: mcpAgents}
	cmd.Flags().StringVar(&name, "name", "", "server name (default bronto-<region>)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		app, err := newApp(cmd, appOptions{noCredentials: true})
		if err != nil {
			return err
		}
		agents := mcpAgents
		if len(args) > 0 {
			if err := checkAgent(args[0]); err != nil {
				return err
			}
			agents = args
		}
		home, err := agentHomeDir()
		if err != nil {
			return err
		}
		server := name
		if server == "" {
			server = defaultMCPName(app)
		}
		states := []mcpState{}
		var lines []string
		for _, agent := range agents {
			path := agentConfigPath(home, agentHomeOverride(agent), agent, false)
			data, err := os.ReadFile(path) // #nosec G304 -- read-only agent configuration at a resolved user path
			if os.IsNotExist(err) && len(args) == 0 {
				continue
			}
			s := inspectMCP(data, agent, server, app.Config.MCPURL(), name != "")
			s.File = path
			if err != nil && !os.IsNotExist(err) {
				s.Error = err.Error()
			}
			states = append(states, s)
			lines = append(lines, fmt.Sprintf("%s: present=%t, matches profile=%t %s %s", agent, s.Present, s.Matches, s.URL, s.Error))
		}
		if len(lines) == 0 {
			lines = append(lines, "No agent MCP configuration found")
		}
		return onboardingOutput(app, states, strings.Join(lines, "\n"))
	}
	return cmd
}
