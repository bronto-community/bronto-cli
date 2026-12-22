package canitrace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// The fixture in testdata is synthetic: invented subjects, packages and
// file content in the shape canitrace publishes. It must never hold real
// canitrace data.
func fixture(t *testing.T) *Catalog {
	t.Helper()
	c, err := Open(os.DirFS("testdata"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Empty() {
		t.Fatal("fixture catalog is empty")
	}
	return c
}

func TestLookupInProcessRecipe(t *testing.T) {
	c := fixture(t)
	// acme-agents: OBI (a sidecar) wins; the in_process recipe is the one
	// a change to the repository can apply.
	ref, err := c.Lookup("npm", "acme-agents")
	if err != nil || ref == nil {
		t.Fatalf("Lookup = %v, %v", ref, err)
	}
	want := Ref{
		Source: "canitrace", Subject: "acme-agents-node", Title: "Acme Agents on Node.js",
		Package: Package{Ecosystem: "npm", Name: "acme-agents", Version: "3.2.1"}, Range: ">=3.2.1 <4.0.0",
		Role: RoleInProcess, Layer: "L2", Rubric: "1", Measured: Dates{From: "2030-01-02", To: "2030-01-03"},
		Href: "subjects/acme-agents-node.json",
	}
	if *ref != want {
		t.Errorf("ref = %+v\nwant %+v", *ref, want)
	}
	doc, r, err := c.Resolve(*ref)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Subject.ID != "acme-agents-node" || r.Role != RoleInProcess || r.Bootstrap.File != "otel-setup.mjs" || !r.Bootstrap.Needed {
		t.Errorf("resolved %s %s %+v", doc.Subject.ID, r.Role, r.Bootstrap)
	}
	if r.Expect.Content.Captured == nil || !*r.Expect.Content.Captured || r.Expect.Content.Off != "acmeTelemetry({ recordContent: false })" {
		t.Errorf("content = %+v", r.Expect.Content)
	}
	if got := r.Expect.Content.OffEnv; len(got) != 2 || got[0] != (OffEnv{Name: "ACME_OTEL_CONTENT", Value: "none"}) {
		t.Errorf("off_env = %+v", got)
	}
	if got := r.Expect.Content.OffLoses; len(got) != 2 || got[0].Check != "usage.input_tokens" || got[0].Title == "" {
		t.Errorf("off_loses = %v", got)
	}
}

func TestRubricSingleCallOnly(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "": true, "x": true, "2": false, "10": false} {
		if got := RubricSingleCallOnly(v); got != want {
			t.Errorf("RubricSingleCallOnly(%q) = %v, want %v", v, got, want)
		}
	}
}

// A recommended recipe that runs in the process is the in-process one.
func TestLookupRecommendedInProcess(t *testing.T) {
	c := fixture(t)
	for _, name := range []string{"widgetchain", "WidgetChain", "widgetchain_core", "widgetchain.core"} {
		ref, err := c.Lookup("pypi", name)
		if err != nil || ref == nil {
			t.Fatalf("%s: Lookup = %v, %v", name, ref, err)
		}
		if ref.Subject != "widgetchain-python" || ref.Role != RoleRecommended || ref.Layer != "L3" {
			t.Errorf("%s: ref = %+v", name, *ref)
		}
	}
}

// Of two subjects behind one package, the one without a hint (the plain
// use) wins, wherever it is in the list.
func TestLookupPrefersEntryWithoutHint(t *testing.T) {
	ref, err := fixture(t).Lookup("pypi", "gizmo-llm")
	if err != nil || ref == nil {
		t.Fatalf("Lookup = %v, %v", ref, err)
	}
	if ref.Subject != "gizmo-python" || ref.Hint != "" {
		t.Errorf("ref = %+v, want gizmo-python", *ref)
	}
}

func TestLookupMisses(t *testing.T) {
	c := fixture(t)
	for _, tc := range []struct{ eco, name string }{
		{"npm", "sidecar-only-sdk"}, // in_process null: nothing for the repository
		{"npm", "no-such-package"},
		{"pypi", "acme-agents"}, // the npm package's name in another ecosystem
		{"maven", "x:y"},
		{"", "acme-agents"},
	} {
		ref, err := c.Lookup(tc.eco, tc.name)
		if err != nil || ref != nil {
			t.Errorf("%s %s: Lookup = %+v, %v; want a miss", tc.eco, tc.name, ref, err)
		}
	}
}

func TestEmptyCatalogs(t *testing.T) {
	var nilCat *Catalog
	empty, err := Open(fstest.MapFS{"README.md": {Data: []byte("x")}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*Catalog{"nil": nilCat, "no index": empty} {
		if !c.Empty() || c.Index() != nil {
			t.Errorf("%s: not empty", name)
		}
		if ref, err := c.Lookup("npm", "acme-agents"); ref != nil || err != nil {
			t.Errorf("%s: Lookup = %v, %v", name, ref, err)
		}
		if _, _, err := c.Resolve(Ref{Subject: "x"}); err == nil {
			t.Errorf("%s: Resolve on an empty catalog must fail", name)
		}
	}
}

// The embedded snapshot (make canitrace-snapshot) must be usable: every
// subject its index names loads and resolves. A snapshot holding only its
// README is empty, and that is fine too.
func TestEmbeddedSnapshot(t *testing.T) {
	c, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	if c.Empty() {
		return
	}
	// Once data is embedded, every subject the index names must load and
	// every in-process lookup must resolve.
	for eco, names := range c.Index().Packages {
		for name := range names {
			ref, err := c.Lookup(eco, name)
			if err != nil {
				t.Errorf("%s %s: %v", eco, name, err)
				continue
			}
			if ref != nil {
				if _, _, err := c.Resolve(*ref); err != nil {
					t.Errorf("%s %s: %v", eco, name, err)
				}
			}
		}
	}
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv(DirEnv, "testdata")
	c, err := Load()
	if err != nil || c.Empty() {
		t.Fatalf("Load from testdata: %v, empty=%v", err, c.Empty())
	}
	t.Setenv(DirEnv, t.TempDir())
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), IndexPath) {
		t.Errorf("Load from a directory without an index: err = %v", err)
	}
	t.Setenv(DirEnv, "")
	if c, err := Load(); err != nil || c == nil {
		t.Errorf("Load without the env var = %v, %v; want the embedded snapshot", c, err)
	}
}

// readFixture is a fixture file as generic JSON, for tests that change it.
func readFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mapFS(t *testing.T, files map[string]any) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	for name, v := range files {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		m[name] = &fstest.MapFile{Data: b}
	}
	return m
}

// The schemas are drafts and grow additively: fields bronto doesn't know
// are ignored, at every level.
func TestUnknownFieldsIgnored(t *testing.T) {
	idx := readFixture(t, IndexPath)
	idx["future_top"] = map[string]any{"x": 1}
	entry := idx["packages"].(map[string]any)["npm"].(map[string]any)["acme-agents"].([]any)[0].(map[string]any)
	entry["future_entry"] = []any{1, 2}
	doc := readFixture(t, "api/v1/subjects/acme-agents-node.json")
	doc["future_doc"] = "x"
	for _, r := range doc["recipes"].([]any) {
		r := r.(map[string]any)
		r["avoid"] = []any{"L3"}
		r["bootstrap"].(map[string]any)["future"] = true
		r["expect"].(map[string]any)["content"].(map[string]any)["future"] = nil
	}
	c, err := Open(mapFS(t, map[string]any{IndexPath: idx, "api/v1/subjects/acme-agents-node.json": doc}))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := c.Lookup("npm", "acme-agents")
	if err != nil || ref == nil || ref.Layer != "L2" {
		t.Fatalf("Lookup = %+v, %v", ref, err)
	}
}

func TestBrokenData(t *testing.T) {
	idx := readFixture(t, IndexPath)
	doc := readFixture(t, "api/v1/subjects/acme-agents-node.json")

	// A subject the index names but that isn't there.
	c, err := Open(mapFS(t, map[string]any{IndexPath: idx}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lookup("npm", "acme-agents"); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing subject document: err = %v", err)
	}

	// An unknown schema major.
	bad := readFixture(t, IndexPath)
	bad["schema"] = "canitrace.recipe-index/2"
	if _, err := Open(mapFS(t, map[string]any{IndexPath: bad})); err == nil {
		t.Error("index schema /2 must be refused")
	}
	if _, err := Open(fstest.MapFS{IndexPath: {Data: []byte("{")}}); err == nil {
		t.Error("broken index JSON must fail")
	}
	doc2 := readFixture(t, "api/v1/subjects/acme-agents-node.json")
	doc2["schema"] = "canitrace.recipe/2"
	c, _ = Open(mapFS(t, map[string]any{IndexPath: idx, "api/v1/subjects/acme-agents-node.json": doc2}))
	if _, err := c.Lookup("npm", "acme-agents"); err == nil {
		t.Error("subject schema /2 must be refused")
	}

	// A document for another subject.
	other := readFixture(t, "api/v1/subjects/widgetchain-python.json")
	c, _ = Open(mapFS(t, map[string]any{IndexPath: idx, "api/v1/subjects/acme-agents-node.json": other}))
	if _, err := c.Lookup("npm", "acme-agents"); err == nil {
		t.Error("a document for another subject must be refused")
	}

	// An href that leaves api/v1/subjects/.
	esc := readFixture(t, IndexPath)
	esc["packages"].(map[string]any)["npm"].(map[string]any)["acme-agents"].([]any)[0].(map[string]any)["href"] = "subjects/../../../secret.json"
	c, _ = Open(mapFS(t, map[string]any{IndexPath: esc, "secret.json": doc}))
	if _, err := c.Lookup("npm", "acme-agents"); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("escaping href: err = %v", err)
	}

	// The index says there is an in-process setup, the document has none:
	// a miss, not a crash.
	noIP := readFixture(t, "api/v1/subjects/acme-agents-node.json")
	noIP["recipes"] = noIP["recipes"].([]any)[:1]
	c, _ = Open(mapFS(t, map[string]any{IndexPath: idx, "api/v1/subjects/acme-agents-node.json": noIP}))
	if ref, err := c.Lookup("npm", "acme-agents"); ref != nil || err != nil {
		t.Errorf("no in-process recipe: Lookup = %+v, %v", ref, err)
	}
	full, _ := Open(os.DirFS("testdata"))
	ref, _ := full.Lookup("npm", "acme-agents")
	ref.Layer = "L3"
	if _, _, err := full.Resolve(*ref); err == nil {
		t.Error("Resolve of a layer the subject lacks must fail")
	}
}

func TestPin(t *testing.T) {
	for _, tc := range []struct {
		eco  string
		p    InstallPackage
		want string
	}{
		{"pypi", InstallPackage{Name: "a", Version: "1.0"}, "a==1.0"},
		{"pypi", InstallPackage{Name: "a", Version: "1.0", Extras: []string{"x", "y"}}, "a[x,y]==1.0"},
		{"npm", InstallPackage{Name: "@s/a", Version: "2.0.0"}, "@s/a@2.0.0"},
		{"maven", InstallPackage{Name: "g:a", Version: "3"}, "g:a:3"},
	} {
		if got := tc.p.Pin(tc.eco); got != tc.want {
			t.Errorf("Pin(%s) = %q, want %q", tc.eco, got, tc.want)
		}
	}
}

func TestEcosystemAndNormalize(t *testing.T) {
	for lang, want := range map[string]string{"python": "pypi", "typescript": "npm", "javascript": "npm", "go": "", "": ""} {
		if got := Ecosystem(lang); got != want {
			t.Errorf("Ecosystem(%q) = %q, want %q", lang, got, want)
		}
	}
	if got := Normalize("pypi", " Foo__Bar.baz "); got != "foo-bar-baz" {
		t.Errorf("Normalize pypi = %q", got)
	}
	if got := Normalize("npm", "@Scope/Pkg"); got != "@Scope/Pkg" {
		t.Errorf("Normalize npm = %q", got)
	}
}
