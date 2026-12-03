package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newSetupCmd() *cobra.Command {
	var name string
	var yes bool
	var opts telemetryOptions
	cmd := &cobra.Command{
		Use:   "setup <agent>",
		Short: "Connect a coding agent to Bronto: MCP and telemetry, after showing the plan",
		Long: "Adds the Bronto MCP server to the agent (it signs in with OAuth). For Claude Code and\n" +
			"Codex it also turns on the agent's built-in OpenTelemetry export and points it at Bronto:\n" +
			"the agent's own logs, metrics and traces, with a 30-day ingestion key kept in the OS\n" +
			"keychain (Codex before 0.170: in its config file, readable only by you). Prompts, responses\n" +
			"and tool output are sent only with --content. Cursor has no OpenTelemetry settings, so for\n" +
			"Cursor only MCP is set up. Shows one plan, then asks before changing anything.",
		Example: "  bronto setup claude-code\n" +
			"  bronto setup codex --dry-run\n" +
			"  bronto setup claude-code --rotate-key\n" +
			"  bronto setup claude-code --content --verify\n" +
			"  bronto setup status\n" +
			"  bronto setup remove claude-code",
		Args:      cobra.ExactArgs(1),
		ValidArgs: mcpAgents,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.contentSet = cmd.Flags().Changed("content")
			return runSetup(cmd, args[0], name, yes, opts)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "MCP server name (default from the MCP URL, e.g. bronto-eu)")
	cmd.Flags().BoolVar(&yes, "yes", false, "apply the displayed plan without prompting")
	cmd.Flags().BoolVar(&opts.rotate, "rotate-key", false, "replace the agent's telemetry key with a new one, even if it's still valid")
	cmd.Flags().BoolVar(&opts.content, "content", false, "also send prompts and responses, and (Claude Code) tool details and output, never raw API bodies; --content=false stops it (default: ask in a terminal, keep the current choice on a rerun)")
	cmd.Flags().BoolVar(&opts.verify, "verify", false, "after setting up, send a test record and wait until it is searchable (see bronto setup verify)")

	var removeName string
	var removeYes bool
	remove := &cobra.Command{
		Use:       "remove <agent>",
		Short:     "Remove Bronto's MCP server and telemetry settings from an agent, after showing the plan",
		Args:      cobra.ExactArgs(1),
		ValidArgs: mcpAgents,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSetup(cmd, args[0], removeName, removeYes, telemetryOptions{remove: true})
		},
	}
	remove.Flags().StringVar(&removeName, "name", "", "MCP server name (default from the MCP URL, e.g. bronto-eu)")
	remove.Flags().BoolVar(&removeYes, "yes", false, "apply the displayed plan without prompting")
	cmd.AddCommand(newSetupStatusCmd(), remove, newSetupHeadersCmd(), newSetupVerifyCmd())
	return cmd
}

func runSetup(cmd *cobra.Command, agent, name string, yes bool, opts telemetryOptions) error {
	if err := checkAgent(agent); err != nil {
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
	verb := "add"
	if opts.remove {
		verb = "remove"
	}
	m, err := planMCP(agent, server, url, verb)
	if err != nil {
		return err
	}
	if !opts.remove && agent != "cursor" {
		configured, current, err := currentContent(agent)
		if err != nil {
			return err
		}
		interactive := !yes && !app.DryRun && app.StdoutIsTTY && stdinIsTTY()
		opts.content, err = chooseContent(opts.contentSet, opts.content, configured, current, interactive, func() (bool, error) {
			if _, err := fmt.Fprint(app.Stderr, contentQuestion); err != nil {
				return false, err
			}
			line, err := readLine(cmd.InOrStdin())
			return err == nil && strings.EqualFold(strings.TrimSpace(line), "y"), nil
		})
		if err != nil {
			return err
		}
	}
	t, err := planTelemetry(cmd, app, agent, opts)
	if err != nil {
		return err
	}
	plan := changePlan{Changes: append([]fileChange{m.Change}, t.Changes...)}
	ok, err := plan.Confirm(cmd, app, yes)
	if err == nil && !ok && opts.verify && !app.DryRun && !plan.changes() && agent != "cursor" {
		return verifyAfterSetup(cmd, agent) // nothing to change: still check it
	}
	if err != nil || !ok {
		return err
	}
	if err := m.apply(cmd.Context()); err != nil {
		return err
	}
	if err := t.apply(cmd.Context()); err != nil {
		if m.Change.Action != "none" {
			app.Notef("The MCP change was made; the telemetry change wasn't. Rerun bronto setup %s to finish.\n", agent)
		}
		return err
	}
	if opts.remove {
		return nil
	}
	if t.changed() || t.key.Create {
		restart := "Restart Codex"
		if agent == "claude-code" {
			restart = "Start a new Claude Code session"
		}
		app.Notef("%s to send telemetry. The key expires %s; rerun bronto setup %s before then.\n", restart, time.Unix(t.key.Expiry, 0).UTC().Format("2 Jan 2006"), agent)
		if !opts.verify {
			app.Notef("Check it: bronto setup verify %s\n", agent)
		}
	}
	if opts.verify && agent != "cursor" {
		if err := verifyAfterSetup(cmd, agent); err != nil {
			return err
		}
	}
	if m.Change.Action != "none" {
		mcpSignIn(cmd, app, agent, server, yes)
	}
	return nil
}

type setupState struct {
	Agent             string `json:"agent"`
	MCP               string `json:"mcp"` // connected, other_url, not_connected
	MCPName           string `json:"mcp_name,omitempty"`
	MCPURL            string `json:"mcp_url,omitempty"`
	Telemetry         string `json:"telemetry"` // bronto, other, collector, managed, off, unsupported
	TelemetryEndpoint string `json:"telemetry_endpoint,omitempty"`
	TelemetrySource   string `json:"telemetry_source,omitempty"` // a file, or "environment"
	Error             string `json:"error,omitempty"`
}

func newSetupStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:       "status [agent]",
		Short:     "Show each agent's Bronto MCP connection and where its telemetry goes",
		Args:      cobra.MaximumNArgs(1),
		ValidArgs: mcpAgents,
		RunE: func(cmd *cobra.Command, args []string) error {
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
			states := []setupState{}
			var lines []string
			for _, agent := range agents {
				s := setupState{Agent: agent, MCP: "not_connected", Telemetry: "unsupported"}
				path := agentConfigPath(home, agentHomeOverride(agent), agent)
				data, err := os.ReadFile(path) // #nosec G304 -- read-only agent configuration at a resolved user path
				if err != nil && !os.IsNotExist(err) {
					s.Error = err.Error()
				}
				m := inspectMCP(data, agent, defaultMCPName(app), app.Config.MCPURL())
				if m.Present {
					s.MCP, s.MCPName, s.MCPURL = "other_url", m.Name, m.URL
					if m.Matches {
						s.MCP = "connected"
					}
				}
				if m.Error != "" {
					s.Error = m.Error
				}
				if agent != "cursor" {
					findings, err := otelInspect(agent)
					if err != nil {
						s.Error = err.Error()
					}
					s.Telemetry, s.TelemetryEndpoint, s.TelemetrySource = telemetryState(findings)
				}
				states = append(states, s)
				line := fmt.Sprintf("%-12s MCP: %s %s %s\n%-12s telemetry: %s %s", agent, strings.ReplaceAll(s.MCP, "_", " "), s.MCPName, s.MCPURL, "", s.Telemetry, s.TelemetryEndpoint)
				if s.TelemetrySource != "" {
					line += " (from " + s.TelemetrySource + ")"
				}
				if s.Error != "" {
					line += "\n             error: " + s.Error
				}
				lines = append(lines, line)
			}
			return onboardingOutput(app, states, strings.Join(lines, "\n"))
		},
	}
}

// telemetryState is where an agent's telemetry goes, most authoritative first.
func telemetryState(findings []otelFinding) (state, endpoint, source string) {
	for _, want := range []string{"managed", "bronto", "vendor", "collector"} {
		for _, f := range findings {
			if want == "managed" && f.Scope == "managed" {
				return "managed", "", f.Source
			}
			if f.Class == want {
				if want == "vendor" {
					want = "other"
				}
				return want, safeEndpoint(f.Value), f.Source
			}
		}
	}
	return "off", "", ""
}
