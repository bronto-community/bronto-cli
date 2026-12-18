package instrument

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/bronto-community/bronto-cli/internal/instrument/playbooks"
)

// knownPackage maps a dependency name, per ecosystem, to what it means.
type knownPackage struct {
	name, category, playbook string
}

// The tables below are deliberately small and explicit: detection is
// "which playbook applies", not a dependency audit. Playbook names match
// files in internal/instrument/playbooks (owned separately); a missing
// playbook just leaves the field empty for the agent to handle.
var (
	pythonPackages = map[string]knownPackage{
		"pydantic-ai":      {"pydantic-ai", "agent-framework", "pydantic-ai"},
		"pydantic-ai-slim": {"pydantic-ai", "agent-framework", "pydantic-ai"},
		"langgraph":        {"langgraph", "agent-framework", "langgraph"},
		"langchain":        {"langchain", "agent-framework", "langchain"},
		"langchain-core":   {"langchain", "agent-framework", "langchain"},
		"openai-agents":    {"openai-agents", "agent-framework", "openai-agents"},
		"crewai":           {"crewai", "agent-framework", "crewai"},
		"llama-index":      {"llama-index", "agent-framework", "llama-index"},
		"llama-index-core": {"llama-index", "agent-framework", "llama-index"},
		"google-adk":       {"google-adk", "agent-framework", "google-adk"},
		"strands-agents":   {"strands-agents", "agent-framework", "strands-agents"},
		"openai":           {"openai", "llm-client", "openai-python"},
		"anthropic":        {"anthropic", "llm-client", "anthropic-python"},
		"google-genai":     {"google-genai", "llm-client", ""},
		// The AWS SDK: an LLM client only where the code calls Amazon
		// Bedrock (see requireBedrockInCode); S3, SQS and the rest aren't.
		"boto3":             {"boto3", "llm-client", ""},
		"litellm":           {"litellm", "llm-client", ""},
		"opentelemetry-sdk": {"opentelemetry-sdk", "otel", ""},
		"opentelemetry-distro": {
			"opentelemetry-sdk", "otel", "",
		},
		"logfire": {"logfire", "otel", ""},
	}
	nodePackages = map[string]knownPackage{
		"ai":                      {"vercel-ai-sdk", "agent-framework", "vercel-ai-sdk"},
		"@openai/agents":          {"openai-agents", "agent-framework", "openai-agents-js"},
		"@langchain/langgraph":    {"langgraph", "agent-framework", "langgraph-js"},
		"langchain":               {"langchain", "agent-framework", "langchain-js"},
		"@mastra/core":            {"mastra", "agent-framework", "mastra"},
		"openai":                  {"openai", "llm-client", "openai-node"},
		"@anthropic-ai/sdk":       {"anthropic", "llm-client", "anthropic-node"},
		"@google/genai":           {"google-genai", "llm-client", ""},
		"@opentelemetry/sdk-node": {"opentelemetry-sdk", "otel", ""},
		"@opentelemetry/api":      {"opentelemetry-api", "otel", ""},
		"@vercel/otel":            {"vercel-otel", "otel", ""},
		"@arizeai/openinference-core": {
			"openinference", "otel", "",
		},
	}
	goModules = map[string]knownPackage{
		"github.com/openai/openai-go":               {"openai", "llm-client", "openai-go"},
		"github.com/anthropics/anthropic-sdk-go":    {"anthropic", "llm-client", "anthropic-go"},
		"github.com/sashabaranov/go-openai":         {"openai", "llm-client", "openai-go"},
		"github.com/tmc/langchaingo":                {"langchaingo", "agent-framework", ""},
		"github.com/cloudwego/eino":                 {"eino", "agent-framework", ""},
		"google.golang.org/genai":                   {"google-genai", "llm-client", ""},
		"go.opentelemetry.io/otel/sdk":              {"opentelemetry-sdk", "otel", ""},
		"github.com/firebase/genkit/go":             {"genkit", "agent-framework", ""},
		"github.com/openai/openai-agents-go":        {"openai-agents", "agent-framework", ""},
		"github.com/anthropics/anthropic-sdk-go/v2": {"anthropic", "llm-client", "anthropic-go"},
	}
	// Environment variables that show a service calls an LLM provider.
	llmEnvKeys = map[string]string{
		"OPENAI_API_KEY": "openai", "ANTHROPIC_API_KEY": "anthropic", "GEMINI_API_KEY": "google-genai",
		"GOOGLE_API_KEY": "google-genai", "OPENAI_BASE_URL": "openai", "ANTHROPIC_BASE_URL": "anthropic",
		"AZURE_OPENAI_API_KEY": "openai", "OPENROUTER_API_KEY": "openai",
	}
)

// skipDirs are never walked.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "venv": true, "vendor": true, "__pycache__": true,
	"dist": true, "build": true, ".next": true, "target": true, ".tox": true, ".mypy_cache": true,
}

// maxWalkDepth bounds how deep app detection looks.
const maxWalkDepth = 4

// AppDetector detects languages, frameworks and LLM clients in a
// directory from its manifests, plus compose files and charts inside it.
type AppDetector struct{}

func (AppDetector) Detect(_ context.Context, t Target) (Detection, error) {
	return detectApp(t, nil)
}

// detectApp detects what AppDetector does, in t.Location or, when include
// is not nil, only in those paths (files or directories, relative to
// t.Location, which evidence stays relative to).
func detectApp(t Target, include []string) (Detection, error) {
	d := Detection{Target: t}
	root := t.Location
	info, err := os.Stat(root)
	if err != nil {
		return d, err
	}
	if !info.IsDir() {
		return d, fmt.Errorf("%s is not a directory", root)
	}
	starts := []string{root}
	if include != nil {
		starts = starts[:0]
		for _, inc := range include {
			starts = append(starts, filepath.Join(root, filepath.FromSlash(inc)))
		}
	}
	langs := map[string]bool{}
	seen := map[string]int{} // name and language -> index in d.Components
	var sources []string     // code and launch files, for otelWired
	// A manifest makes its language one of the app's only where there is
	// code in that language next to or below it (see manifestLanguages).
	var manifests []langManifest
	codeDirs := map[string]map[string]bool{} // language family -> dirs with its source files
	manifest := func(lang, rel, path string) *langManifest {
		manifests = append(manifests, langManifest{lang: lang, dir: filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel))), abs: filepath.Dir(path)})
		return &manifests[len(manifests)-1]
	}
	// genai marks a manifest that names an agent framework or LLM client:
	// that is the app's code even where the walk sees no source.
	genai := func(m *langManifest, p knownPackage) {
		if m != nil && (p.category == "agent-framework" || p.category == "llm-client") && p.name != "boto3" {
			m.genai = true
		}
	}
	add := func(dep string, p knownPackage, lang, evidence string) {
		key := p.name + "\x00" + lang
		if i, ok := seen[key]; ok {
			if c := &d.Components[i]; !slices.Contains(c.Packages, dep) {
				c.Packages = append(c.Packages, dep)
			}
			return
		}
		seen[key] = len(d.Components)
		// Only playbooks that exist: the agent reads them by name.
		pb := p.playbook
		if pb != "" && !playbookExists(pb) {
			pb = ""
		}
		d.Components = append(d.Components, Component{Name: p.name, Category: p.category, Language: lang, Evidence: evidence, Playbook: pb, Packages: []string{dep}})
	}
	walked := map[string]bool{}
	visit := func(start string) error {
		return filepath.WalkDir(start, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // unreadable entries are skipped, not fatal
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if walked[rel] {
				if e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			walked[rel] = true
			if e.IsDir() {
				if path != start && (skipDirs[e.Name()] || strings.Count(rel, "/") >= maxWalkDepth) {
					return filepath.SkipDir
				}
				return nil
			}
			name := e.Name()
			switch {
			case name == "pyproject.toml" || name == "setup.py" || name == "Pipfile" || strings.HasPrefix(name, "requirements") && strings.HasSuffix(name, ".txt"):
				m := manifest("python", rel, path)
				for _, dep := range pythonDeps(path) {
					if p, ok := pythonPackages[dep]; ok {
						add(dep, p, "python", rel)
						genai(m, p)
					}
				}
			case name == "package.json":
				var m *langManifest
				if !nodeToolingOnly(path) {
					m = manifest(nodeLanguage(filepath.Dir(path)), rel, path)
				}
				for _, dep := range nodeDeps(path) {
					if p, ok := nodePackages[dep]; ok {
						add(dep, p, nodeLanguage(filepath.Dir(path)), rel)
						genai(m, p)
					}
				}
			case name == "go.mod":
				m := manifest("go", rel, path)
				for _, dep := range goDeps(path) {
					if p, ok := goModules[dep]; ok {
						add(dep, p, "go", rel)
						genai(m, p)
					}
				}
			case name == "pom.xml" || name == "build.gradle" || name == "build.gradle.kts":
				manifest("java", rel, path)
			case strings.HasSuffix(name, ".csproj") || strings.HasSuffix(name, ".fsproj") || strings.HasSuffix(name, ".sln"):
				manifest("dotnet", rel, path)
			case name == "Gemfile":
				if !gemfileTooling(path) {
					manifest("ruby", rel, path)
				}
			case isComposeFile(name):
				d.Related = append(d.Related, Target{Kind: KindCompose, Location: rel})
			case name == "Chart.yaml":
				d.Notes = append(d.Notes, "Helm chart at "+rel+": bronto setup cluster generates OBI and collector values for a cluster")
			}
			if len(sources) < maxSourceFiles && isSourceFile(name) {
				sources = append(sources, rel)
			}
			if fam := sourceFamily(name); fam != "" {
				if codeDirs[fam] == nil {
					codeDirs[fam] = map[string]bool{}
				}
				codeDirs[fam][filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))] = true
			}
			return nil
		})
	}
	for _, start := range starts {
		if err := visit(start); err != nil {
			return d, err
		}
	}
	d.Components, d.Notes = requireOTelInCode(root, sources, d.Components, d.Notes)
	d.Components, d.Notes = requireBedrockInCode(root, sources, d.Components, d.Notes)
	for _, l := range manifestLanguages(manifests, codeDirs) {
		langs[l] = true
	}
	for l := range langs {
		d.Languages = append(d.Languages, l)
	}
	sort.Strings(d.Languages)
	sortComponents(d.Components)
	return d, nil
}

// langManifest is a language's manifest: its directory relative to the
// target, and absolute.
type langManifest struct {
	lang, dir, abs string
	// genai: it names an agent framework or LLM client.
	genai bool
}

// docsDirs hold documentation sites and the like: a manifest in one (a
// Jekyll Gemfile, a docs site's package.json) isn't the app's.
var docsDirs = map[string]bool{"docs": true, "doc": true, "documentation": true, "website": true, "site": true, "_site": true}

// manifestLanguages are the languages of the manifests that aren't in a
// docs directory and have source code in their language in their own
// directory or below, or name an agent framework or LLM client (Java also counts src/main/java, kotlin or scala,
// which can sit deeper than the walk goes).
func manifestLanguages(ms []langManifest, codeDirs map[string]map[string]bool) []string {
	var out []string
	for _, m := range ms {
		if slices.ContainsFunc(strings.Split(m.dir, "/"), func(part string) bool { return docsDirs[part] }) {
			continue
		}
		has := m.genai
		for dir := range codeDirs[langFamily(m.lang)] {
			if m.dir == "." || dir == m.dir || strings.HasPrefix(dir, m.dir+"/") {
				has = true
				break
			}
		}
		if !has && m.lang == "java" {
			for _, src := range []string{"java", "kotlin", "scala"} {
				if info, err := os.Stat(filepath.Join(m.abs, "src", "main", src)); err == nil && info.IsDir() {
					has = true
				}
			}
		}
		if has && !slices.Contains(out, m.lang) {
			out = append(out, m.lang)
		}
	}
	return out
}

// sourceFamily is the language family of a source file, "" for anything
// else: tool configuration (eslint.config.js, .prettierrc.js), type
// declarations and setup.py aren't the app's code.
func sourceFamily(name string) string {
	ext := filepath.Ext(name)
	switch ext {
	case ".py":
		if name == "setup.py" {
			return ""
		}
		return "python"
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		base := strings.TrimSuffix(name, ext)
		if strings.HasPrefix(name, ".") || strings.HasSuffix(base, ".config") || strings.HasSuffix(base, ".d") {
			return ""
		}
		return "node"
	case ".go":
		return "go"
	case ".java", ".kt", ".scala", ".groovy":
		return "java"
	case ".cs", ".fs", ".vb":
		return "dotnet"
	case ".rb":
		return "ruby"
	}
	return ""
}

// nodeToolingOnly is a package.json that only holds development tools
// (husky, prettier, a linter): no dependencies, no main, bin or start.
func nodeToolingOnly(path string) bool {
	b, err := os.ReadFile(path) // #nosec G304 -- a manifest inside the target the user named
	if err != nil {
		return true
	}
	var pkg struct {
		Main    string            `json:"main"`
		Module  string            `json:"module"`
		Bin     json.RawMessage   `json:"bin"`
		Deps    map[string]string `json:"dependencies"`
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(b, &pkg) != nil {
		return true
	}
	return len(pkg.Deps) == 0 && pkg.Main == "" && pkg.Module == "" && len(pkg.Bin) == 0 && pkg.Scripts["start"] == ""
}

// gemfileTooling is a Gemfile for a site generator (Jekyll, GitHub Pages),
// not an app.
func gemfileTooling(path string) bool {
	b, err := os.ReadFile(path) // #nosec G304 -- a manifest inside the target the user named
	if err != nil {
		return true
	}
	return siteGem.Match(b)
}

var siteGem = regexp.MustCompile(`(?m)^\s*gem\s+['"](jekyll|github-pages)['"]`)

// maxSourceFiles and maxSourceBytes bound the scan for OpenTelemetry
// set-up code.
const (
	maxSourceFiles = 2000
	maxSourceBytes = 512 * 1024
)

// otelCode matches code that sets OpenTelemetry up, per language: an
// import of the SDK, API or a distro, or a launcher that loads one.
var otelCode = map[string]*regexp.Regexp{
	"python": regexp.MustCompile(`(?m)^\s*(?:from|import)\s+(?:opentelemetry|logfire|openinference)\b|\bopentelemetry-instrument\b`),
	"node":   regexp.MustCompile(`(?m)(?:\bfrom\s+|\brequire\(\s*|\bimport\(\s*|^\s*import\s+|--(?:require|import)[= ])['"]?(?:@opentelemetry/|@vercel/otel|@arizeai/openinference)`),
	"go":     regexp.MustCompile(`"go\.opentelemetry\.io/otel`),
}

// isSourceFile is whether a file can hold OpenTelemetry set-up code: source
// files, plus the files that launch an app (where opentelemetry-instrument
// or node --require goes).
func isSourceFile(name string) bool {
	switch filepath.Ext(name) {
	case ".py", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".go", ".sh":
		return true
	}
	return name == "Procfile" || name == "package.json" || strings.HasPrefix(name, "Dockerfile") || strings.HasSuffix(name, ".Dockerfile")
}

func codeLanguage(name string) string {
	switch filepath.Ext(name) {
	case ".py":
		return "python"
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return "node"
	case ".go":
		return "go"
	}
	return "" // launch files: any language
}

// requireOTelInCode keeps an otel component only when code sets
// OpenTelemetry up: a package in a manifest alone (often a leftover, or
// pinned for later) doesn't mean the app emits telemetry. A kept
// component's evidence becomes the file that does.
func requireOTelInCode(root string, sources []string, cs []Component, notes []string) ([]Component, []string) {
	wired := map[string]string{} // language family -> first file with set-up code
	need := map[string]bool{}
	for _, c := range cs {
		if c.Category == "otel" {
			need[langFamily(c.Language)] = true
		}
	}
	if len(need) == 0 {
		return cs, notes
	}
	for _, rel := range sources {
		lang := codeLanguage(rel)
		fams := []string{lang}
		if lang == "" {
			fams = []string{"python", "node", "go"}
		}
		var b []byte
		for _, fam := range fams {
			if !need[fam] || wired[fam] != "" {
				continue
			}
			if b == nil {
				var err error
				if b, err = readHead(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
					break
				}
			}
			if otelCode[fam].Match(b) {
				wired[fam] = rel
			}
		}
	}
	out := cs[:0]
	for _, c := range cs {
		if c.Category == "otel" {
			f := wired[langFamily(c.Language)]
			if f == "" {
				notes = append(notes, c.Name+" is a dependency in "+c.Evidence+", but no code sets OpenTelemetry up; treating the code as not instrumented yet.")
				continue
			}
			c.Evidence = f
		}
		out = append(out, c)
	}
	return out, notes
}

// playbookExists: an embedded playbook has this name.
func playbookExists(name string) bool {
	_, err := playbooks.Get(name)
	return err == nil
}

// bedrockCode is Python code that calls Amazon Bedrock through boto3: a
// bedrock-runtime client or its model calls.
var bedrockCode = regexp.MustCompile(`['"]bedrock(?:-agent)?-runtime['"]|\.(?:converse|converse_stream|invoke_model|invoke_model_with_response_stream)\(`)

// requireBedrockInCode keeps boto3 as an LLM client only when Python code
// calls Amazon Bedrock with it: most apps use the AWS SDK for S3, SQS or
// DynamoDB, which is no GenAI.
func requireBedrockInCode(root string, sources []string, cs []Component, notes []string) ([]Component, []string) {
	i := slices.IndexFunc(cs, func(c Component) bool { return c.Name == "boto3" && c.Category == "llm-client" })
	if i < 0 {
		return cs, notes
	}
	for _, rel := range sources {
		if codeLanguage(rel) != "python" {
			continue
		}
		if b, err := readHead(filepath.Join(root, filepath.FromSlash(rel))); err == nil && bedrockCode.Match(b) {
			cs[i].Evidence = rel
			return cs, notes
		}
	}
	notes = append(notes, "boto3 is a dependency in "+cs[i].Evidence+", but no code calls Amazon Bedrock with it; not treated as an LLM client.")
	return slices.Delete(cs, i, i+1), notes
}

func langFamily(lang string) string {
	if lang == "typescript" || lang == "javascript" {
		return "node"
	}
	return lang
}

func readHead(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- a file inside the target the user named
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, maxSourceBytes)
	n, err := io.ReadFull(f, b)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return b[:n], nil
}

func sortComponents(cs []Component) {
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].Category != cs[j].Category {
			return categoryRank(cs[i].Category) < categoryRank(cs[j].Category)
		}
		return cs[i].Name < cs[j].Name
	})
}

func categoryRank(c string) int {
	switch c {
	case "agent-framework":
		return 0
	case "llm-client":
		return 1
	case "otel":
		return 2
	}
	return 3
}

func isComposeFile(name string) bool {
	switch name {
	case "docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml":
		return true
	}
	return false
}

func nodeLanguage(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, "tsconfig.json")); err == nil {
		return "typescript"
	}
	return "javascript"
}

var pyReqName = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)

// pythonDeps reads dependency names from requirements files, pyproject.toml
// (PEP 621 and Poetry) and setup.py, loosely: any quoted or line-leading
// requirement string. Names are normalised (lowercase, _ and . as -).
func pythonDeps(path string) []string {
	f, err := os.Open(path) // #nosec G304 -- a manifest inside the target the user named
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	isReq := strings.HasSuffix(path, ".txt")
	quoted := regexp.MustCompile(`["']([A-Za-z0-9][A-Za-z0-9._\[\],-]*)\s*(?:[<>=!~;\[ ]|["'])`)
	poetryKey := regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)\s*=`)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		if isReq {
			if m := pyReqName.FindStringSubmatch(line); m != nil && !strings.HasPrefix(strings.TrimSpace(line), "-") {
				out = append(out, normPy(m[1]))
			}
			continue
		}
		for _, m := range quoted.FindAllStringSubmatch(line, -1) {
			name, _, _ := strings.Cut(m[1], "[")
			out = append(out, normPy(name))
		}
		if m := poetryKey.FindStringSubmatch(line); m != nil {
			out = append(out, normPy(m[1]))
		}
	}
	return out
}

func normPy(s string) string {
	return strings.NewReplacer("_", "-", ".", "-").Replace(strings.ToLower(strings.TrimSpace(s)))
}

func nodeDeps(path string) []string {
	b, err := os.ReadFile(path) // #nosec G304 -- a manifest inside the target the user named
	if err != nil {
		return nil
	}
	var pkg struct {
		Deps    map[string]string `json:"dependencies"`
		DevDeps map[string]string `json:"devDependencies"`
	}
	if json.Unmarshal(b, &pkg) != nil {
		return nil
	}
	var out []string
	for k := range pkg.Deps {
		out = append(out, k)
	}
	for k := range pkg.DevDeps {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func goDeps(path string) []string {
	b, err := os.ReadFile(path) // #nosec G304 -- a manifest inside the target the user named
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
		if len(f) >= 2 && strings.Contains(f[0], ".") && strings.HasPrefix(f[1], "v") {
			out = append(out, f[0])
		}
	}
	return out
}

// ComposeDetector reads a compose file: its services, their ports, the
// LLM providers their environment points at, and (for services built from
// a local context) what AppDetector finds there.
type ComposeDetector struct{}

type composeFile struct {
	Services map[string]struct {
		Image         string    `yaml:"image"`
		Build         yaml.Node `yaml:"build"`
		Ports         []any     `yaml:"ports"`
		Expose        []any     `yaml:"expose"`
		Environment   yaml.Node `yaml:"environment"`
		ContainerName string    `yaml:"container_name"`
		NetworkMode   string    `yaml:"network_mode"`
		Networks      yaml.Node `yaml:"networks"`
		DependsOn     yaml.Node `yaml:"depends_on"`
		Profiles      []string  `yaml:"profiles"`
	} `yaml:"services"`
}

func (ComposeDetector) Detect(ctx context.Context, t Target) (Detection, error) {
	d := Detection{Target: t}
	b, err := os.ReadFile(t.Location)
	if err != nil {
		return d, err
	}
	d.Source = b
	var cf composeFile
	if err := yaml.Unmarshal(b, &cf); err != nil {
		return d, fmt.Errorf("%s is not valid compose YAML: %w", t.Location, err)
	}
	if len(cf.Services) == 0 {
		return d, fmt.Errorf("%s has no services", t.Location)
	}
	dir := filepath.Dir(t.Location)
	names := make([]string, 0, len(cf.Services))
	for n := range cf.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	// A service another waits for to complete runs once and exits.
	oneShot := map[string]bool{}
	for _, n := range names {
		for _, dep := range completedDeps(cf.Services[n].DependsOn) {
			oneShot[dep] = true
		}
	}
	langs := map[string]bool{}
	for _, n := range names {
		s := cf.Services[n]
		if IsOBIService(n) || n == CollectorName {
			d.Notes = append(d.Notes, "Service "+n+" comes from an earlier bronto setup compose; applying replaces or removes it.")
			continue
		}
		svc := Service{Name: n, Image: s.Image, Build: buildContext(s.Build), ContainerName: s.ContainerName,
			NetworkMode: s.NetworkMode, Networks: networkNames(s.Networks), Profiles: s.Profiles, OneShot: oneShot[n]}
		if svc.OneShot {
			d.Notes = append(d.Notes, "Service "+n+" runs once (another service waits for it to complete): setup doesn't instrument it or wait for its data.")
		}
		for _, p := range append(append([]any{}, s.Ports...), s.Expose...) {
			if port := containerPort(p); port > 0 {
				svc.Ports = append(svc.Ports, port)
			}
		}
		img := strings.ToLower(s.Image)
		switch {
		case strings.Contains(img, "opentelemetry-collector") || strings.Contains(img, "otelcol"):
			svc.Components = append(svc.Components, Component{Name: "opentelemetry-collector", Category: "otel-collector", Evidence: "image " + s.Image})
		case strings.Contains(img, "ebpf-instrument") || strings.Contains(img, "beyla"):
			svc.Components = append(svc.Components, Component{Name: "obi", Category: "obi", Evidence: "image " + s.Image})
		}
		for _, k := range envKeys(s.Environment) {
			if provider, ok := llmEnvKeys[k]; ok {
				svc.Components = appendUnique(svc.Components, Component{Name: provider, Category: "llm-client", Evidence: "environment " + k})
			}
		}
		if svc.Build != "" {
			ctxDir := filepath.Join(dir, svc.Build)
			// Only what the Dockerfile copies into the image: a shared
			// build context holds other services' code too.
			include := dockerfileSources(ctxDir, buildDockerfile(s.Build), buildArgs(s.Build))
			if sub, err := detectApp(Target{Kind: KindApp, Location: ctxDir}, include); err == nil {
				for _, c := range sub.Components {
					c.Evidence = filepath.ToSlash(filepath.Join(svc.Build, c.Evidence))
					svc.Components = appendUnique(svc.Components, c)
				}
				for _, l := range sub.Languages {
					langs[l] = true
				}
			}
		}
		sortComponents(svc.Components)
		d.Services = append(d.Services, svc)
	}
	for l := range langs {
		d.Languages = append(d.Languages, l)
	}
	sort.Strings(d.Languages)
	return d, nil
}

func appendUnique(cs []Component, c Component) []Component {
	for _, x := range cs {
		if x.Name == c.Name && x.Category == c.Category {
			return cs
		}
	}
	return append(cs, c)
}

// completedDeps are the services a depends_on mapping waits for to
// complete (condition: service_completed_successfully). The short list
// form only waits for them to start.
func completedDeps(n yaml.Node) []string {
	var out []string
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if c := buildField(*n.Content[i+1], "condition"); c != nil && c.Value == "service_completed_successfully" {
			out = append(out, n.Content[i].Value)
		}
	}
	return out
}

// networkNames reads a compose service's networks: a list of names or a
// mapping keyed by name.
func networkNames(n yaml.Node) []string {
	var out []string
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			out = append(out, c.Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			out = append(out, n.Content[i].Value)
		}
	}
	sort.Strings(out)
	return out
}

// buildField is a key of a compose build mapping.
func buildField(n yaml.Node, key string) *yaml.Node {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// buildDockerfile is a compose build's dockerfile, relative to its
// context ("Dockerfile" when not set).
func buildDockerfile(n yaml.Node) string {
	if f := buildField(n, "dockerfile"); f != nil && f.Value != "" {
		return f.Value
	}
	return "Dockerfile"
}

// buildArgs are a compose build's args, from a mapping or KEY=value list.
func buildArgs(n yaml.Node) map[string]string {
	out := map[string]string{}
	a := buildField(n, "args")
	if a == nil {
		return out
	}
	switch a.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(a.Content); i += 2 {
			out[a.Content[i].Value] = a.Content[i+1].Value
		}
	case yaml.SequenceNode:
		for _, c := range a.Content {
			if k, v, ok := strings.Cut(c.Value, "="); ok {
				out[k] = v
			}
		}
	}
	return out
}

var (
	dockerVarRe  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	dockerCopyRe = regexp.MustCompile(`(?i)^(COPY|ADD)\s+(.*)$`)
	dockerArgRe  = regexp.MustCompile(`(?i)^ARG\s+([A-Za-z_][A-Za-z0-9_]*)(?:=(\S*))?`)
)

// dockerfileSources are the paths, relative to the build context, that a
// Dockerfile copies from it (COPY and ADD, without --from), with build
// args and ARG defaults filled in. nil means the whole context: no
// readable Dockerfile, a copy of the context root, or a source it can't
// resolve.
func dockerfileSources(ctxDir, dockerfile string, args map[string]string) []string {
	b, err := readHead(filepath.Join(ctxDir, filepath.FromSlash(dockerfile)))
	if err != nil {
		return nil
	}
	vars := map[string]string{}
	var out []string
	// Join continuation lines first.
	text := strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\\\n", " ")
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if m := dockerArgRe.FindStringSubmatch(line); m != nil {
			if v, ok := args[m[1]]; ok {
				vars[m[1]] = v
			} else {
				vars[m[1]] = m[2]
			}
			continue
		}
		m := dockerCopyRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var words []string
		if rest := strings.TrimSpace(m[2]); strings.HasPrefix(rest, "[") {
			if json.Unmarshal([]byte(rest), &words) != nil {
				return nil
			}
		} else {
			words = strings.Fields(rest)
		}
		var srcs []string
		from := false
		for _, w := range words {
			if strings.HasPrefix(w, "--") {
				from = from || strings.HasPrefix(w, "--from")
				continue
			}
			srcs = append(srcs, w)
		}
		if from || len(srcs) < 2 {
			continue // from another stage or image, not the context
		}
		for _, src := range srcs[:len(srcs)-1] {
			unresolved := false
			src = dockerVarRe.ReplaceAllStringFunc(src, func(v string) string {
				name := strings.Trim(v, "${}")
				val, ok := vars[name]
				if !ok || val == "" {
					unresolved = true
				}
				return val
			})
			if strings.Contains(src, "://") {
				continue // ADD from a URL
			}
			clean := path.Clean("/" + filepath.ToSlash(src))
			if unresolved || clean == "/" {
				return nil
			}
			clean = strings.TrimPrefix(clean, "/")
			if strings.ContainsAny(clean, "*?[") {
				matches, _ := filepath.Glob(filepath.Join(ctxDir, filepath.FromSlash(clean)))
				for _, mt := range matches {
					if rel, err := filepath.Rel(ctxDir, mt); err == nil {
						out = append(out, filepath.ToSlash(rel))
					}
				}
				continue
			}
			out = append(out, clean)
		}
	}
	if out == nil {
		return nil
	}
	return out
}

func buildContext(n yaml.Node) string {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Value
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "context" {
				return n.Content[i+1].Value
			}
		}
	}
	return ""
}

// containerPort reads the container side of a compose port: 8080,
// "8080", "3000:8080", "127.0.0.1:3000:8080/tcp", or {target: 8080}.
func containerPort(p any) int {
	switch v := p.(type) {
	case int:
		return v
	case string:
		s, _, _ := strings.Cut(v, "/")
		parts := strings.Split(s, ":")
		last := parts[len(parts)-1]
		last, _, _ = strings.Cut(last, "-") // a range: take its start
		n, _ := strconv.Atoi(last)
		return n
	case map[string]any:
		if t, ok := v["target"].(int); ok {
			return t
		}
	}
	return 0
}

// envKeys lists a compose environment's names, from a map or a list.
func envKeys(n yaml.Node) []string {
	var out []string
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			out = append(out, n.Content[i].Value)
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			k, _, _ := strings.Cut(c.Value, "=")
			out = append(out, k)
		}
	}
	return out
}

// Kubectl runs kubectl with args and returns stdout. Detection only ever
// passes read-only verbs (get).
type Kubectl func(ctx context.Context, args ...string) ([]byte, error)

// ClusterDetector lists a cluster's workloads with kubectl, read-only.
type ClusterDetector struct {
	Kubectl Kubectl
}

type k8sList struct {
	Items []struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Image string `json:"image"`
						Ports []struct {
							ContainerPort int `json:"containerPort"`
						} `json:"ports"`
						Env []struct {
							Name string `json:"name"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	} `json:"items"`
}

// systemNamespaces hold the cluster's own workloads, not the user's.
var systemNamespaces = map[string]bool{"kube-system": true, "kube-public": true, "kube-node-lease": true, "local-path-storage": true}

func (c ClusterDetector) Detect(ctx context.Context, t Target) (Detection, error) {
	d := Detection{Target: t}
	if c.Kubectl == nil {
		return d, fmt.Errorf("kubectl is not available")
	}
	args := []string{"get", "deployments,statefulsets,daemonsets", "--all-namespaces", "-o", "json"}
	if t.Location != "" {
		args = append([]string{"--context", t.Location}, args...)
	}
	out, err := c.Kubectl(ctx, args...)
	if err != nil {
		return d, err
	}
	var list k8sList
	if err := json.Unmarshal(out, &list); err != nil {
		return d, fmt.Errorf("unexpected kubectl output: %w", err)
	}
	for _, it := range list.Items {
		if systemNamespaces[it.Metadata.Namespace] {
			continue
		}
		svc := Service{Name: it.Metadata.Name, Namespace: it.Metadata.Namespace, Kind: it.Kind}
		for _, ct := range it.Spec.Template.Spec.Containers {
			if svc.Image == "" {
				svc.Image = ct.Image
			}
			for _, p := range ct.Ports {
				svc.Ports = append(svc.Ports, p.ContainerPort)
			}
			img := strings.ToLower(ct.Image)
			switch {
			case strings.Contains(img, "opentelemetry-collector") || strings.Contains(img, "otelcol"):
				svc.Components = appendUnique(svc.Components, Component{Name: "opentelemetry-collector", Category: "otel-collector", Evidence: "image " + ct.Image})
			case strings.Contains(img, "ebpf-instrument") || strings.Contains(img, "beyla"):
				svc.Components = appendUnique(svc.Components, Component{Name: "obi", Category: "obi", Evidence: "image " + ct.Image})
			}
			for _, e := range ct.Env {
				if provider, ok := llmEnvKeys[e.Name]; ok {
					svc.Components = appendUnique(svc.Components, Component{Name: provider, Category: "llm-client", Evidence: "env " + e.Name})
				}
			}
		}
		d.Services = append(d.Services, svc)
	}
	sort.SliceStable(d.Services, func(i, j int) bool {
		a, b := d.Services[i], d.Services[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	c.detectPlatform(ctx, t, &d)
	return d, nil
}

// Managed platforms where OBI's privileged DaemonSet can't run.
const (
	PlatformGKEAutopilot = "gke-autopilot"
	PlatformEKSFargate   = "eks-fargate"
	PlatformOpenShift    = "openshift"
)

// Signals, all read-only (kubectl get nodes, kubectl api-versions):
//   - GKE Autopilot: Autopilot manages nodes named gk3-*
//     (https://cloud.google.com/kubernetes-engine/docs/how-to/autopilot-classes-standard-clusters),
//     and blocks privileged containers and host namespaces unless a
//     workload is allowlisted
//     (https://cloud.google.com/kubernetes-engine/docs/concepts/autopilot-security).
//   - EKS Fargate: Fargate nodes carry eks.amazonaws.com/compute-type=fargate
//     (and are named fargate-*); DaemonSets and privileged containers
//     aren't supported on Fargate
//     (https://docs.aws.amazon.com/eks/latest/userguide/fargate.html).
//   - OpenShift: the security.openshift.io API group (SecurityContextConstraints,
//     https://docs.redhat.com/en/documentation/openshift_container_platform/4.22/html/security_apis/securitycontextconstraints-security-openshift-io-v1):
//     a privileged pod needs the privileged SCC granted to its service account.
const (
	fargateLabel        = "eks.amazonaws.com/compute-type"
	autopilotNodePrefix = "gk3-"
	openShiftAPIGroup   = "security.openshift.io/"
)

type nodeList struct {
	Items []struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	} `json:"items"`
}

// detectPlatform looks for managed platforms that block a privileged
// DaemonSet. A user who can't list nodes or API groups gets a note, not an
// error: the plan still works on an ordinary cluster.
func (c ClusterDetector) detectPlatform(ctx context.Context, t Target, d *Detection) {
	kubectl := func(args ...string) ([]byte, error) {
		if t.Location != "" {
			args = append([]string{"--context", t.Location}, args...)
		}
		return c.Kubectl(ctx, args...)
	}
	if out, err := kubectl("api-versions"); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), openShiftAPIGroup) {
				d.Platform = &Platform{Name: PlatformOpenShift, Evidence: "API group " + strings.TrimSpace(line), Blocks: true}
				return
			}
		}
	}
	out, err := kubectl("get", "nodes", "-o", "json")
	if err != nil {
		d.Notes = append(d.Notes, "Couldn't list the nodes, so managed platforms that block privileged pods (GKE Autopilot, EKS Fargate) weren't checked.")
		return
	}
	var nodes nodeList
	if json.Unmarshal(out, &nodes) != nil || len(nodes.Items) == 0 {
		return
	}
	var fargate, autopilot []string
	for _, n := range nodes.Items {
		switch {
		case n.Metadata.Labels[fargateLabel] == "fargate" || strings.HasPrefix(n.Metadata.Name, "fargate-"):
			fargate = append(fargate, n.Metadata.Name)
		case strings.HasPrefix(n.Metadata.Name, autopilotNodePrefix):
			autopilot = append(autopilot, n.Metadata.Name)
		}
	}
	all := len(nodes.Items)
	switch {
	case len(fargate) == all:
		d.Platform = &Platform{Name: PlatformEKSFargate, Evidence: "every node has " + fargateLabel + "=fargate", Blocks: true}
	case len(autopilot) == all:
		d.Platform = &Platform{Name: PlatformGKEAutopilot, Evidence: "every node is managed by Autopilot (" + autopilotNodePrefix + "*)", Blocks: true}
	case len(fargate) > 0:
		d.Platform = &Platform{Name: PlatformEKSFargate, Evidence: fmt.Sprintf("%d of %d nodes have %s=fargate", len(fargate), all, fargateLabel)}
		d.Notes = append(d.Notes, "Pods on EKS Fargate nodes run no DaemonSets, so OBI won't see workloads scheduled there (Fargate profiles); move them to EC2 nodes or instrument them in code (bronto setup app).")
	case len(autopilot) > 0:
		d.Platform = &Platform{Name: PlatformGKEAutopilot, Evidence: fmt.Sprintf("%d of %d nodes are managed by Autopilot (%s*)", len(autopilot), all, autopilotNodePrefix)}
		d.Notes = append(d.Notes, "Autopilot-managed nodes (gk3-*) don't run privileged pods, so OBI won't see workloads scheduled there; instrument them in code (bronto setup app).")
	}
}

// AutopilotAllowlistIssue tracks getting OBI allowlisted for GKE Autopilot.
const AutopilotAllowlistIssue = "https://github.com/open-telemetry/community/issues/3083"

// Stop is why setup cluster can't install OBI on a blocking platform, and
// the way out.
func (p Platform) Stop() (msg, hint string) {
	app := "Instrument the agent services in code instead (the full tier, OpenTelemetry SDK): run bronto setup app on each service's repository."
	switch p.Name {
	case PlatformGKEAutopilot:
		return "GKE Autopilot doesn't run privileged pods or pods in the host's namespaces unless they are allowlisted, so OBI's DaemonSet can't run here (" + p.Evidence + ")",
			app + " Allowlisting OBI for Autopilot is being pursued: " + AutopilotAllowlistIssue + "."
	case PlatformEKSFargate:
		return "EKS Fargate runs no DaemonSets and no privileged containers, so OBI can't run here (" + p.Evidence + ")",
			app + " Or run the agent services on EC2 nodes (a managed node group) and rerun bronto setup cluster."
	case PlatformOpenShift:
		return "OpenShift admits OBI's privileged DaemonSet only with the privileged SecurityContextConstraints granted to its service account, which bronto setup cluster doesn't do (" + p.Evidence + ")",
			app
	}
	return "OBI's privileged DaemonSet can't run on " + p.Name + " (" + p.Evidence + ")", app
}
