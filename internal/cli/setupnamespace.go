package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/spf13/cobra"
)

// setup cluster instruments the Kubernetes namespaces the user chooses:
// -n (repeatable), --all-namespaces, or on a terminal a pick from the
// namespaces the scan found workloads in. Elsewhere (a script, an agent,
// --yes, JSON output) it stops and lists them.

// clusterNamespaces are the namespaces to instrument: -n's, checked
// against the scan, or the user's pick on a terminal. ok is false when the
// user picked none (nothing changed).
func clusterNamespaces(cmd *cobra.Command, app *App, f instrumentFlags, d instrument.Detection) (ns []string, ok bool, err error) {
	found := instrument.ClusterNamespaces(d)
	if len(f.namespaces) > 0 {
		return f.namespaces, true, checkNamespaces(f.namespaces, found)
	}
	if f.yes || !interactive(app) || len(found) == 0 {
		return nil, false, clierr.New("usage_namespace_required", "setup cluster needs the Kubernetes namespaces to instrument").
			WithHint(namespaceHint(found))
	}
	return pickNamespaces(cmd, app, found)
}

// checkNamespaces fails for a system namespace, which setup never
// instruments. A namespace the scan found nothing in is fine here (the
// plan warns): a GitOps pull request may deploy to it, or its workloads
// are of a kind the scan doesn't read.
func checkNamespaces(names []string, found []instrument.ClusterNamespace) error {
	for _, n := range names {
		if slices.Contains(instrument.KubeSystemNamespaces, n) {
			return clierr.New("usage_system_namespace", n+" is a system namespace: setup never instruments those").WithHint(namespaceHint(found))
		}
	}
	return nil
}

// namespaceHint lists the namespaces with workloads, AI ones marked, and
// how to choose.
func namespaceHint(found []instrument.ClusterNamespace) string {
	if len(found) == 0 {
		return "The scan found no workloads outside the system namespaces. Deploy them first, or pass --all-namespaces to instrument every namespace but the system ones."
	}
	names := make([]string, 0, len(found))
	for _, n := range found {
		names = append(names, namespaceLabel(n))
	}
	return "Namespaces with workloads: " + strings.Join(names, ", ") + ". Pass -n <namespace> (repeatable), or --all-namespaces for every namespace but the system ones."
}

func namespaceLabel(n instrument.ClusterNamespace) string {
	if n.AI {
		return n.Name + " (AI)"
	}
	return n.Name
}

// pickNamespaces lists the namespaces and reads the user's pick: numbers
// or names, comma- or space-separated. Nothing is preselected; an empty
// answer changes nothing.
func pickNamespaces(cmd *cobra.Command, app *App, found []instrument.ClusterNamespace) ([]string, bool, error) {
	var b strings.Builder
	b.WriteString("Namespaces with workloads (AI: an LLM client was found):\n")
	width := 0
	for _, n := range found {
		width = max(width, len(n.Name))
	}
	for i, n := range found {
		ai := ""
		if n.AI {
			ai = "  (AI)"
		}
		fmt.Fprintf(&b, "  %d. %-*s  %d %s%s\n", i+1, width, n.Name, n.Workloads, plural(n.Workloads, "workload", "workloads"), ai)
	}
	// The list is part of the question, so it shows even with --quiet, as
	// a change plan does before its prompt.
	b.WriteString("Instrument which? Numbers or names, comma-separated (Enter to stop): ")
	if _, err := fmt.Fprint(app.Stderr, b.String()); err != nil {
		return nil, false, err
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	var picked, unknown []string
	for _, tok := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\r' }) {
		name := tok
		if i, err := strconv.Atoi(tok); err == nil && i >= 1 && i <= len(found) {
			name = found[i-1].Name
		}
		switch {
		case !slices.ContainsFunc(found, func(c instrument.ClusterNamespace) bool { return c.Name == name }):
			unknown = append(unknown, tok)
		case !slices.Contains(picked, name):
			picked = append(picked, name)
		}
	}
	if len(unknown) > 0 {
		return nil, false, clierr.New("usage_unknown_namespace", "not a namespace in the list: "+strings.Join(unknown, ", ")).
			WithHint(namespaceHint(found))
	}
	if len(picked) == 0 {
		app.Notef("Nothing changed.\n")
		return nil, false, nil
	}
	return picked, true, nil
}
