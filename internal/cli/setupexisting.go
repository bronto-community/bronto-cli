package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/spf13/cobra"
)

// "Something already there → stop": before changing a target, setup looks
// for telemetry already set up there (instrument.FindExisting, plus the
// cluster's OpenTelemetry Operator CRDs and setup app's branch). An earlier
// bronto setup recorded on this machine is a rerun and updates in place;
// anything else stops, unless --existing amend, replace or add says how to
// proceed. A terminal asks; --yes without --existing is a usage error.

// appBranch is the branch setup app --agent commits the agent's changes to.
const appBranch = "bronto/setup-instrumentation"

// findExisting is what is already at the target. man is this machine's
// manifest for it (nil: none): what it lists counts as recorded.
// out is setup cluster's --out ("" when the values go elsewhere): Helm
// values an earlier setup wrote there count as an earlier setup.
func findExisting(ctx context.Context, d instrument.Detection, kctx, out string, man *setupManifest) []instrument.Existing {
	found := instrument.FindExisting(d)
	switch d.Target.Kind {
	case instrument.KindCluster:
		found = append(found, operatorCRDs(ctx, kctx)...)
		if out != "" {
			for _, v := range []string{instrument.HelmCollectorValues, instrument.HelmOBIValues} {
				if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(v))); err == nil {
					found = append(found, instrument.Existing{Kind: instrument.ExistingBronto, Name: v, Evidence: "Helm values in " + out, Ours: true})
				}
			}
		}
	case instrument.KindApp:
		if dir := d.Target.Location; inGitRepo(ctx, dir) {
			if _, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/" + appBranch}}); err == nil {
				found = append(found, instrument.Existing{Kind: instrument.ExistingBronto, Name: appBranch, Evidence: "git branch", Ours: true})
			}
		}
	}
	if man != nil {
		for i := range found {
			found[i].Recorded = found[i].Ours
		}
	}
	return found
}

// operatorCRDs are the OpenTelemetry Operator's CRDs in the cluster
// (read-only kubectl get crd). A failure finds nothing: detection already
// read the cluster.
func operatorCRDs(ctx context.Context, kctx string) []instrument.Existing {
	out, err := instrumentKubectl(ctx, instrument.KubectlArgs(kctx, "get", "crd", "-o", "name")[1:]...)
	if err != nil {
		return nil
	}
	var found []instrument.Existing
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimPrefix(strings.TrimSpace(line), "customresourcedefinition.apiextensions.k8s.io/")
		if name == strings.TrimSpace(line) {
			continue
		}
		if name == "opentelemetrycollectors.opentelemetry.io" || name == "instrumentations.opentelemetry.io" {
			found = append(found, instrument.Existing{Kind: instrument.ExistingOperator, Name: name, Evidence: "CRD"})
		}
	}
	return found
}

// existingText lists what was found, for a terminal.
func existingText(found []instrument.Existing) string {
	var b strings.Builder
	b.WriteString("Already there:\n")
	for _, e := range found {
		if e.Recorded {
			continue
		}
		fmt.Fprintf(&b, "  - %s\n", e.Label())
	}
	return b.String()
}

const existingHint = "Choose how to proceed: --existing amend (change what's there: update an earlier bronto setup in place, give the rest a step to send to Bronto too), " +
	"--existing replace (Bronto's setup in place of it) or --existing add (Bronto's next to it, unchanged). See the plan with --dry-run --json (.existing)."

// decideExisting returns how to proceed with what was found: the
// --existing flag, or (on a terminal, when applying) the user's answer.
// "" with nil error means stop: the user declined.
func decideExisting(cmd *cobra.Command, app *App, f instrumentFlags, found []instrument.Existing, applying bool) (instrument.ExistingMode, bool, error) {
	if f.existing != "" {
		m, err := instrument.ParseExistingMode(f.existing)
		if err != nil {
			return "", false, clierr.New("usage_invalid_flags", "--existing "+f.existing+": "+err.Error())
		}
		return m, true, nil
	}
	if !instrument.NeedsDecision(found) || !applying {
		return "", true, nil
	}
	if f.yes || !app.StdoutIsTTY || !stdinIsTTY() {
		return "", false, clierr.New("usage_existing_setup", "telemetry is already set up here, so nothing was changed:\n"+strings.TrimRight(existingText(found), "\n")).
			WithHint(existingHint)
	}
	// What was found is part of the question: it shows even with --quiet.
	if _, err := fmt.Fprint(app.Stderr, existingText(found)+"Proceed how? [a]mend, [r]eplace, a[d]d, or Enter to stop: "); err != nil {
		return "", false, err
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "a", "amend":
		return instrument.ExistingAmend, true, nil
	case "r", "replace":
		return instrument.ExistingReplace, true, nil
	case "d", "add":
		return instrument.ExistingAdd, true, nil
	}
	app.Notef("Nothing changed.\n")
	return "", false, nil
}
