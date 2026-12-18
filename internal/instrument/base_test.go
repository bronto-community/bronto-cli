package instrument

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/instrument/ollygarden"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Java, .NET and Ruby are detected from their manifests, where there is
// code in the language next to or below the manifest.
func TestDetectMoreLanguages(t *testing.T) {
	for _, tc := range []struct {
		files map[string]string
		want  []string
	}{
		{map[string]string{"pom.xml": "<project/>", "src/main/java/com/acme/shop/api/App.java": "class App {}"}, []string{"java"}},
		{map[string]string{"build.gradle.kts": "", "App.kt": ""}, []string{"java"}},
		{map[string]string{"svc/build.gradle": "", "svc/Main.java": ""}, []string{"java"}},
		{map[string]string{"Api.csproj": "<Project/>", "Program.cs": ""}, []string{"dotnet"}},
		{map[string]string{"App.sln": "", "src/Lib/Lib.fsproj": "", "src/Lib/Lib.fs": ""}, []string{"dotnet"}},
		{map[string]string{"Gemfile": "source 'https://rubygems.org'\ngem 'rails'\n", "app/models/user.rb": ""}, []string{"ruby"}},
		{map[string]string{"go.mod": "module x\n", "main.go": "", "Gemfile": "", "lib/tool.rb": ""}, []string{"go", "ruby"}},
		// A manifest without code in its language isn't the app's.
		{map[string]string{"pom.xml": "<project/>"}, nil},
		{map[string]string{"Gemfile": "", "go.mod": "module x\n", "main.go": ""}, []string{"go"}},
	} {
		d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: writeFiles(t, tc.files)})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d.Languages, tc.want) {
			t.Errorf("%v: languages = %v, want %v", tc.files, d.Languages, tc.want)
		}
	}
}

// Tooling and docs manifests in another language's repository add no
// language, so no skill step.
func TestDetectToolingManifests(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"husky and prettier in a Go repo": {map[string]string{
			"go.mod": "module x\n", "main.go": "package main\n",
			"package.json":         `{"private":true,"scripts":{"prepare":"husky"},"devDependencies":{"husky":"^9","prettier":"^3"}}`,
			"commitlint.config.js": "module.exports = {}\n", ".prettierrc.js": "module.exports = {}\n",
		}, []string{"go"}},
		"Jekyll docs in a Python repo": {map[string]string{
			"pyproject.toml": "[project]\nname = \"x\"\n", "src/x/app.py": "print(1)\n",
			"docs/Gemfile": "source 'https://rubygems.org'\ngem 'jekyll'\n", "docs/_plugins/tags.rb": "",
		}, []string{"python"}},
		"Jekyll site at the top": {map[string]string{
			"Gemfile": "gem \"github-pages\", group: :jekyll_plugins\n", "_plugins/x.rb": "", "main.py": "", "requirements.txt": "flask\n",
		}, []string{"python"}},
		"a docs site's package.json": {map[string]string{
			"go.mod": "module x\n", "cmd/x/main.go": "package main\n",
			"website/package.json": `{"dependencies":{"docusaurus":"^3"}}`, "website/src/pages/index.js": "",
		}, []string{"go"}},
		"a Node app next to Go": {map[string]string{
			"go.mod": "module x\n", "main.go": "package main\n",
			"web/package.json": `{"dependencies":{"express":"^5"}}`, "web/server.js": "",
		}, []string{"go", "javascript"}},
	} {
		d, err := AppDetector{}.Detect(context.Background(), Target{Kind: KindApp, Location: writeFiles(t, tc.files)})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d.Languages, tc.want) {
			t.Errorf("%s: languages = %v, want %v", name, d.Languages, tc.want)
		}
		p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, Endpoint: "https://ingestion.eu.bronto.io"})
		if err != nil {
			t.Fatal(err)
		}
		if n := len(baseSkills(d)); n != len(tc.want) || countSkillSteps(p) != n {
			t.Errorf("%s: %d skills, %d skill steps", name, n, countSkillSteps(p))
		}
	}
}

func countSkillSteps(p Plan) int {
	n := 0
	for _, s := range p.Steps {
		if s.Skill != nil {
			n++
		}
	}
	return n
}

// An app without GenAI code gets the full tier from auto, with one base
// step per OpenTelemetry skill and no GenAI expectations.
func TestPlanAppBase(t *testing.T) {
	d := Detection{Target: Target{Kind: KindApp, Location: "shop"}, Languages: []string{"go", "javascript", "typescript"}}
	p, err := DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, Endpoint: "https://ingestion.eu.bronto.io"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Tier != TierFull {
		t.Fatalf("tier = %s, want full", p.Tier)
	}
	var skills []string
	for _, s := range p.Steps {
		if s.Kind == StepAgentEdit {
			if s.Skill == nil || s.Playbook != "" {
				t.Fatalf("agent step %+v: want a base step with a skill", s)
			}
			if s.Skill.Repo != ollygarden.Repo || s.Skill.Version != ollygarden.Version || s.Skill.Commit != ollygarden.Commit {
				t.Errorf("skill ref %+v", s.Skill)
			}
			skills = append(skills, s.Skill.Name+"/"+s.Skill.Language)
		}
	}
	if !reflect.DeepEqual(skills, []string{"otel-go/go", "otel-js/javascript"}) {
		t.Errorf("skills = %v", skills)
	}
	if len(p.Verify.GenAIServices) > 0 || p.Verify.Command != "bronto setup verify --service shop" {
		t.Errorf("verify = %+v", p.Verify)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w, "nothing to follow") {
			t.Errorf("warning %q", w)
		}
	}

	// Existing OpenTelemetry: the step says to send it to Bronto too.
	d.Components = []Component{{Name: "opentelemetry-sdk", Category: "otel", Language: "typescript", Evidence: "otel.ts"}}
	p, _ = DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, Endpoint: "https://ingestion.eu.bronto.io"})
	if s := p.Steps[1]; s.Skill == nil || !strings.HasPrefix(s.Summary, "OpenTelemetry is already set up in the javascript code") {
		t.Errorf("step = %+v", s)
	}

	// No language with a skill: auto stays baseline.
	d = Detection{Target: Target{Kind: KindApp, Location: "x"}, Languages: []string{"rust"}}
	p, _ = DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierAuto, Endpoint: "https://ingestion.eu.bronto.io"})
	if p.Tier != TierBaseline {
		t.Errorf("rust: tier = %s, want baseline", p.Tier)
	}
	p, _ = DefaultPlanner{}.Plan(context.Background(), d, Options{Tier: TierFull, Endpoint: "https://ingestion.eu.bronto.io"})
	if len(p.Warnings) == 0 || !strings.Contains(p.Warnings[0], "nothing to follow") {
		t.Errorf("rust full: warnings = %v", p.Warnings)
	}
}
