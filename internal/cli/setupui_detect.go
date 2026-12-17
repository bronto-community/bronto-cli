package cli

import (
	"fmt"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/instrument"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
)

// maxDetectRows caps the services the animated renderer lists.
const maxDetectRows = 8

// detectRow is a detected service and what setup does with it.
type detectRow struct {
	name string
	tags []string // language, frameworks, LLM clients
	tier string   // how it is instrumented, or why not
	on   bool     // instrumented
}

// detectRows are what the plan found and the tier each service gets.
func detectRows(p instrument.Plan) []detectRow {
	if p.Target.Kind == instrument.KindApp {
		tier := "baseline · no code changes"
		if p.Tier == instrument.TierFull {
			tier = "full tier · code"
		}
		tags := append([]string{}, p.Detection.Languages...)
		return []detectRow{{name: p.Export.ServiceName, tags: append(tags, genaiComponents(p.Detection.Components)...), tier: tier, on: true}}
	}
	var full []string
	for _, s := range p.Steps {
		if s.Kind == instrument.StepAgentEdit && s.Service != "" {
			full = append(full, s.Service)
		}
	}
	var rows []detectRow
	for _, s := range p.Detection.Services {
		r := detectRow{name: s.Name, tags: genaiComponents(s.Components), on: true}
		if p.Target.Kind == instrument.KindCluster && s.Namespace != "" {
			r.name = s.Namespace + "/" + s.Name
		}
		switch {
		case contains(full, s.Name):
			r.tier = "full tier · code"
		case contains(p.Verify.Services, s.Name):
			r.tier = "OBI · no code changes"
		case !s.Instrumentable():
			r.tier, r.on = "telemetry pipeline · skipped", false
		case s.OneShot:
			r.tier, r.on = "one-shot job · skipped", false
		case p.Target.Kind == instrument.KindCluster:
			r.tier, r.on = "namespace not chosen", false
		default:
			r.tier, r.on = "not instrumented", false
		}
		rows = append(rows, r)
	}
	return rows
}

// genaiComponents are the agent frameworks and LLM clients, by name.
func genaiComponents(cs []instrument.Component) []string {
	var out []string
	for _, c := range cs {
		if (c.Category == "agent-framework" || c.Category == "llm-client") && !contains(out, c.Name) {
			out = append(out, c.Name)
		}
	}
	return out
}

// renderDetectRows draws the rows: ✔ agent   anthropic · OBI.
func renderDetectRows(rows []detectRow) []string {
	more := 0
	if len(rows) > maxDetectRows {
		rows, more = rows[:maxDetectRows], len(rows)-maxDetectRows
	}
	w := 0
	for _, r := range rows {
		w = max(w, len([]rune(r.name)))
	}
	out := make([]string, 0, len(rows)+1)
	for _, r := range rows {
		mark, name := paint(sgrGreen, "✔"), termsafe.Line(r.name)
		if !r.on {
			mark, name = paint(sgrDim, "·"), paint(sgrDim, name)
		}
		pad := strings.Repeat(" ", w-len([]rune(r.name)))
		tags := ""
		if len(r.tags) > 0 {
			tags = paint(sgrDim, termsafe.Line(strings.Join(r.tags, " · "))+" · ")
		}
		tier := paint(sgrYellow, r.tier)
		if !r.on {
			tier = paint(sgrDim, r.tier)
		}
		out = append(out, "  "+mark+" "+name+pad+"  "+tags+tier)
	}
	if more > 0 {
		out = append(out, paint(sgrDim, fmt.Sprintf("    … and %d more", more)))
	}
	return out
}
