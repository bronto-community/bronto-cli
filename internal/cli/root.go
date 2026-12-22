// Package cli contains the Cobra command tree.
package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/telemetry"
	"github.com/bronto-community/bronto-cli/internal/version"
)

func NewRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bronto",
		Short: "CLI for the Bronto observability platform",
		Long: "bronto is a command-line client for the Bronto observability platform.\nDocs: https://docs.bronto.io\n\n" +
			"Plugins: 'bronto <name>' runs an executable named bronto-<name> from PATH\n" +
			"when <name> is not a built-in command.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.String(),
		Run:           func(cmd *cobra.Command, _ []string) { _ = cmd.Help() },
	}
	cmd.SetVersionTemplate("{{.Version}}\n")
	cmd.SuggestionsMinimumDistance = 2
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return clierr.New("usage_invalid_flag", err.Error()).
			WithHint("Run 'bronto --help' for usage.")
	})

	pf := cmd.PersistentFlags()
	pf.String("api-key", "", "Bronto API key (prefer the BRONTO_API_KEY env var)")
	pf.String("profile", "", "named profile to use")
	pf.String("region", "", "Bronto region: eu or us")
	pf.String("base-url", "", "override the API base URL")
	pf.StringP("output", "o", "", "output format: table|json|jsonl|raw|csv")
	pf.Bool("no-color", false, "disable color output")
	pf.Bool("quiet", false, "suppress non-data messages on stderr")
	pf.String("jq", "", "jq expression applied to json/jsonl output (each result prints on its own line); "+
		"on list output it runs once per item, so write '.name', not '.[] | .name'; "+
		"values that fail the expression are skipped")
	pf.BoolP("raw-output", "r", false, "with --jq, print string results without JSON quotes (like jq -r); other values stay compact JSON")
	pf.StringSlice("fields", nil, "select specific fields (comma-separated); use '?' to list available field names")
	pf.Int("timeout", 0, "HTTP timeout in seconds (config: timeout, env: BRONTO_TIMEOUT)")
	pf.Int("max-retries", 2, "retries for idempotent requests on 429, 502, 503, and 504 (config: max_retries, env: BRONTO_MAX_RETRIES)")
	pf.Bool("debug", false, "print API requests and responses on stderr, with API keys and other secrets redacted")
	pf.Bool("dry-run", false, "print mutating API calls instead of executing them (reads still run)")
	// Completion for the global (persistent) flags — one registration covers
	// every subcommand. --fields needs a -d on the line; it no-ops otherwise.
	_ = cmd.RegisterFlagCompletionFunc("output", completeOutputFormat)
	_ = cmd.RegisterFlagCompletionFunc("region", completeRegion)
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles)
	_ = cmd.RegisterFlagCompletionFunc("fields", commaListComplete(completeFields))
	cmd.AddCommand(newVersionCmd())
	cmd.AddCommand(newConfigCmd())
	cmd.AddCommand(newAuthCmd())
	cmd.AddCommand(newMCPCmd())
	cmd.AddCommand(newSetupCmd())
	cmd.AddCommand(newLoginAliasCmd())
	cmd.AddCommand(newPingCmd())
	cmd.AddCommand(newAPICmd())
	cmd.AddCommand(newSearchCmd())
	cmd.AddCommand(newContextCmd())
	cmd.AddCommand(newFieldsCmd())
	cmd.AddCommand(newTailCmd())
	cmd.AddCommand(newReplCmd())
	cmd.AddCommand(newAskCmd())
	cmd.AddCommand(newOrgCmd())
	cmd.AddCommand(newTracesCmd())
	cmd.AddCommand(newAccessCmd())
	cmd.AddCommand(newSendCmd())
	cmd.AddCommand(newTagsCmd())
	cmd.AddCommand(newUsageCmd())
	cmd.AddCommand(newSSOCmd())
	cmd.AddCommand(newQueryCmd())
	cmd.AddCommand(newPluginsCmd())
	cmd.AddCommand(newPoliciesCmd())
	cmd.AddCommand(newGrazeCmd())
	cmd.AddCommand(newHerdCmd())
	cmd.AddCommand(newRumbleCmd())
	cmd.AddCommand(newTrotCmd())

	topLevel := map[string]*cobra.Command{}
	for _, d := range resourceRegistry {
		if d.AttachTo != "" {
			continue // nested resources attach after their parent exists
		}
		var rc *cobra.Command
		switch d.Name {
		case "monitors":
			rc = newResourceCmd(d, newMonitorEventsCmd(), newMonitorNotificationsCmd(), newMonitorMuteCmd(), newMonitorCheckCmd())
		case "exports":
			rc = newResourceCmd(d, newExportsCreateCmd())
		case "dashboards":
			rc = newResourceCmd(d, newDashboardCreateCmd(d), newDetachFromTemplateCmd(), newDashboardApplyCmd(), newDashboardExportCmd(), newDashboardValidateCmd(),
				newAttachWidgetsCmd("dashboards"), newRemoveWidgetCmd("dashboards"))
		case "widgets":
			rc = newResourceCmd(d, newAttachWidgetsCmd("widgets"), newRemoveWidgetCmd("widgets"), newWidgetQueryCmd(), newWidgetPatchCmd())
		case "users":
			rc = newResourceCmd(d,
				newUserActionCmd("deactivate", "Deactivate a user"),
				newUserActionCmd("reactivate", "Reactivate a deactivated user"),
				newUserActionCmd("resend-invite", "Resend a pending user's invitation"),
				newUserGroupsCmd(), newUserAccessCmd())
		case "groups":
			rc = newResourceCmd(d, newGroupMembersCmd(), newGroupMembershipCmd(true), newGroupMembershipCmd(false))
		case "metrics":
			rc = newResourceCmd(d, newMetricTopKeysCmd(), newMetricQueryCmd())
		case "datasets":
			rc = newResourceCmd(d, newDatasetParserCmd(), newDatasetLinkedCmd("monitors"), newDatasetLinkedCmd("dashboards"), newDatasetResolveCmd())
		case "forward-configs":
			rc = newResourceCmd(d, newForwardConfigTestCmd())
		default:
			rc = newResourceCmd(d)
		}
		topLevel[d.Name] = rc
		cmd.AddCommand(rc)
	}
	for _, d := range resourceRegistry {
		if d.AttachTo == "" {
			continue
		}
		parent, ok := topLevel[d.AttachTo]
		if !ok {
			panic("resource " + d.Name + " attaches to unknown command " + d.AttachTo)
		}
		parent.AddCommand(newResourceCmd(d, attachedResourceExtras(d)...))
	}

	applyHelpGroups(cmd)
	rejectUnknownSubcommands(cmd)
	// Set once on root and inherited by every command: help-only groups
	// skip the "bronto <group> [flags]" usage line, everything else keeps
	// its invocation syntax.
	cmd.SetUsageTemplate(strings.Replace(cmd.UsageTemplate(), runnableUsageLine, helpAwareUsageLine, 1))
	wrapArgsValidators(cmd)
	applyCompletions(cmd)
	// Root keeps subcommand-name completion (it's a group), plus a completer
	// that surfaces the hidden easter eggs so `bronto g<tab>` finds `graze`.
	cmd.ValidArgsFunction = completeHiddenCommands

	return cmd
}

// HelpOnlyGroupAnnotation marks a group command whose Run only prints help
// (set by rejectUnknownSubcommands). Such a group is runnable to cobra, but
// tools walking the tree (docgen, the doc checkers) treat it as a plain
// group with no action of its own. See IsHelpOnlyGroup.
const HelpOnlyGroupAnnotation = "bronto_help_only_group"

// runnableUsageLine is the usage-template fragment cobra prints only for
// runnable commands; helpAwareUsageLine also skips it for help-only groups,
// which are runnable to cobra but do nothing on their own.
const (
	runnableUsageLine  = "{{if .Runnable}}\n  {{.UseLine}}{{end}}"
	helpAwareUsageLine = "{{if and .Runnable (not (isHelpOnlyGroup .))}}\n  {{.UseLine}}{{end}}"
)

func init() { cobra.AddTemplateFunc("isHelpOnlyGroup", IsHelpOnlyGroup) }

// IsHelpOnlyGroup reports whether c is a group whose own Run only prints
// help: a group without a default action.
func IsHelpOnlyGroup(c *cobra.Command) bool {
	return c.Annotations[HelpOnlyGroupAnnotation] == "true"
}

// rejectUnknownSubcommands makes every group command (one with
// subcommands but no Run of its own) behave like root: bare, it prints its
// help and exits 0; with a stray argument (`bronto parsers get x`, a typo'd
// subcommand) it fails with "unknown command". Cobra's default for a
// non-runnable group is to print help and exit 0 for ANY arguments, which
// hides typos from scripts. Must run before wrapArgsValidators so the
// NoArgs error is typed as usage_invalid_args.
func rejectUnknownSubcommands(cmd *cobra.Command) {
	if cmd.HasSubCommands() && !cmd.Runnable() {
		if cmd.Args == nil {
			cmd.Args = cobra.NoArgs
		}
		cmd.Run = func(c *cobra.Command, _ []string) { _ = c.Help() }
		if cmd.Annotations == nil {
			cmd.Annotations = map[string]string{}
		}
		cmd.Annotations[HelpOnlyGroupAnnotation] = "true"
	}
	for _, sub := range cmd.Commands() {
		rejectUnknownSubcommands(sub)
	}
}

// wrapArgsValidators walks the command tree and wraps every command's Args
// validator so positional-argument validation failures (e.g. cobra's
// "accepts N arg(s), received M" / "unknown command ..." / "requires at
// least N arg(s)" errors) surface as usage_invalid_args clierr.Errors. That
// gives them the correct exit code (2, per the usage_ prefix contract)
// instead of falling through to the generic exit code (1) that a plain
// error produces.
func wrapArgsValidators(cmd *cobra.Command) {
	if cmd.Args != nil {
		orig := cmd.Args
		cmd.Args = func(c *cobra.Command, args []string) error {
			err := orig(c, args)
			if err == nil {
				return nil
			}
			var ce *clierr.Error
			if errors.As(err, &ce) {
				return err
			}
			hint := "Run '" + c.CommandPath() + " --help' for usage."
			// "unknown command" deserves a did-you-mean: cobra computes
			// suggestions but its plumbing never fires through custom Args
			// validators, so surface them in the hint ourselves.
			if len(args) > 0 && strings.Contains(err.Error(), "unknown command") {
				if suggestions := c.SuggestionsFor(args[0]); len(suggestions) > 0 {
					hint = fmt.Sprintf("Did you mean %q? %s", suggestions[0], hint)
				}
			}
			return clierr.New("usage_invalid_args", err.Error()).WithHint(hint)
		}
	}
	for _, sub := range cmd.Commands() {
		wrapArgsValidators(sub)
	}
}

// Execute runs the command tree and normalizes cobra errors that surface
// untyped (currently: required-flag validation) into typed usage errors.
// It also implements kubectl/gh-style exec plugin dispatch: before letting
// cobra parse argv at all, it checks whether argv[0] — the first argument,
// with no flags preceding it — is NOT one of bronto's own commands, and if
// a `bronto-<argv[0]>` executable exists on PATH, runs it with the
// remaining args instead — returning a *PluginExit carrying the plugin's
// own exit code. This has to happen before cobra's own parsing: cobra
// would otherwise try (and fail, with an unrelated "unknown flag" error)
// to parse flags meant for the plugin against the root command's flag
// set. Global flags before the plugin name are NOT recognized as
// belonging to it (matching kubectl/gh): `bronto --profile prod myplug`
// does not dispatch to bronto-myplug. See tryPluginDispatch (plugins.go)
// for the full decision logic.
//
// argv is the raw argument vector the root command was invoked with (e.g.
// os.Args[1:], or a test's SetArgs slice) — it is used to recover the
// attempted command name and its trailing args for plugin dispatch. All
// entry points — main and tests — should run commands through this.
//
// If ctx carries a span (main's root span), it is renamed to the resolved
// command path, e.g. "bronto search" or "bronto myplug" for a plugin.
func Execute(ctx context.Context, cmd *cobra.Command, argv []string) error {
	if err := tryPluginDispatch(ctx, cmd, argv); err != nil {
		return err
	}
	c, err := cmd.ExecuteContextC(ctx)
	if c != nil {
		telemetry.SetCommand(ctx, c.CommandPath())
		recordCommand(ctx, cmd, c, argv)
	}
	return WrapExecuteError(err)
}

// WrapExecuteError wraps cobra flag-validation errors that surface from
// Execute as plain errors — required flags and flag groups (required
// together, one required, mutually exclusive) — into usage_ clierr.Errors so
// they exit with the correct code (2). This should be called on the error
// returned from cmd.Execute().
func WrapExecuteError(err error) error {
	if err == nil {
		return nil
	}
	errMsg := err.Error()
	var code string
	switch {
	case strings.HasPrefix(errMsg, "required flag(s)"),
		strings.HasPrefix(errMsg, "at least one of the flags in the group"),
		strings.HasPrefix(errMsg, "if any flags in the group") && strings.Contains(errMsg, "they must all be set"):
		code = "usage_missing_flag"
	case strings.HasPrefix(errMsg, "if any flags in the group") && strings.Contains(errMsg, "none of the others can be"):
		code = "usage_conflicting_flags"
	default:
		return err
	}
	return clierr.New(code, errMsg).WithHint("Run 'bronto --help' for usage.")
}
