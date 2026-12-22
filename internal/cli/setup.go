package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/spf13/cobra"
)

func newSetupCmd() *cobra.Command {
	var name string
	var yes bool
	var opts telemetryOptions
	var trial, mcpAuth string
	var config []string
	cmd := &cobra.Command{
		Use:   "setup <agent>",
		Short: "Connect a coding agent to Bronto: MCP and telemetry, after showing the plan",
		Long: "Adds the Bronto MCP server to the agent (it signs in with OAuth, or with --mcp-auth key\n" +
			"sends a 30-day API key that setup creates, so there's nothing to sign in to). For Claude Code and\n" +
			"Codex it also turns on the agent's built-in OpenTelemetry export and points it at Bronto:\n" +
			"the agent's own logs, metrics and traces, with a 30-day ingestion key kept in the OS\n" +
			"keychain (Codex before 0.170: in its config file, readable only by you). Prompts, responses\n" +
			"and tool output are sent only with --content. Cursor has no OpenTelemetry settings, so for\n" +
			"Cursor only MCP is set up. Shows one plan, then asks before changing anything.",
		Example: "  bronto setup claude-code\n" +
			"  bronto setup codex --dry-run\n" +
			"  bronto setup claude-code --rotate-key\n" +
			"  bronto setup claude-code --content\n" +
			"  bronto setup codex --mcp-auth key\n" +
			"  bronto setup codex --content --config tool_result.max_bytes=8192\n" +
			"  bronto setup codex --trial\n" +
			"  bronto setup verify claude-code\n" +
			"  bronto setup app --dry-run\n" +
			"  bronto setup verify --service support-agent --expect genai\n" +
			"  bronto setup status\n" +
			"  bronto setup remove claude-code",
		Args: func(cmd *cobra.Command, args []string) error {
			// --trial works alone, so "--trial 5m" reads 5m as an argument.
			if len(args) == 2 && cmd.Flags().Changed("trial") {
				if _, err := parseTrial(args[1]); err == nil {
					return clierr.New("usage_invalid_args", "--trial takes its length after an equals sign").
						WithHint("Write --trial=" + args[1] + ".")
				}
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		ValidArgs: mcpAgents,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.contentSet = cmd.Flags().Changed("content")
			if cmd.Flags().Changed("trial") {
				d, err := parseTrial(trial)
				if err != nil {
					return err
				}
				opts.trial = d
			}
			var err error
			if opts.config, err = parseConfigSettings(args[0], config); err != nil {
				return err
			}
			if opts.mcpKey, err = mcpAuthMode(mcpAuth); err != nil {
				return err
			}
			return runSetup(cmd, args[0], name, yes, opts)
		},
	}
	cmd.Flags().StringVar(&trial, "trial", "", "send to Bronto for a limited time (30d, 12h, 5m; 30 days when given alone), then put the agent's earlier telemetry settings back")
	cmd.Flags().Lookup("trial").NoOptDefVal = "30d"
	cmd.Flags().StringVar(&name, "name", "", "MCP server name (default from the MCP URL, e.g. bronto-eu)")
	cmd.Flags().BoolVar(&yes, "yes", false, "apply the displayed plan without prompting")
	cmd.Flags().BoolVar(&opts.rotate, "rotate-key", false, "replace the agent's telemetry key with a new one, even if it's still valid")
	cmd.Flags().BoolVar(&opts.content, "content", false, "also send prompts and responses, and (Claude Code) tool details and output, never raw API bodies; --content=false stops it (default: ask in a terminal, keep the current choice on a rerun)")
	cmd.Flags().StringArrayVar(&config, "config", nil, "set one of the agent's telemetry settings after setup's defaults, as key=value (Claude Code: an OTEL_* or CLAUDE_CODE_OTEL_* variable; Codex: a key in [otel], dotted when nested); repeatable; key= puts back the default; never the endpoints, headers or raw API bodies")
	cmd.Flags().StringVar(&mcpAuth, "mcp-auth", "oauth", "how the agent signs in to the Bronto MCP server: oauth (in the agent, after setup) or key (an API key setup creates, sent in a header; nothing to sign in to)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "replace telemetry the agent sends to another vendor now (never an administrator's managed settings or a collector)")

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
	cmd.AddCommand(newSetupStatusCmd(), remove, newSetupHeadersCmd(), newSetupWebFetchGuardCmd(), newSetupVerifyCmd(),
		newSetupAppCmd(), newSetupComposeCmd(), newSetupClusterCmd(), newSetupDemoCmd())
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
	var keyApp *App
	var key *mcpKeyPlan
	if opts.mcpKey && !opts.remove {
		if keyApp, key, err = planMCPKeyFor(cmd, app, agent); err != nil {
			return err
		}
	}
	m, err := planMCPWith(agent, server, url, verb, key)
	if err != nil {
		return err
	}
	if !opts.remove && agent != "cursor" {
		configured, current, err := currentContent(agent, ingestionEndpoint(app))
		if err != nil {
			return err
		}
		interactive := !yes && !app.DryRun && app.StdoutIsTTY && stdinIsTTY()
		opts.content, err = chooseContent(opts.contentSet, opts.content, configured, current, interactive, func() (bool, error) {
			if _, err := fmt.Fprint(app.Stderr, contentQuestion); err != nil {
				return false, err
			}
			line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
			if cmd.Context() != nil && cmd.Context().Err() != nil {
				return false, cmd.Context().Err() // Ctrl-C: exit 130
			}
			return err == nil && strings.EqualFold(strings.TrimSpace(line), "y"), nil
		})
		if err != nil {
			return err
		}
		// A rerun without --content keeps the content settings there,
		// --config ones included; --content resets them to its defaults.
		opts.keepContent = configured && !opts.contentSet
	}
	t, err := planTelemetry(cmd, app, agent, opts)
	if err != nil {
		return err
	}
	changes := m.changes()
	if key != nil {
		changes = append(changes, key.change())
	}
	plan := changePlan{Changes: append(changes, t.Changes...)}
	ok, err := plan.Confirm(cmd, app, yes)
	if err != nil || !ok {
		return err
	}
	if ok, err := confirmReplace(cmd, app, agent, t.replaces, yes, opts.force); err != nil || !ok {
		return err
	}
	if err := applyMCPKey(cmd.Context(), keyApp, agent, m); err != nil {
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
	if err := t.recordTrial(); err != nil {
		return clierr.New("config_io_error", "the settings were written, but the trial couldn't be recorded: "+err.Error()).
			WithHint("Run bronto setup remove " + agent + " to put the earlier settings back by hand if the trial doesn't end by itself.")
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
		app.Notef("Check it: bronto setup verify %s\n", agent)
	}
	if m.Change.Action != "none" {
		if key != nil {
			app.Notef("%s sends its MCP key to Bronto: there's nothing to sign in to. Restart it to load %s.\n", agentDisplayName(agent), server)
		} else {
			mcpSignIn(cmd, app, agent, server, yes)
		}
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
	TrialEnds         string `json:"trial_ends,omitempty"`       // RFC 3339, during a trial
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
					s.Telemetry, s.TelemetryEndpoint, s.TelemetrySource = telemetryState(agent, findings)
				}
				trial := ""
				if t, ok, err := activeTrial(agent); err != nil {
					s.Error = err.Error()
				} else if ok {
					s.TrialEnds = t.ends().UTC().Format(time.RFC3339)
					trial = " (trial, ends " + formatTrialEnd(t.ends()) + ")"
					if !timeNow().Before(t.ends()) {
						trial = " (trial ended " + formatTrialEnd(t.ends()) + "; the earlier settings come back the next time the agent sends, or run bronto setup remove " + agent + ")"
					}
				}
				states = append(states, s)
				line := fmt.Sprintf("%-12s MCP: %s %s %s\n%-12s telemetry: %s %s", agent, strings.ReplaceAll(s.MCP, "_", " "), s.MCPName, s.MCPURL, "", s.Telemetry, s.TelemetryEndpoint)
				if s.TelemetrySource != "" {
					line += " (from " + s.TelemetrySource + ")"
				}
				line += trial
				if s.Error != "" {
					line += "\n             error: " + s.Error
				}
				lines = append(lines, line)
			}
			return onboardingOutput(app, states, strings.Join(lines, "\n"))
		},
	}
}

// confirmReplace asks, on its own, before setup stops telemetry the agent
// sends to another vendor: in a terminal a question that defaults to no,
// and without one (--yes, a script, an agent) a refusal unless --force.
func confirmReplace(cmd *cobra.Command, app *App, agent, replaces string, yes, force bool) (bool, error) {
	if replaces == "" || force {
		return true, nil
	}
	hint := "To keep it, send to both: point an OpenTelemetry collector at " + replaces + " and Bronto, and setup leaves the agent's settings alone. To switch to Bronto, rerun with --force."
	if yes || !app.StdoutIsTTY || !stdinIsTTY() {
		return false, clierr.New("usage_confirmation_required", agent+" sends telemetry to "+replaces+" now, and this would replace it").WithHint(hint)
	}
	if _, err := fmt.Fprintf(app.Stderr, "%s sends telemetry to %s now. Replace it with Bronto? [y/N]: ", agent, replaces); err != nil {
		return false, err
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if !strings.EqualFold(strings.TrimSpace(line), "y") {
		app.Notef("Nothing changed. %s\n", hint)
		return false, nil
	}
	return true, nil
}

// scopeRank is how an agent's settings override one another, lowest first:
// the shell it starts from, then its settings files (project over user, a
// local file over both), then an administrator's.
var scopeRank = map[string]int{"shell": 0, "environment": 1, "user": 2, "project": 3, "local": 4, "managed": 5}

// effectiveSettings keeps, for each setting, the finding the agent uses.
// Claude Code ignores exporter settings in a project's .claude/settings.json,
// so a repository can't redirect your telemetry.
func effectiveSettings(agent string, findings []otelFinding) map[string]otelFinding {
	out := map[string]otelFinding{}
	for _, f := range findings {
		r, ok := scopeRank[f.Scope]
		if !ok || f.Class == "warning" || f.Class == "error" || agent == "claude-code" && f.Scope == "project" {
			continue
		}
		if cur, seen := out[f.Name]; !seen || r >= scopeRank[cur.Scope] {
			out[f.Name] = f
		}
	}
	return out
}

// The settings that name where telemetry goes, logs first. Claude Code reads
// OTEL_* variables; Codex its [otel] tables, which win over any OTEL_* export.
var (
	otelVariableDestinations = []string{
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	}
	codexTableDestinations = []string{
		"otel.exporter.otlp-http.endpoint", "otel.exporter.otlp-grpc.endpoint",
		"otel.metrics_exporter.otlp-http.endpoint", "otel.metrics_exporter.otlp-grpc.endpoint",
		"otel.trace_exporter.otlp-http.endpoint", "otel.trace_exporter.otlp-grpc.endpoint",
	}
)

func destinationSettings(agent string) []string {
	if agent == "codex" {
		return append(slices.Clone(codexTableDestinations), otelVariableDestinations...)
	}
	return otelVariableDestinations
}

// telemetryOff: the settings that take effect switch exporting off.
func telemetryOff(agent string, eff map[string]otelFinding) bool {
	switched := func(name, want string) bool { f, ok := eff[name]; return ok && f.Value == want }
	return agent == "claude-code" && !switched("CLAUDE_CODE_ENABLE_TELEMETRY", "1") ||
		switched("OTEL_LOGS_EXPORTER", "none") && switched("OTEL_METRICS_EXPORTER", "none") && switched("OTEL_TRACES_EXPORTER", "none")
}

// telemetryState is where an agent's telemetry goes: an administrator's
// settings if there are any, else the destination the settings that take
// precedence name, and off when they switch exporting off.
func telemetryState(agent string, findings []otelFinding) (state, endpoint, source string) {
	for _, f := range findings {
		if f.Scope == "managed" {
			return "managed", "", f.Source
		}
	}
	eff := effectiveSettings(agent, findings)
	if !telemetryOff(agent, eff) {
		for _, name := range destinationSettings(agent) {
			f, ok := eff[name]
			if !ok || f.Class == "none" {
				continue
			}
			state = map[string]string{"bronto": "bronto", "collector": "collector"}[f.Class]
			if state == "" {
				state = "other"
			}
			return state, safeEndpoint(f.Value), f.Source
		}
	}
	for _, f := range findings {
		if f.Scope == "listener" && f.Class == "collector" {
			return "collector", "", f.Source
		}
	}
	return "off", "", ""
}

// foreignDestinations is every destination the agent sends a signal to now
// that isn't ours (Bronto, or the configured ingestion endpoint), each once.
// Setup replaces all of them, so each one is a vendor it stops.
func foreignDestinations(agent string, findings []otelFinding, ours func(string) bool) []string {
	eff := effectiveSettings(agent, findings)
	if telemetryOff(agent, eff) {
		return nil
	}
	var out []string
	for _, name := range destinationSettings(agent) {
		if f, ok := eff[name]; ok && f.Class == "vendor" && !ours(f.Value) && !slices.Contains(out, safeEndpoint(f.Value)) {
			out = append(out, safeEndpoint(f.Value))
		}
	}
	return out
}

// overridingDestinations is any destination set in a file that takes
// precedence over the one setup writes (Claude Code's
// .claude/settings.local.json) and isn't ours. Setup doesn't change that
// file, so the agent would send there, with Bronto's key from the helper.
func overridingDestinations(agent string, findings []otelFinding, ours func(string) bool) []otelFinding {
	eff := effectiveSettings(agent, findings)
	var out []otelFinding
	for _, name := range destinationSettings(agent) {
		if f, ok := eff[name]; ok && scopeRank[f.Scope] > scopeRank["user"] && f.Class != "none" && !ours(f.Value) {
			out = append(out, f)
		}
	}
	return out
}
