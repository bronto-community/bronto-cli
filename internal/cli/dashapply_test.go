package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

const testManifest = `name: Checkout API health
description: Requests, latency and errors
tags: {team: checkout}
widgets:
  - name: Request rate
    type: line
    queries:
      - name: requests
        dataset: .traces/checkout-api
        select: count(*)
        where: Span:kind = 'SPAN_KIND_SERVER'
  - name: p95 latency
    unit: nanoseconds
    queries:
      - {name: p95, dataset: checkout-api, select: Span:duration_nano, agg: p95,
         where: "Span:kind = 'SPAN_KIND_SERVER'", group_by: [Span:name]}
  - name: Error rate %
    queries:
      - {name: errors, dataset: .traces/checkout-api, select: count(*), where: "Span:status_code = 'STATUS_CODE_ERROR'"}
      - {name: total, dataset: .traces/checkout-api, select: count(*)}
    formula: errors / total * 100
`

func writeManifest(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dashboard.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustParse(t *testing.T, src string) *manifest {
	t.Helper()
	m, err := parseManifest("d.yaml", []byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

func TestParseManifestErrors(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"no name", "widgets: []", "d.yaml:1:1: the dashboard needs a name"},
		{"unknown top-level key", "name: x\nwidget: []", `d.yaml:2:1: unknown field "widget" in the dashboard`},
		{"not yaml", "name: [x", "not valid YAML"},
		{"two documents", "name: a\n---\nname: b", "d.yaml:3: a manifest holds one dashboard"},
		{"empty", "", "the file is empty"},
		{"unknown query key", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: count(*), wher: x}",
			`d.yaml:5:42: unknown field "wher" in a query`},
		{"no dataset", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {select: count(*)}",
			"d.yaml:5:9: a query needs a dataset (or from_expr, or from)"},
		{"two sources", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, from_expr: y, select: count(*)}",
			"use one of dataset, from_expr or from"},
		{"bare field without agg", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: Span:duration_nano}",
			`select "Span:duration_nano" is a field, so set agg`},
		{"unknown agg", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: x, agg: p42}",
			`unknown agg "p42"`},
		{"unknown unit", "name: x\nwidgets:\n  - name: w\n    unit: percentage\n    queries:\n      - {dataset: a/b, select: count(*)}",
			`d.yaml:4:11: unknown unit "percentage" (time: nanoseconds`},
		// #212: the API stores avg whatever reduce_to it is sent.
		{"reduce_to sum", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: count(*), reduce_to: sum}",
			`d.yaml:5:9: a query: reduce_to "sum" isn't possible: the API stores only avg`},
		{"formula reduce_to max", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {name: a, dataset: a/b, select: count(*)}\n    formulas:\n      - {name: f, expression: a * 2, reduce_to: max}",
			`d.yaml:7:9: a formula: reduce_to "max" isn't possible`},
		{"agg differs from the select's function", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: p95(x), agg: max}",
			`select "p95(x)" already aggregates with p95, and the API ignores a different agg`},
		{"agg none", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: count(*), agg: none}",
			"agg: none isn't possible"},
		{"agg_params without rate", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: a/b, select: x, agg: p90, agg_params: [count]}",
			"agg_params only work with agg: rate or histogram; the API drops them for p90"},
		{"sort on a line chart", "name: x\nwidgets:\n  - name: w\n    type: line\n    sort: value\n    queries:\n      - {dataset: a/b, select: count(*)}",
			`d.yaml:5:5: sort is a top-list setting; this widget is a line`},
		{"bad sort", "name: x\nwidgets:\n  - name: w\n    sort: biggest\n    queries:\n      - {dataset: a/b, select: count(*)}",
			`d.yaml:4:11: sort "biggest": use value or name`},
		{"sort and aux sortBy", "name: x\nwidgets:\n  - name: w\n    sort: name\n    aux: {sortBy: value}\n    queries:\n      - {dataset: a/b, select: count(*)}",
			"aux sets sortBy, which sort sets too"},
		{"formula mapping without expression", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {name: a, dataset: a/b, select: count(*)}\n    formula: {name: rate}",
			"a formula needs an expression"},
		{"unknown type", "name: x\nwidgets:\n  - name: w\n    type: lines\n    queries:\n      - {dataset: a/b, select: count(*)}",
			`d.yaml:3:5: widget "w": unknown type "lines"`},
		{"duplicate widget", "name: x\nwidgets:\n  - {name: w, queries: [{dataset: a/b, select: count(*)}]}\n  - {name: w, queries: [{dataset: a/b, select: count(*)}]}",
			`d.yaml:4:5: two widgets are named "w"`},
		{"formula refers to missing query", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {name: a, dataset: a/b, select: count(*)}\n    formula: a / b",
			`d.yaml:6:14: widget "w": formula refers to "b"`},
		{"empty formula", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {name: a, dataset: a/b, select: count(*)}\n    formula: \"\"",
			`d.yaml:6:14: widget "w": the formula is empty`},
		{"no queries", "name: x\nwidgets:\n  - {name: w}", `widget "w" needs at least one query`},
		{"too many queries", "name: x\nwidgets:\n  - name: w\n    queries: [" + strings.Repeat("{dataset: a/b, select: count(*)},", 7) + "]",
			"has 7 queries; a widget takes at most 6"},
		{"layout names unknown widget", "name: x\nwidgets:\n  - {name: w, queries: [{dataset: a/b, select: count(*)}]}\nlayout:\n  - {widget: v, x: 0, y: 0, w: 6, h: 4}",
			`d.yaml:5:5: layout names the widget "v"`},
		{"managed tag", "name: x\ntags: {managed-by: me}\nwidgets: []", `the tag "managed-by" is set by bronto dashboards apply`},
		{"space in query name with formula", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {name: my q, dataset: a/b, select: count(*)}\n    formula: x",
			`query name "my q" has a space`},
		{"ref with extra key", "name: x\nwidgets:\n  - {ref: Shared, type: line}", `unknown field "type" in a ref widget`},
		{"broken second document", "name: a\nwidgets: []\n---\nname: [b", "not valid YAML"},
		{"empty dataset list", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: [], select: count(*)}",
			`d.yaml:5:10: a query: dataset is empty`},
		{"null dataset", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: null, select: count(*)}",
			"dataset is empty"},
		{"empty from_expr", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {from_expr: '', select: count(*)}",
			"from_expr is empty"},
		{"empty from", "name: x\nwidgets:\n  - name: w\n    queries:\n      - {from: [], select: count(*)}",
			"from is empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseManifest("d.yaml", []byte(c.src))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v\nwant it to contain %q", err, c.want)
			}
		})
	}
}

// Every problem in a file is reported, in file order.
func TestParseManifestReportsAllErrorsInOrder(t *testing.T) {
	_, err := parseManifest("d.yaml", []byte("name: x\nwidgets:\n  - name: w\n    type: nope\n    queries:\n      - {dataset: a/b, select: f}\n  - {ref: ''}\n"))
	if err == nil {
		t.Fatal("expected errors")
	}
	msg := err.Error()
	i, j, k := strings.Index(msg, ":3:5:"), strings.Index(msg, ":6:9:"), strings.Index(msg, ":7:5:")
	if i < 0 || j < 0 || k < 0 || i >= j || j >= k {
		t.Fatalf("want three errors in line order:\n%s", msg)
	}
}

func TestResolveDefaults(t *testing.T) {
	m := mustParse(t, testManifest)
	ds := []datasetInfo{{name: "checkout-api", collection: ".traces", id: "aaaaaaaa-aaaa-aaaa-aaaa-00000000d501"}}
	want, err := m.resolve(lookupIn(ds))
	if err != nil {
		t.Fatal(err)
	}
	req := want.Widgets[0].Def.Queries[0]
	wantFrom := `"collection" = '.traces' AND "dataset" = 'checkout-api'`
	if req.FromExpr != wantFrom || req.Aggregation[0].Time != "count" || req.Aggregation[0].ReduceTo != "avg" ||
		req.Select[0] != "count(*)" || req.Where != "Span:kind = 'SPAN_KIND_SERVER'" || req.Groups == nil {
		t.Fatalf("request query = %+v", req)
	}
	p95 := want.Widgets[1].Def.Queries[0]
	if p95.Aggregation[0].Time != "p95" || p95.FromExpr != wantFrom || p95.UnitConfig["input"] != "nanoseconds" ||
		p95.UnitConfig["type"] != "time" || p95.UnitConfig["output"] != "auto" || p95.Groups[0] != "Span:name" {
		t.Fatalf("p95 query = %+v", p95)
	}
	errs := want.Widgets[2].Def
	if len(errs.Formulas) != 1 || errs.Formulas[0].Name != "value" || errs.Formulas[0].Expression != "errors / total * 100" ||
		errs.Formulas[0].Aggregation.ReduceTo != "avg" || errs.Queries[1].Where != "" {
		t.Fatalf("error rate = %+v", errs)
	}
	if *want.Description != "Requests, latency and errors" || want.Tags["team"] != "checkout" || want.Layout != nil {
		t.Fatalf("dashboard = %+v", want)
	}
}

func TestDefaultAgg(t *testing.T) {
	for sel, want := range map[string]string{
		"count(*)": "count", "p95(Span:duration_nano)": "p95", "AVERAGE(x)": "average", "Median(x)": "median", "SUM(bytes)": "sum",
		"Span:duration_nano": "", "frobnicate(x)": "",
	} {
		if got := defaultAgg(sel); got != want {
			t.Errorf("defaultAgg(%q) = %q, want %q", sel, got, want)
		}
	}
}

func TestFromExprRoundTrip(t *testing.T) {
	one := []datasetInfo{{collection: ".traces", name: "checkout-api"}}
	two := []datasetInfo{{collection: ".traces", name: "a"}, {collection: "prod", name: "b"}}
	e1, _ := fromExprFor(one)
	e2, _ := fromExprFor(two)
	if e1 != `"collection" = '.traces' AND "dataset" = 'checkout-api'` {
		t.Fatalf("one = %s", e1)
	}
	if e2 != `("collection" = '.traces' AND "dataset" = 'a') OR ("collection" = 'prod' AND "dataset" = 'b')` {
		t.Fatalf("two = %s", e2)
	}
	if refs, ok := parseFromExpr(e2); !ok || strings.Join(refs, ",") != ".traces/a,prod/b" {
		t.Fatalf("parse two = %v %v", refs, ok)
	}
	for _, other := range []string{`"collection" = '.traces'`, `metric_name IN ('x')`,
		`"collection" = 'a' AND "dataset" = 'b' OR x`, `("collection" = 'a' AND "dataset" = 'b')`} {
		if _, ok := parseFromExpr(other); ok {
			t.Errorf("parseFromExpr(%q) should not match", other)
		}
	}
	if _, err := fromExprFor([]datasetInfo{{collection: "c", name: "it's"}}); err == nil {
		t.Error("a quote in a dataset name should be refused")
	}
}

func TestDatasetLookup(t *testing.T) {
	ds := []datasetInfo{
		{name: "checkout-api", collection: ".traces", id: "aaaaaaaa-aaaa-aaaa-aaaa-00000000d501"},
		{name: "payments", collection: ".traces", id: "aaaaaaaa-aaaa-aaaa-aaaa-00000000d502"},
		{name: "payments", collection: "prod", id: "aaaaaaaa-aaaa-aaaa-aaaa-00000000d503"},
	}
	look := lookupIn(ds)
	for ref, want := range map[string]string{
		"checkout-api": ".traces/checkout-api", ".traces/payments": ".traces/payments",
		"aaaaaaaa-aaaa-aaaa-aaaa-00000000d503": "prod/payments",
	} {
		d, err := look(ref)
		if err != nil || d.qualified() != want {
			t.Errorf("lookup(%q) = %v, %v; want %s", ref, d.qualified(), err, want)
		}
	}
	if _, err := look("payments"); err == nil || !strings.Contains(err.Error(), ".traces/payments, prod/payments") {
		t.Errorf("ambiguous name: %v", err)
	}
	if _, err := look("nope"); err == nil {
		t.Error("missing dataset should fail")
	}
	// Several datasets OR-join into one from_expr.
	m := mustParse(t, "name: x\nwidgets:\n  - name: w\n    queries:\n      - {dataset: [checkout-api, prod/payments], select: count(*)}")
	want, err := m.resolve(look)
	if err != nil {
		t.Fatal(err)
	}
	if got := want.Widgets[0].Def.Queries[0].FromExpr; got != `("collection" = '.traces' AND "dataset" = 'checkout-api') OR ("collection" = 'prod' AND "dataset" = 'payments')` {
		t.Fatalf("from_expr = %s", got)
	}
}

// --- plan ---------------------------------------------------------------

const (
	pDash  = "dddddddd-0000-0000-0000-000000000001"
	pW1    = "dddddddd-0000-0000-0000-0000000000a1"
	pW2    = "dddddddd-0000-0000-0000-0000000000a2"
	pShare = "dddddddd-0000-0000-0000-0000000000a3"
	pD1    = "dddddddd-0000-0000-0000-0000000000b1"
	pD2    = "dddddddd-0000-0000-0000-0000000000b2"
)

func planFixture(t *testing.T, src string) *wantDashboard {
	t.Helper()
	m := mustParse(t, src)
	want, err := m.resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	return want
}

const planManifestSrc = `name: D
widgets:
  - name: Requests
    queries: [{name: r, from_expr: x, select: count(*)}]
  - name: Errors
    queries: [{name: e, from_expr: x, select: count(*), where: "s = 'E'"}]
`

func ownedTags() map[string]string {
	return map[string]string{tagManagedBy: tagManagedByValue, tagOwner: pDash}
}

// liveFor is the live state an earlier apply of planManifestSrc left.
func liveFor(t *testing.T) *liveState {
	want := planFixture(t, planManifestSrc)
	d1, d2 := want.Widgets[0].Def, want.Widgets[1].Def
	d1.ID, d2.ID = pD1, pD2
	return &liveState{
		Dashboard: &liveDashboard{ID: pDash, Name: "D", Tags: map[string]string{tagManagedBy: tagManagedByValue},
			WidgetIDs: []string{pW1, pW2}},
		Widgets: []liveWidget{
			{ID: pW1, Name: "Requests", Type: "line", MetricIDs: []string{pD1}, Tags: ownedTags(), Aux: map[string]any{}},
			{ID: pW2, Name: "Errors", Type: "line", MetricIDs: []string{pD2}, Tags: ownedTags()},
			{ID: pShare, Name: "Shared", Type: "score", MetricIDs: []string{"dddddddd-0000-0000-0000-0000000000b9"}},
		},
		Defs: map[string]apiDef{pD1: d1, pD2: d2},
	}
}

func actions(p *dashPlan) string {
	var out []string
	for _, w := range p.Widgets {
		out = append(out, w.Name+":"+w.Action)
	}
	return strings.Join(out, " ")
}

func TestComputePlan(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		live     func(*testing.T) *liveState
		actions  string
		writes   int
		check    func(*testing.T, *dashPlan)
	}{
		{
			name: "create from scratch", manifest: planManifestSrc,
			live:    func(*testing.T) *liveState { return &liveState{Defs: map[string]apiDef{}} },
			actions: "Requests:create Errors:create",
			// dashboard + managed-by tag, then 5 per widget
			writes: 2 + 10,
			check: func(t *testing.T, p *dashPlan) {
				if p.Dashboard.Action != actCreate || len(p.Dashboard.Tags) != 1 || p.Dashboard.Tags[0].Name != tagManagedBy {
					t.Errorf("dashboard = %+v", p.Dashboard)
				}
			},
		},
		{
			name: "no-op", manifest: planManifestSrc, live: liveFor,
			actions: "Requests:unchanged Errors:unchanged", writes: 0,
		},
		{
			name:     "change query: new definition, repoint, delete old",
			manifest: strings.Replace(planManifestSrc, `where: "s = 'E'"`, `where: "s = 'ERROR'"`, 1),
			live:     liveFor, actions: "Requests:unchanged Errors:update", writes: 3,
			check: func(t *testing.T, p *dashPlan) {
				ch := p.Widgets[1]
				if !ch.NewDefinition || !ch.UpdateWidget || len(ch.DeleteDefinitions) != 1 || ch.DeleteDefinitions[0] != pD2 {
					t.Errorf("errors change = %+v", ch)
				}
				if !strings.Contains(strings.Join(ch.Details, "\n"), `query e: where: "s = 'E'" -> "s = 'ERROR'"`) {
					t.Errorf("details = %v", ch.Details)
				}
			},
		},
		{
			name:     "remove widget: delete widget and its definition",
			manifest: "name: D\nwidgets:\n  - name: Requests\n    queries: [{name: r, from_expr: x, select: count(*)}]\n",
			live:     liveFor, actions: "Requests:unchanged Errors:delete", writes: 2,
			check: func(t *testing.T, p *dashPlan) {
				if d := p.Widgets[1].DeleteDefinitions; len(d) != 1 || d[0] != pD2 {
					t.Errorf("delete definitions = %v", d)
				}
			},
		},
		{
			name:     "ref widget: attach, never owned",
			manifest: planManifestSrc + "  - ref: Shared\n",
			live:     liveFor, actions: "Requests:unchanged Errors:unchanged Shared:attach", writes: 1,
			check: func(t *testing.T, p *dashPlan) {
				if w := p.Widgets[2]; !w.Ref || w.Adopt || w.NewDefinition {
					t.Errorf("ref change = %+v", w)
				}
			},
		},
		{
			name: "ref widget removed from the file: detach only", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.WidgetIDs = append(l.Dashboard.WidgetIDs, pShare)
				return l
			},
			actions: "Requests:unchanged Errors:unchanged Shared:detach", writes: 1,
			check: func(t *testing.T, p *dashPlan) {
				if d := p.Widgets[2]; len(d.DeleteDefinitions) != 0 {
					t.Errorf("a detach must not delete definitions: %+v", d)
				}
			},
		},
		{
			name: "unowned attached widget with the manifest's name is adopted", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Widgets[1].Tags = nil // created in the web UI
				return l
			},
			actions: "Requests:unchanged Errors:update", writes: 2,
			check: func(t *testing.T, p *dashPlan) {
				if ch := p.Widgets[1]; !ch.Adopt || ch.NewDefinition || ch.UpdateWidget {
					t.Errorf("adopt = %+v", ch)
				}
			},
		},
		{
			name: "a widget owned by another dashboard isn't adopted", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Widgets[1].Tags = map[string]string{tagManagedBy: tagManagedByValue, tagOwner: "other"}
				return l
			},
			actions: "Requests:unchanged Errors:create Errors:detach", writes: 6,
		},
		{
			name:     "a definition another widget also plots isn't deleted",
			manifest: "name: D\nwidgets:\n  - name: Requests\n    queries: [{name: r, from_expr: x, select: count(*)}]\n",
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Widgets[2].MetricIDs = []string{pD2}
				return l
			},
			actions: "Requests:unchanged Errors:delete", writes: 1,
			check: func(t *testing.T, p *dashPlan) {
				if len(p.Widgets[1].DeleteDefinitions) != 0 {
					t.Errorf("shared definition scheduled for delete: %+v", p.Widgets[1])
				}
			},
		},
		{
			name: "an owned widget that was detached is re-attached", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.WidgetIDs = []string{pW1}
				return l
			},
			actions: "Requests:unchanged Errors:update", writes: 1,
		},
		{
			// The run stopped after POST /widgets, before attach and tags:
			// the widget is recognized by its marked definition, not
			// created again.
			name: "a widget an interrupted run created is finished, not duplicated", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.WidgetIDs = []string{pW1}
				l.Widgets[1].Tags = nil
				d := l.Defs[pD2]
				d.Description = definitionMarker(pDash)
				l.Defs[pD2] = d
				return l
			},
			actions: "Requests:unchanged Errors:update", writes: 3, // two tags and the attach
			check: func(t *testing.T, p *dashPlan) {
				if ch := p.Widgets[1]; !ch.Adopt || !ch.Attach || ch.NewDefinition || ch.ID != pW2 {
					t.Errorf("errors change = %+v", ch)
				}
			},
		},
		{
			// It can't be told apart from a released ref widget someone
			// detached, so it is never deleted.
			name:     "an interrupted run's widget is left alone when the manifest drops it",
			manifest: "name: D\nwidgets:\n  - name: Requests\n    queries: [{name: r, from_expr: x, select: count(*)}]\n",
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.WidgetIDs = []string{pW1}
				l.Widgets[1].Tags = nil
				d := l.Defs[pD2]
				d.Description = definitionMarker(pDash)
				l.Defs[pD2] = d
				return l
			},
			actions: "Requests:unchanged", writes: 0,
		},
		{
			name:     "an owned widget turned into a ref is released, not kept owned",
			manifest: "name: D\nwidgets:\n  - name: Requests\n    queries: [{name: r, from_expr: x, select: count(*)}]\n  - ref: Errors\n",
			live:     liveFor, actions: "Requests:unchanged Errors:update", writes: 2,
			check: func(t *testing.T, p *dashPlan) {
				if ch := p.Widgets[1]; !ch.Ref || !ch.Release || len(ch.DeleteDefinitions) != 0 {
					t.Errorf("ref change = %+v", ch)
				}
			},
		},
		{
			name: "an orphaned definition from an interrupted run is deleted", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Defs["dddddddd-0000-0000-0000-0000000000bf"] = apiDef{ID: "x", Description: definitionMarker(pDash)}
				l.Defs["dddddddd-0000-0000-0000-0000000000be"] = apiDef{ID: "y", Description: "someone else's"}
				return l
			},
			actions: "Requests:unchanged Errors:unchanged", writes: 1,
			check: func(t *testing.T, p *dashPlan) {
				if len(p.Orphans) != 1 || p.Orphans[0] != "dddddddd-0000-0000-0000-0000000000bf" {
					t.Errorf("orphans = %v", p.Orphans)
				}
			},
		},
		{
			name: "tags: authoritative when present", manifest: "name: D\ntags: {team: a}\n" + strings.TrimPrefix(planManifestSrc, "name: D\n"),
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.Tags = map[string]string{tagManagedBy: tagManagedByValue, "team": "b", "old": "x"}
				return l
			},
			actions: "Requests:unchanged Errors:unchanged", writes: 2,
			check: func(t *testing.T, p *dashPlan) {
				got := compactJSON(p.Dashboard.Tags)
				if got != `[{"name":"team","value":"a","op":"update"},{"name":"old","op":"delete"}]` {
					t.Errorf("tags = %s", got)
				}
			},
		},
		{
			name: "a dashboard made from a template is detached before it changes", manifest: planManifestSrc + "  - ref: Shared\n",
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.Template = &dashTemplateRef{ID: "tmpl-1"}
				return l
			},
			actions: "Requests:unchanged Errors:unchanged Shared:attach", writes: 2,
			check: func(t *testing.T, p *dashPlan) {
				if p.Dashboard.DetachTemplate != "tmpl-1" || !strings.Contains(p.Dashboard.Details[0], "detach from template tmpl-1") {
					t.Errorf("dashboard = %+v", p.Dashboard)
				}
			},
		},
		{
			name: "a template dashboard with nothing to change stays attached to its template", manifest: planManifestSrc,
			live: func(t *testing.T) *liveState {
				l := liveFor(t)
				l.Dashboard.Template = &dashTemplateRef{ID: "tmpl-1"}
				return l
			},
			actions: "Requests:unchanged Errors:unchanged", writes: 0,
			check: func(t *testing.T, p *dashPlan) {
				if p.Dashboard.DetachTemplate != "" {
					t.Errorf("detached without a change: %+v", p.Dashboard)
				}
			},
		},
		{
			name:     "description change is a warning, not a write",
			manifest: "name: D\ndescription: new\n" + strings.TrimPrefix(planManifestSrc, "name: D\n"),
			live:     liveFor, actions: "Requests:unchanged Errors:unchanged", writes: 0,
			check: func(t *testing.T, p *dashPlan) {
				if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "can't change a dashboard's description") {
					t.Errorf("warnings = %v", p.Warnings)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := computePlan(planFixture(t, c.manifest), c.live(t))
			if err != nil {
				t.Fatal(err)
			}
			if got := actions(p); got != c.actions {
				t.Errorf("actions = %s\nwant      %s", got, c.actions)
			}
			if p.Writes != c.writes {
				t.Errorf("writes = %d, want %d", p.Writes, c.writes)
			}
			if c.check != nil {
				c.check(t, p)
			}
		})
	}
}

func TestComputePlanConflicts(t *testing.T) {
	two := func(t *testing.T) *liveState {
		l := liveFor(t)
		l.Widgets = append(l.Widgets, liveWidget{ID: "dddddddd-0000-0000-0000-0000000000a9", Name: "Shared"})
		return l
	}
	if _, err := computePlan(planFixture(t, planManifestSrc+"  - ref: Shared\n"), two(t)); err == nil ||
		!strings.Contains(err.Error(), `2 widgets are named "Shared"`) {
		t.Fatalf("ambiguous ref: %v", err)
	}
	if _, err := computePlan(planFixture(t, planManifestSrc+"  - ref: Nope\n"), liveFor(t)); err == nil ||
		!strings.Contains(err.Error(), `no widget named "Nope"`) {
		t.Fatalf("missing ref: %v", err)
	}
	dup := liveFor(t)
	dup.Widgets = append(dup.Widgets, liveWidget{ID: "dddddddd-0000-0000-0000-0000000000a8", Name: "Errors", Tags: ownedTags()})
	if _, err := computePlan(planFixture(t, planManifestSrc), dup); err == nil ||
		!strings.Contains(err.Error(), `2 widgets named "Errors" belong to this dashboard`) {
		t.Fatalf("duplicate owned: %v", err)
	}
}

// --- end to end against the fake org --------------------------------------

func applyJSON(t *testing.T, f *fakeOrg, path string, extra ...string) map[string]any {
	t.Helper()
	args := append([]string{"dashboards", "apply", "-f", path, "-o", "json"}, extra...)
	out, stderr, err := runResource(t, f.handler, "", args...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, stderr)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("apply -o json: %v\n%s", err, out)
	}
	return doc
}

func TestApplyEndToEnd(t *testing.T) {
	f := newFakeOrg(t)
	path := writeManifest(t, testManifest)

	// Dry run first: nothing written.
	doc := applyJSON(t, f, path, "--dry-run")
	if f.writeCount() != 0 || doc["dry_run"] != true || doc["writes"].(float64) != 2+1+15 {
		t.Fatalf("dry run: %d writes made, plan %v", f.writeCount(), doc["writes"])
	}

	doc = applyJSON(t, f, path)
	// dashboard, managed-by + team tags, 3 widgets x 5
	if got := f.writeCount(); got != 18 || doc["writes"].(float64) != 18 {
		t.Fatalf("first apply: %d writes (%v): %v", got, doc["writes"], f.writes)
	}
	dash := f.dashboardByName("Checkout API health")
	if dash == nil || len(strs(dash["widget_ids"])) != 3 || dash["tags"].(map[string]any)["team"] != "checkout" ||
		dash["description"] != "Requests, latency and errors" {
		t.Fatalf("dashboard = %v", dash)
	}
	dashID := dash["id"].(string)
	errW := f.widgetByName("Error rate %")
	tags := errW["tags"].(map[string]any)
	if tags[tagManagedBy] != tagManagedByValue || tags[tagOwner] != dashID {
		t.Fatalf("widget tags = %v", tags)
	}
	def := f.defs[strs(errW["metric_ids"])[0]]
	if def["description"] != definitionMarker(dashID) || len(def["formulas"].([]any)) != 1 {
		t.Fatalf("definition = %v", def)
	}

	// Re-apply: zero writes.
	f.resetWrites()
	applyJSON(t, f, path)
	if f.writeCount() != 0 {
		t.Fatalf("re-apply wrote: %v", f.writes)
	}

	// Change one query: a new definition, the widget repointed, the old
	// definition deleted, in that order.
	p95 := f.widgetByName("p95 latency")
	oldDef := strs(p95["metric_ids"])[0]
	f.resetWrites()
	changed := writeManifest(t, strings.Replace(testManifest, "agg: p95", "agg: p99", 1))
	applyJSON(t, f, changed)
	if got := strings.Join(f.writes, ", "); got != "POST /metrics/definitions, PUT /widgets/"+p95["id"].(string)+", DELETE /metrics/definitions/"+oldDef {
		t.Fatalf("change query writes = %s", got)
	}
	if _, still := f.defs[oldDef]; still {
		t.Fatal("old definition not deleted")
	}
	newDef := strs(f.widgetByName("p95 latency")["metric_ids"])[0]
	if newDef == oldDef || f.defs[newDef]["queries"].([]any)[0].(map[string]any)["aggregation"].([]any)[0].(map[string]any)["time"] != "p99" {
		t.Fatalf("widget not repointed to a p99 definition: %v", f.defs[newDef])
	}

	// Remove a widget: it and its definition go.
	errDef := strs(errW["metric_ids"])[0]
	f.resetWrites()
	removed := writeManifest(t, strings.SplitN(strings.Replace(testManifest, "agg: p95", "agg: p99", 1), "  - name: Error rate %", 2)[0])
	applyJSON(t, f, removed)
	if f.widgetByName("Error rate %") != nil || f.defs[errDef] != nil || f.writeCount() != 2 {
		t.Fatalf("remove widget: writes %v", f.writes)
	}
	if len(strs(f.dashboardByName("Checkout API health")["widget_ids"])) != 2 {
		t.Fatal("removed widget still attached")
	}

	// Export, then apply the export: no writes.
	out, stderr, err := runResource(t, f.handler, "", "dashboards", "export", "Checkout API health")
	if err != nil {
		t.Fatalf("export: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "Note:") {
		t.Errorf("a managed dashboard's export shouldn't print notes: %s", stderr)
	}
	for _, want := range []string{"name: Checkout API health", "dataset: .traces/checkout-api", "unit: nanoseconds",
		"agg: p99", "team: checkout", "group_by:"} {
		if !strings.Contains(out, want) {
			t.Errorf("export missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "agg: count") || strings.Contains(out, "reduce_to") || strings.Contains(out, "layout") {
		t.Errorf("export should leave defaults and the empty layout out:\n%s", out)
	}
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, out))
	if f.writeCount() != 0 {
		t.Fatalf("export -> apply wrote: %v\n%s", f.writes, out)
	}
}

// A dashboard built elsewhere: export writes every widget inline with a
// note, and applying the export adopts them (tags only), after which a
// re-apply is a no-op.
func TestExportUnmanagedThenApplyAdopts(t *testing.T) {
	f := newFakeOrg(t)
	f.defs["aaaaaaaa-aaaa-aaaa-aaaa-0000000000f1"] = map[string]any{"id": "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f1", "name": "x",
		"queries": []any{map[string]any{"name": "errors", "select": []any{"count(*)"}, "where": "",
			"from_expr": `"collection" = '.traces' AND "dataset" = 'payments'`, "groups": []any{"Resource:service.name"},
			"aggregation": []any{map[string]any{"time": "count", "reduce_to": "avg"}}},
			map[string]any{"name": "total", "select": []any{"count(*)"}, "where": "", "from_expr": `"collection" = '.traces'`,
				"aggregation": []any{map[string]any{"time": "count", "reduce_to": "avg"}}}},
		"formulas": []any{map[string]any{"name": "pct", "expression": "errors / total * 100", "aggregation": map[string]any{"reduce_to": "avg"}}}}
	f.widgets["aaaaaaaa-aaaa-aaaa-aaaa-0000000000f2"] = map[string]any{"id": "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f2", "name": "UI widget",
		"type": "top-list", "description": "made by hand",
		"aux":        map[string]any{"sortBy": "name", "sortDirection": "asc", "queryMode": "visual"},
		"metric_ids": []any{"aaaaaaaa-aaaa-aaaa-aaaa-0000000000f1"}, "widget_ids": []any{}, "tags": map[string]any{}}
	f.widgets["aaaaaaaa-aaaa-aaaa-aaaa-0000000000f3"] = map[string]any{"id": "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f3", "name": "Group",
		"type": "group", "metric_ids": []any{}, "widget_ids": []any{"aaaaaaaa-aaaa-aaaa-aaaa-0000000000f2"}, "tags": map[string]any{}}
	f.dashboards["aaaaaaaa-aaaa-aaaa-aaaa-0000000000f4"] = map[string]any{"id": "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f4", "name": "UI dash",
		"description": "", "tags": map[string]any{"env": "prod"},
		"widget_ids": []any{"aaaaaaaa-aaaa-aaaa-aaaa-0000000000f2", "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f3"},
		"layout":     map[string]any{"widget_layouts": []any{map[string]any{"id": "aaaaaaaa-aaaa-aaaa-aaaa-0000000000f2", "x": 0, "y": 0, "w": 6, "h": 4}}}}

	out, stderr, err := runResource(t, f.handler, "", "dashboards", "export", "UI dash")
	if err != nil {
		t.Fatalf("export: %v\n%s", err, stderr)
	}
	// The web UI's top-list sort becomes sort:, the rest of aux stays aux,
	// and the one named formula is written as formula: {name, expression}.
	for _, want := range []string{"ref: Group", "name: UI widget", "type: top-list", `from_expr: '"collection" = ''.traces'''`,
		"dataset: .traces/payments", "formula:\n      name: pct\n      expression: errors / total * 100", "sort: name asc",
		"aux:\n      queryMode: visual", "layout:", "widget: UI widget", "env: prod"} {
		if !strings.Contains(out, want) {
			t.Errorf("export missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(stderr, `widget "Group" is exported as ref: it is a group widget`) ||
		!strings.Contains(stderr, `1 widget weren't created by bronto dashboards apply ("UI widget")`) {
		t.Errorf("notes:\n%s", stderr)
	}

	path := writeManifest(t, out)
	f.resetWrites()
	applyJSON(t, f, path)
	// managed-by on the dashboard, two ownership tags on the widget.
	if got := strings.Join(f.writes, ", "); got != "POST /tags, POST /tags, POST /tags" {
		t.Fatalf("adopt writes = %s", got)
	}
	f.resetWrites()
	applyJSON(t, f, path)
	if f.writeCount() != 0 {
		t.Fatalf("second apply wrote: %v", f.writes)
	}
}

func TestApplyAmbiguousDashboard(t *testing.T) {
	f := newFakeOrg(t)
	for _, id := range []string{"aaaaaaaa-aaaa-aaaa-aaaa-0000000000c1", "aaaaaaaa-aaaa-aaaa-aaaa-0000000000c2"} {
		f.dashboards[id] = map[string]any{"id": id, "name": "Checkout API health", "tags": map[string]any{}}
	}
	_, stderr, err := runResource(t, f.handler, "", "dashboards", "apply", "-f", writeManifest(t, testManifest))
	if err == nil || !strings.Contains(err.Error(), `2 dashboards are named "Checkout API health"`) ||
		!strings.Contains(err.Error(), "aaaaaaaa-aaaa-aaaa-aaaa-0000000000c1") {
		t.Fatalf("err = %v\n%s", err, stderr)
	}
	if f.writeCount() != 0 {
		t.Fatalf("wrote: %v", f.writes)
	}
}

func TestApplyHumanOutput(t *testing.T) {
	f := newFakeOrg(t)
	out, stderr, err := runResource(t, f.handler, "", "dashboards", "apply", "-f", writeManifest(t, testManifest), "--dry-run", "-o", "table")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`dashboard "Checkout API health": create`, `+ widget "Request rate": create`,
		"line, 1 query", "2 queries, 1 formula", "tag team: add checkout"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(stderr, "Dry run: apply would make 18 API writes; nothing was changed.") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestApplyDirectoryAndStdin(t *testing.T) {
	f := newFakeOrg(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("name: A\nwidgets: []\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.yml"), []byte("name: B\nwidgets: []\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o600)
	if _, stderr, err := runResource(t, f.handler, "", "dashboards", "apply", "-f", dir, "-o", "json"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if f.dashboardByName("A") == nil || f.dashboardByName("B") == nil {
		t.Fatal("directory apply missed a file")
	}
	if _, stderr, err := runResource(t, f.handler, "name: C\nwidgets: []\n", "dashboards", "apply", "-f", "-", "-o", "json"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if f.dashboardByName("C") == nil {
		t.Fatal("stdin apply")
	}
	// The same dashboard in two files is refused before any request.
	_ = os.WriteFile(filepath.Join(dir, "c.yaml"), []byte("name: A\nwidgets: []\n"), 0o600)
	f.resetWrites()
	if _, _, err := runResource(t, f.handler, "", "dashboards", "apply", "-f", dir); err == nil ||
		!strings.Contains(err.Error(), `the dashboard "A" is also declared in`) {
		t.Fatalf("duplicate dashboard: %v", err)
	}
}

func TestValidate(t *testing.T) {
	f := newFakeOrg(t)
	path := writeManifest(t, testManifest)
	_, stderr, err := runResource(t, f.handler, "", "dashboards", "validate", "-f", path)
	if err != nil || !strings.Contains(stderr, `✓ `+path+`: dashboard "Checkout API health", 3 widgets`) {
		t.Fatalf("offline: %v\n%s", err, stderr)
	}
	if len(f.writes) != 0 {
		t.Fatal("offline validate made requests")
	}

	_, stderr, err = runResource(t, f.handler, "", "dashboards", "validate", "-f", path, "--live")
	if err != nil || !strings.Contains(stderr, `✓ widget "Request rate": 1 series`) || !strings.Contains(stderr, "0 problems, 0 warnings") {
		t.Fatalf("live: %v\n%s", err, stderr)
	}
	// validate --live saves nothing: its searches are the only POSTs.
	for _, w := range f.writes {
		if w != "POST /timeseries/search" {
			t.Fatalf("validate --live wrote %s", w)
		}
	}

	f.series = 0
	_, stderr, err = runResource(t, f.handler, "", "dashboards", "validate", "-f", path, "--live")
	if err != nil || !strings.Contains(stderr, "every series is zero over 24h") || !strings.Contains(stderr, "3 warnings") {
		t.Fatalf("zero: %v\n%s", err, stderr)
	}

	f.searchErr = true
	_, stderr, err = runResource(t, f.handler, "", "dashboards", "validate", "-f", path, "--live")
	if err == nil || !strings.Contains(err.Error(), "problems in the dashboard manifests") || !strings.Contains(stderr, "the API rejected its queries") {
		t.Fatalf("rejected: %v\n%s", err, stderr)
	}

	bad := writeManifest(t, "name: x\nwidgets:\n  - {name: w, queries: [{dataset: nope/nope, select: count(*)}]}\n")
	f.searchErr = false
	_, stderr, err = runResource(t, f.handler, "", "dashboards", "validate", "-f", bad, "--live")
	if err == nil || !strings.Contains(stderr, `no dataset "nope/nope"`) {
		t.Fatalf("missing dataset: %v\n%s", err, stderr)
	}
}

// TestValidateLiveShowsServerMessage: a 412 from /timeseries/search (the
// percentile + group_by limit) reaches the output with the server's text.
func TestValidateLiveShowsServerMessage(t *testing.T) {
	const msg = "Percentile functions cannot be used with GROUP BY when there are more than 1000 groups in the selected time range"
	f := newFakeOrg(t)
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/timeseries/search" {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"message":"` + msg + `"}`))
			return
		}
		f.handler(w, r)
	}
	_, stderr, err := runResource(t, handler, "", "dashboards", "validate", "-f", writeManifest(t, testManifest), "--live")
	if err == nil || !strings.Contains(stderr, "the API rejected its queries") || !strings.Contains(stderr, msg) {
		t.Fatalf("412: %v\n%s", err, stderr)
	}
}

func TestExportOutputFormats(t *testing.T) {
	f := newFakeOrg(t)
	applyJSON(t, f, writeManifest(t, testManifest))
	out, _, err := runResource(t, f.handler, "", "dashboards", "export", "Checkout API health", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil || m["name"] != "Checkout API health" {
		t.Fatalf("json export: %v\n%s", err, out)
	}
	// The JSON export applies too (JSON is YAML).
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, out))
	if f.writeCount() != 0 {
		t.Fatalf("json export -> apply wrote %v", f.writes)
	}
	if _, _, err := runResource(t, f.handler, "", "dashboards", "export", "Checkout API health", "-o", "csv"); err == nil {
		t.Fatal("export -o csv should fail")
	}
}

// A dashboard made from a template rejects changes until it is detached
// (live, #207): apply detaches it first, and only when it changes it.
func TestApplyDetachesTemplateDashboard(t *testing.T) {
	f := newFakeOrg(t)
	dashID := "aaaaaaaa-aaaa-aaaa-aaaa-0000000000e9"
	f.dashboards[dashID] = map[string]any{"id": dashID, "name": "From template", "description": "",
		"tags": map[string]any{tagManagedBy: tagManagedByValue}, "widget_ids": []any{},
		"template": map[string]any{"id": "tmpl-1", "arguments": map[string]any{}}}
	applyJSON(t, f, writeManifest(t, "name: From template\nwidgets: []\n"))
	if f.writeCount() != 0 {
		t.Fatalf("nothing to change, but wrote %v", f.writes)
	}
	doc := applyJSON(t, f, writeManifest(t,
		"name: From template\nwidgets:\n  - {name: w, queries: [{dataset: checkout-api, select: count(*)}]}\n"))
	if f.writes[0] != "POST /dashboards/"+dashID+"/detach-from-template" ||
		doc["dashboard"].(map[string]any)["detach_template"] != "tmpl-1" {
		t.Fatalf("writes = %v, plan = %v", f.writes, doc["dashboard"])
	}
	if len(strs(f.dashboards[dashID]["widget_ids"])) != 1 {
		t.Fatal("widget not attached after the detach")
	}
}

// Turning an inline widget into a ref releases it: removing the ref later
// only detaches the widget.
func TestApplyRefReleasesOwnership(t *testing.T) {
	f := newFakeOrg(t)
	applyJSON(t, f, writeManifest(t, testManifest))
	errW := f.widgetByName("Error rate %")
	asRef := strings.SplitN(testManifest, "  - name: Error rate %", 2)[0] + "  - ref: Error rate %\n"
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, asRef))
	if got := strings.Join(f.writes, ", "); got != "DELETE /tags, DELETE /tags" {
		t.Fatalf("release writes = %s", got)
	}
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, strings.SplitN(testManifest, "  - name: Error rate %", 2)[0]))
	if got := strings.Join(f.writes, ", "); f.widgetByName("Error rate %") == nil || len(strs(errW["metric_ids"])) != 1 ||
		got != "DELETE /dashboards/"+f.dashboardByName("Checkout API health")["id"].(string)+"/widgets/"+errW["id"].(string) {
		t.Fatalf("removing the ref should only detach: %s", got)
	}
}

func TestLeftoverDefinitionHint(t *testing.T) {
	err := leftoverDefinition(clierr.New("api_server_error", "Bronto API returned 500"), "d-1")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "api_server_error" ||
		!strings.Contains(ce.Hint, "bronto metrics definitions delete d-1 --yes") {
		t.Fatalf("err = %#v", err)
	}
}

func TestValidateLiveFormulasAndRefs(t *testing.T) {
	f := newFakeOrg(t)
	applyJSON(t, f, writeManifest(t, testManifest))
	// The inputs have data, the plotted formula is zero: warn.
	zero := 0.0
	f.formula = &zero
	_, stderr, err := runResource(t, f.handler, "", "dashboards", "validate", "-f", writeManifest(t, testManifest), "--live")
	if err != nil || !strings.Contains(stderr, `! widget "Error rate %"`) || !strings.Contains(stderr, "1 warning") {
		t.Fatalf("formula zero: %v\n%s", err, stderr)
	}
	// Two widgets named Shared, one on the dashboard: the ref resolves
	// to that one, as apply does.
	for _, id := range []string{"aaaaaaaa-aaaa-aaaa-aaaa-0000000000a1", "aaaaaaaa-aaaa-aaaa-aaaa-0000000000a2"} {
		f.widgets[id] = map[string]any{"id": id, "name": "Shared", "type": "line", "tags": map[string]any{}, "metric_ids": []any{}}
	}
	d := f.dashboardByName("Checkout API health")
	d["widget_ids"] = append(d["widget_ids"].([]any), "aaaaaaaa-aaaa-aaaa-aaaa-0000000000a1")
	f.formula = nil
	_, stderr, err = runResource(t, f.handler, "", "dashboards", "validate", "-f", writeManifest(t, testManifest+"  - ref: Shared\n"), "--live")
	if err != nil || strings.Contains(stderr, "2 widgets are named") {
		t.Fatalf("ref with one attached namesake: %v\n%s", err, stderr)
	}
}

func TestExportEdgeCases(t *testing.T) {
	f := newFakeOrg(t)
	applyJSON(t, f, writeManifest(t, "name: Empty\nwidgets: []\n"))
	out, _, err := runResource(t, f.handler, "", "dashboards", "export", "Empty", "-o", "json")
	if err != nil || !strings.Contains(out, `"widgets": []`) {
		t.Fatalf("empty export: %v\n%s", err, out)
	}
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, out))
	if f.writeCount() != 0 {
		t.Fatalf("empty export -> apply wrote %v", f.writes)
	}

	// Two attached widgets with one name become id refs; a namesake that
	// isn't on the dashboard doesn't matter.
	applyJSON(t, f, writeManifest(t, testManifest))
	d := f.dashboardByName("Checkout API health")
	dup := "aaaaaaaa-aaaa-aaaa-aaaa-0000000000b7"
	f.widgets[dup] = clone(f.widgetByName("Request rate"))
	f.widgets[dup]["id"] = dup
	d["widget_ids"] = append(d["widget_ids"].([]any), dup)
	other := "aaaaaaaa-aaaa-aaaa-aaaa-0000000000b8"
	f.widgets[other] = map[string]any{"id": other, "name": "p95 latency", "type": "line", "tags": map[string]any{}, "metric_ids": []any{}}
	out, stderr, err := runResource(t, f.handler, "", "dashboards", "export", "Checkout API health")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ref: "+dup) || strings.Contains(out, "name: Request rate") || !strings.Contains(out, "name: p95 latency") {
		t.Fatalf("duplicate names export:\n%s\n%s", out, stderr)
	}
	if _, err := parseManifest("x.yaml", []byte(out)); err != nil {
		t.Fatalf("export doesn't parse: %v\n%s", err, out)
	}
}

// #213: a top-list's sort, a named formula, percentage units, and a
// select the API stores differently from the manifest's spelling
// (AVERAGE(x) -> average) all apply, re-apply with zero writes, and
// survive export -> apply.
func TestApplySortFormulaNameAndUnits(t *testing.T) {
	f := newFakeOrg(t)
	src := `name: Shop
widgets:
  - name: Top operations
    type: top-list
    sort: name
    queries:
      - {dataset: .traces/checkout-api, select: count(*), group_by: [Span:name]}
  - name: Error rate
    unit: percent
    queries:
      - {name: errors, dataset: .traces/checkout-api, select: count(*), where: "Span:status_code = 'STATUS_CODE_ERROR'"}
      - {name: total, dataset: .traces/checkout-api, select: count(*)}
    formula: {name: rate, expression: errors / total * 100}
  - name: Mean latency
    unit: days
    queries:
      - {dataset: .traces/checkout-api, select: AVERAGE(Span:duration_nano)}
  - name: Ratio
    queries:
      - {name: a, dataset: .traces/checkout-api, select: count(*)}
    formula: a / 2
`
	path := writeManifest(t, src)
	applyJSON(t, f, path)
	top := f.widgetByName("Top operations")
	if aux, _ := top["aux"].(map[string]any); aux["sortBy"] != "name" || aux["sortDirection"] != "asc" {
		t.Fatalf("top-list aux = %v", top["aux"])
	}
	def := f.defs[strs(f.widgetByName("Error rate")["metric_ids"])[0]]
	fm := def["formulas"].([]any)[0].(map[string]any)
	if fm["name"] != "rate" || !sameJSON(fm["unit_config"], map[string]any{"type": "percentage", "input": "percent"}) {
		t.Fatalf("named formula = %v", fm)
	}
	ratio := f.defs[strs(f.widgetByName("Ratio")["metric_ids"])[0]]
	if name := ratio["formulas"].([]any)[0].(map[string]any)["name"]; name != "value" {
		t.Fatalf("default formula name = %v", name)
	}
	f.resetWrites()
	applyJSON(t, f, path)
	if f.writeCount() != 0 {
		t.Fatalf("re-apply wrote %v", f.writes)
	}

	// The web UI adds its own aux keys; sort: keeps them and changes
	// only the sort.
	top["aux"].(map[string]any)["queryMode"] = "visual"
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, strings.Replace(src, "sort: name", "sort: value desc", 1)))
	if aux := f.widgetByName("Top operations")["aux"].(map[string]any); aux["sortBy"] != "value" || aux["sortDirection"] != "desc" ||
		aux["queryMode"] != "visual" || f.writeCount() != 1 {
		t.Fatalf("sort change: aux %v, writes %v", aux, f.writes)
	}

	out, _, err := runResource(t, f.handler, "", "dashboards", "export", "Shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sort: value desc", "queryMode: visual", "unit: percent", "unit: days",
		"formula:\n      name: rate\n      expression: errors / total * 100", "formula: a / 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("export missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sortBy") || strings.Contains(out, "agg:") {
		t.Errorf("export should write sort: instead of aux sortBy, and no agg for a function select:\n%s", out)
	}
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, out))
	if f.writeCount() != 0 {
		t.Fatalf("export -> apply wrote %v\n%s", f.writes, out)
	}

	// With type left out, sort: needs the widget to be a top-list
	// already: the existing one is, an existing line chart and a new
	// widget (a line chart) are not.
	noType := strings.Replace(strings.Replace(src, "    type: top-list\n", "", 1), "sort: name", "sort: value desc", 1)
	f.resetWrites()
	applyJSON(t, f, writeManifest(t, noType))
	if f.writeCount() != 0 {
		t.Fatalf("sort on an existing top-list without type wrote %v", f.writes)
	}
	for name, extra := range map[string]string{
		"existing line chart": "    sort: name\n",
		"new widget":          "",
	} {
		manifest := strings.Replace(noType, "  - name: Mean latency\n", "  - name: Mean latency\n"+extra, 1)
		if extra == "" {
			manifest += "  - name: Fresh\n    sort: name\n    queries:\n      - {dataset: .traces/checkout-api, select: count(*), group_by: [Span:name]}\n"
		}
		_, stderr, err := runResource(t, f.handler, "", "dashboards", "apply", "-f", writeManifest(t, manifest))
		if err == nil || !strings.Contains(err.Error(), "sort is a top-list setting, and the widget is a line; set type: top-list") {
			t.Errorf("%s: err %v\n%s", name, err, stderr)
		}
	}
}

func TestDefaultFormulaNameAvoidsQueries(t *testing.T) {
	m := mustParse(t, "name: x\nwidgets:\n  - name: Ratio\n    queries:\n"+
		"      - {name: value, dataset: a/b, select: count(*)}\n      - {name: value_formula, dataset: a/b, select: count(*)}\n"+
		"    formula: value / value_formula\n")
	if got := m.Widgets[0].Formulas[0].Name; got != "value_formula_formula" {
		t.Fatalf("formula name = %q", got)
	}
}

func TestUnitShorthands(t *testing.T) {
	for unit, want := range map[string]map[string]any{
		"minutes":   {"type": "time", "input": "minutes", "output": "auto"},
		"bytes":     {"type": "data_size", "input": "bytes", "output": "auto"},
		"gibibytes": {"type": "binary_data_size", "input": "gibibytes", "output": "auto"},
		"percent":   {"type": "percentage", "input": "percent"},
		"fraction":  {"type": "percentage", "input": "fraction"},
	} {
		got := unitConfigFor(unit)
		if !sameJSON(got, want) || unitNameFor(got) != unit {
			t.Errorf("%s: unit_config %v, back to %q", unit, got, unitNameFor(got))
		}
	}
	for _, uc := range []map[string]any{
		{"type": "time", "input": "seconds", "output": "milliseconds"},
		{"type": "percentage", "input": "percent", "output": "auto"},
		{"type": "data_size", "input": "bytes", "output": "auto", "per_unit": map[string]any{"time": "seconds"}},
		nil,
	} {
		if n := unitNameFor(uc); n != "" {
			t.Errorf("unitNameFor(%v) = %q, want none", uc, n)
		}
	}
}
