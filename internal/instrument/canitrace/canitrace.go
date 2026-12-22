// Package canitrace reads recipes published by canitrace, a vendor-neutral
// project that measures how well GenAI SDKs and frameworks are
// instrumented with OpenTelemetry and publishes how to set each one up.
//
// The data is a static site: api/v1/index.json (schema
// canitrace.recipe-index/1) maps an ecosystem and a package name to the
// subjects measured for it, and api/v1/subjects/<id>.json (schema
// canitrace.recipe/1) holds a subject's recipes. Only the fields bronto
// uses are decoded; unknown fields are ignored, so additive changes to the
// schemas don't break it.
//
// The CLI embeds a snapshot of that data in snapshot/, filled by make
// canitrace-snapshot from the release pinned in snapshot.pin. Without it
// (only its README), every lookup misses and setup behaves as without
// canitrace. BRONTO_CANITRACE_DIR points at a local copy instead, for
// trying data that isn't embedded yet.
//
// Rubric 1 measures single LLM calls (a plain, a cached and a failed chat
// call), not agent loops or tool calls: such a recipe never vouches for an
// agent trace. Rubric 2 and later also measure tool and agent scenarios;
// see RubricSingleCallOnly.
package canitrace

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	// DirEnv names a local directory with canitrace's published data
	// (api/v1/index.json and api/v1/subjects/<id>.json) that replaces the
	// embedded snapshot. Hidden: for trying local canitrace output.
	DirEnv = "BRONTO_CANITRACE_DIR"
	// IndexPath is the index, relative to the data's root.
	IndexPath = "api/v1/index.json"
	// Source names canitrace in a plan's step.recipe.
	Source = "canitrace"

	indexSchema  = "canitrace.recipe-index/1"
	recipeSchema = "canitrace.recipe/1"
	subjectsDir  = "api/v1/subjects/"
)

// Recipe roles: the overall winner, and the best setup that runs inside
// the application's process (what a change to the repository can apply).
const (
	RoleRecommended = "recommended"
	RoleInProcess   = "in_process"
	runsInProcess   = "in-process"
)

//go:embed snapshot
var snapshot embed.FS

// Dates is a measurement period, as YYYY-MM-DD.
type Dates struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// String is "from" or "from to to".
func (d Dates) String() string {
	if d.From == d.To || d.To == "" {
		return d.From
	}
	return d.From + " to " + d.To
}

// Index is api/v1/index.json.
type Index struct {
	Schema   string `json:"schema"`
	Rubric   string `json:"rubric"`
	Measured Dates  `json:"measured"`
	// Packages: ecosystem (pypi, npm, maven), then the normalised package
	// name, then the subjects measured for it.
	Packages map[string]map[string][]Entry `json:"packages"`
}

// Entry is one subject behind a package in the index.
type Entry struct {
	Subject         string `json:"subject"`
	Title           string `json:"title"`
	API             string `json:"api"`
	Hint            string `json:"hint"` // null decodes as ""
	MeasuredVersion string `json:"measured_version"`
	Range           string `json:"range"`
	// InProcess is the layer of the best setup inside the process; "" (null)
	// when none passes a check.
	InProcess string `json:"in_process"`
	Href      string `json:"href"` // relative to the index
}

// Document is api/v1/subjects/<id>.json.
type Document struct {
	Schema  string  `json:"schema"`
	Subject Subject `json:"subject"`
	Rubric  struct {
		Version string `json:"version"`
		Semconv string `json:"semconv"`
	} `json:"rubric"`
	Measured Dates    `json:"measured"`
	Recipes  []Recipe `json:"recipes"`
}

// Subject is what was measured.
type Subject struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Language string  `json:"language"`
	Package  Package `json:"package"`
	API      string  `json:"api"`
}

// Package is a package at a version.
type Package struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
}

// Recipe is one measured setup and how to apply it.
type Recipe struct {
	Role     string `json:"role"`
	Layer    string `json:"layer"`
	Title    string `json:"title"`
	Runs     string `json:"runs"`
	Standing struct {
		Percent int `json:"percent"`
	} `json:"standing"`
	Measured  Dates     `json:"measured"`
	Install   Install   `json:"install"`
	Env       []Env     `json:"env"`
	Bootstrap Bootstrap `json:"bootstrap"`
	Start     Start     `json:"start"`
	Expect    Expect    `json:"expect"`
	Caveats   []Caveat  `json:"caveats"`
}

// Install is what to add to the project.
type Install struct {
	Ecosystem string           `json:"ecosystem"`
	Packages  []InstallPackage `json:"packages"`
	Command   string           `json:"command"`
}

// Package roles in an install: what to install (pipeline, layer) and what
// the measured application had (app), for comparison only.
const (
	PackagePipeline = "pipeline"
	PackageLayer    = "layer"
	PackageApp      = "app"
)

// InstallPackage is one pinned package.
type InstallPackage struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Role       string   `json:"role"`
	PreRelease bool     `json:"pre_release"`
	Extras     []string `json:"extras"`
	// Transitive marks a package the measured lock held but the recipe
	// didn't declare (role layer). It's pinned like any other, so an
	// unpinned resolve can't pick a version that wasn't measured.
	Transitive bool `json:"transitive"`
}

// Pin is the package as a requirement in its ecosystem: name==version
// (with extras) for pypi, name@version for npm, name:version for maven.
func (p InstallPackage) Pin(ecosystem string) string {
	switch ecosystem {
	case "pypi":
		name := p.Name
		if len(p.Extras) > 0 {
			name += "[" + strings.Join(p.Extras, ",") + "]"
		}
		return name + "==" + p.Version
	case "maven":
		return p.Name + ":" + p.Version
	}
	return p.Name + "@" + p.Version
}

// Env is an environment variable the recipe sets.
type Env struct {
	Name string `json:"name"`
	// Value is nil for wiring the user supplies (endpoint, service name).
	Value *string `json:"value"`
	// Origin: layer (the setup's own configuration) or wiring.
	Origin     string `json:"origin"`
	Substitute bool   `json:"substitute"`
	Note       string `json:"note"`
}

// Bootstrap is the file that sets OpenTelemetry up, when one is needed.
type Bootstrap struct {
	Needed   bool   `json:"needed"`
	Reason   string `json:"reason"` // why none is needed
	File     string `json:"file"`
	Place    string `json:"place"`
	Language string `json:"language"`
	Content  string `json:"content"` // the file exactly as measured
}

// Start is how the application starts with the setup: kind "command"
// (Command, with {entrypoint}, replacing Replaces) or "sidecar".
type Start struct {
	Kind     string `json:"kind"`
	Command  string `json:"command"`
	Replaces string `json:"replaces"`
}

// Expect is what the setup was measured to deliver.
type Expect struct {
	Summary string  `json:"summary"`
	Content Content `json:"content"`
}

// Content is how the setup records message content.
type Content struct {
	// Captured: true when the measured configuration records content,
	// false when it says it doesn't, nil when no setting says.
	Captured *bool `json:"captured"`
	// Setting is the measured configuration's content setting; Off, when
	// Captured, the setting that turns recording off.
	Setting string `json:"setting"`
	Off     string `json:"off"`
	// OffEnv, when present with Off, is the environment that turns
	// recording off: every pair is set. Optional.
	OffEnv []OffEnv `json:"off_env"`
	// OffLoses lists the checks expected to fail with content off.
	// Optional.
	OffLoses []OffLoss `json:"off_loses"`
}

// OffEnv is one environment variable to set when content capture is off.
type OffEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Caveat is a warning about the recipe.
type Caveat struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Ref is what a plan step records about the recipe it follows: enough to
// find it again and to say where it came from.
type Ref struct {
	Source  string `json:"source"` // canitrace
	Subject string `json:"subject"`
	Title   string `json:"title"`
	// Package is the dependency that matched, at the measured version.
	Package Package `json:"package"`
	// Range is the versions the measurement is taken to fit.
	Range string `json:"range"`
	// Hint tells subjects behind the same package apart, when there are.
	Hint string `json:"hint,omitempty"`
	// Role is in_process, or recommended when the recommended setup runs
	// in the process.
	Role     string `json:"role"`
	Layer    string `json:"layer"`
	Rubric   string `json:"rubric"`
	Measured Dates  `json:"measured"`
	// Href is the subject's document, relative to api/v1/.
	Href string `json:"href"`
}

// Catalog is canitrace's data in a file system. A Catalog without an
// index is empty: every lookup misses. Its methods are safe on a nil
// Catalog, which is empty too.
type Catalog struct {
	fsys  fs.FS
	index *Index

	mu   sync.Mutex
	docs map[string]*Document
}

// Open reads the index from fsys. Without api/v1/index.json the catalog is
// empty, not an error.
func Open(fsys fs.FS) (*Catalog, error) {
	c := &Catalog{fsys: fsys, docs: map[string]*Document{}}
	b, err := fs.ReadFile(fsys, IndexPath)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("canitrace: %w", err)
	}
	var idx Index
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("canitrace: %s: %w", IndexPath, err)
	}
	if idx.Schema != indexSchema {
		return nil, fmt.Errorf("canitrace: %s has schema %q, want %q", IndexPath, idx.Schema, indexSchema)
	}
	c.index = &idx
	return c, nil
}

// Embedded is the snapshot built into the CLI.
func Embedded() (*Catalog, error) {
	sub, err := fs.Sub(snapshot, "snapshot")
	if err != nil {
		return nil, err
	}
	return Open(sub)
}

// Load is the catalog to use: the directory DirEnv names, else the
// embedded snapshot. A directory without an index is an error, so a typo
// doesn't silently fall back to no data.
func Load() (*Catalog, error) {
	dir := os.Getenv(DirEnv)
	if dir == "" {
		return Embedded()
	}
	fsys := os.DirFS(dir)
	if _, err := fs.Stat(fsys, IndexPath); err != nil {
		return nil, fmt.Errorf("canitrace: %s=%s: no %s there", DirEnv, dir, IndexPath)
	}
	return Open(fsys)
}

// Default is Load, once per process.
var Default = sync.OnceValues(Load)

// Empty reports whether the catalog has no index.
func (c *Catalog) Empty() bool {
	return c == nil || c.index == nil
}

// Index is the catalog's index, nil when it is empty.
func (c *Catalog) Index() *Index {
	if c == nil {
		return nil
	}
	return c.index
}

// Ecosystem is the package ecosystem of a detection language: pypi for
// python, npm for javascript and typescript, "" for the rest.
func Ecosystem(language string) string {
	switch language {
	case "python":
		return "pypi"
	case "javascript", "typescript":
		return "npm"
	case "java", "kotlin":
		return "maven"
	}
	return ""
}

var pep503 = regexp.MustCompile(`[-_.]+`)

// Normalize is a package name as the index keys it: PEP 503 for pypi,
// lowercase for maven, as is for npm.
func Normalize(ecosystem, name string) string {
	name = strings.TrimSpace(name)
	switch ecosystem {
	case "pypi":
		return pep503.ReplaceAllString(strings.ToLower(name), "-")
	case "maven":
		return strings.ToLower(name)
	}
	return name
}

// Lookup finds the in-process recipe for a dependency: the index's entries
// for it that have one (preferring the entry without a hint, the plain
// use of the package), then that subject's in_process recipe, or its
// recommended one when that runs in the process. nil when there is none.
func (c *Catalog) Lookup(ecosystem, name string) (*Ref, error) {
	if c.Empty() {
		return nil, nil
	}
	entries := c.index.Packages[ecosystem][Normalize(ecosystem, name)]
	var pick *Entry
	for i := range entries {
		e := &entries[i]
		if e.InProcess == "" {
			continue
		}
		if pick == nil || pick.Hint != "" && e.Hint == "" {
			pick = e
		}
	}
	if pick == nil {
		return nil, nil
	}
	doc, err := c.document(pick.Subject, pick.Href)
	if err != nil {
		return nil, err
	}
	r := InProcess(doc)
	if r == nil {
		return nil, nil
	}
	return &Ref{
		Source: Source, Subject: pick.Subject, Title: pick.Title,
		Package: Package{Ecosystem: ecosystem, Name: Normalize(ecosystem, name), Version: pick.MeasuredVersion},
		Range:   pick.Range, Hint: pick.Hint, Role: r.Role, Layer: r.Layer,
		Rubric: c.index.Rubric, Measured: r.Measured, Href: pick.Href,
	}, nil
}

// InProcess is a document's in_process recipe, else its recommended one
// when that runs in the process; nil when neither.
func InProcess(doc *Document) *Recipe {
	for i := range doc.Recipes {
		if doc.Recipes[i].Role == RoleInProcess {
			return &doc.Recipes[i]
		}
	}
	for i := range doc.Recipes {
		if r := &doc.Recipes[i]; r.Role == RoleRecommended && r.Runs == runsInProcess {
			return r
		}
	}
	return nil
}

// Resolve is the document and recipe a Ref names.
func (c *Catalog) Resolve(ref Ref) (*Document, *Recipe, error) {
	if c.Empty() {
		return nil, nil, fmt.Errorf("canitrace: no data for subject %q", ref.Subject)
	}
	doc, err := c.document(ref.Subject, ref.Href)
	if err != nil {
		return nil, nil, err
	}
	for i := range doc.Recipes {
		if r := &doc.Recipes[i]; r.Role == ref.Role && r.Layer == ref.Layer {
			return doc, r, nil
		}
	}
	return nil, nil, fmt.Errorf("canitrace: subject %q has no %s recipe for layer %s", ref.Subject, ref.Role, ref.Layer)
}

// document reads and caches a subject's document. href is relative to the
// index and must stay under api/v1/subjects/.
func (c *Catalog) document(subject, href string) (*Document, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, ok := c.docs[subject]; ok {
		return d, nil
	}
	p := path.Join(path.Dir(IndexPath), href)
	if !strings.HasPrefix(p, subjectsDir) || !fs.ValidPath(p) {
		return nil, fmt.Errorf("canitrace: subject %q: href %q is outside %s", subject, href, subjectsDir)
	}
	b, err := fs.ReadFile(c.fsys, p)
	if err != nil {
		return nil, fmt.Errorf("canitrace: subject %q: %w", subject, err)
	}
	var d Document
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("canitrace: %s: %w", p, err)
	}
	if d.Schema != recipeSchema {
		return nil, fmt.Errorf("canitrace: %s has schema %q, want %q", p, d.Schema, recipeSchema)
	}
	if d.Subject.ID != subject {
		return nil, fmt.Errorf("canitrace: %s is subject %q, want %q", p, d.Subject.ID, subject)
	}
	c.docs[subject] = &d
	return &d, nil
}

// RubricSingleCallOnly reports whether recipes of a rubric version measure
// single LLM calls only (rubric 1, or a version that doesn't parse), not
// agent loops or tool calls.
func RubricSingleCallOnly(version string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(version))
	return err != nil || n < 2
}

// OffLoss is a check the content-off setting is expected to lose, with
// the capability passes it had as measured.
type OffLoss struct {
	Check  string `json:"check"`
	Title  string `json:"title"`
	Passes int    `json:"passes"`
}
