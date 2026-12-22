package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// skillDocFiles lists the repo-root docs the doc-rot guard covers. Every
// hand-written page of the docs site (handWrittenDocFiles) is covered too.
var skillDocFiles = []string{"skill.md", "README.md", "llms.txt"}

// docsContentDir is the docs site's content root, relative to the repo
// root; docsReferenceDir (under it) holds the GENERATED command reference,
// and docsAPICoverageFile the GENERATED API coverage page. The guards skip
// both: they are derived from the command tree (and the API coverage map,
// checked by TestAPICoverage), so they are correct by construction and
// checked by `make docs-reference-check`. Mentioning every command, the
// coverage page must not count as teaching it.
const (
	docsContentDir      = "docs/cli"
	docsReferenceDir    = docsContentDir + "/reference/commands"
	docsAPICoverageFile = docsContentDir + "/reference/api-coverage.mdx"
)

// handWrittenDocFiles returns the repo-relative paths (sorted, slash-
// separated) of every .md/.mdx page under docsContentDir except the
// generated reference and API coverage page. Zero pages is fine (the site may be empty); a
// missing content directory is an error — the guard must not silently
// pass because the docs moved.
func handWrittenDocFiles(repoRoot string) ([]string, error) {
	contentRoot := filepath.Join(repoRoot, filepath.FromSlash(docsContentDir))
	if fi, err := os.Stat(contentRoot); err != nil {
		return nil, fmt.Errorf("docs content directory %s is missing (did the docs site move? update docsContentDir): %w", docsContentDir, err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("docs content path %s is not a directory", docsContentDir)
	}
	refRoot := filepath.Join(repoRoot, filepath.FromSlash(docsReferenceDir))
	var files []string
	err := filepath.WalkDir(contentRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == refRoot {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext == ".md" || ext == ".mdx" {
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			if rel = filepath.ToSlash(rel); rel != docsAPICoverageFile {
				files = append(files, rel)
			}
		}
		return nil
	})
	return files, err
}

// brontoInvocation captures the first token after a "bronto " prefix in a
// code span, e.g. "bronto auth login" -> "auth", "bronto --help" -> "--help".
var brontoInvocation = regexp.MustCompile(`^bronto\s+(\S+)`)

// inlineCodeSpan matches a single-backtick inline code span's content.
var inlineCodeSpan = regexp.MustCompile("`([^`]+)`")

// ignoreMarker, when present anywhere on a line, exempts every bronto-
// prefixed code span on that line from the registered-command/flag check.
// Use it for illustrative examples (e.g. a plugin invocation) whose first
// token is deliberately not a real command.
const ignoreMarker = "skilldoc:ignore"

// TestSkillDocCommandsAreReal is the mechanical doc-rot guard: it scans
// each file in skillDocFiles, plus every hand-written docs-site page
// (handWrittenDocFiles: docs/cli/**/*.{md,mdx} minus the
// generated reference), for backtick code spans — both inline `...`
// and fenced ``` blocks (one span per line) — that start with "bronto ",
// and asserts the first token after "bronto" is either:
//
//   - a registered top-level command (from NewRootCmd().Commands()), or
//   - a registered long flag, "--x" form (from the root's full flag set,
//     which includes persistent flags plus cobra's auto-added
//     help/version).
//
// When the first token resolves to a command GROUP (has subcommands and
// is not itself runnable, e.g. "traces" or "auth"), checkDeeperTokens
// additionally walks subsequent bare-word tokens as long as they keep
// resolving to a registered subcommand, so "bronto traces frobnicate"
// fails even though "traces" alone is valid — it stops at the first
// leaf/runnable command, flag, placeholder, or quoted-string start,
// since anything past that point is an ordinary argument, not a
// subcommand.
//
// Two kinds of tokens are exempt everywhere: placeholders written as
// "<...>" (e.g. "bronto <resource> list"), and any span on a line
// carrying the "skilldoc:ignore" marker comment.
//
// The matcher is deliberately simple: a doc author who wants a "bronto
// foo" example excluded from the check either uses a "<...>" placeholder
// or adds "<!-- skilldoc:ignore: why -->" on the same line.
func TestSkillDocCommandsAreReal(t *testing.T) {
	root := NewRootCmd()
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()
	root.InitDefaultCompletionCmd() // cobra registers this lazily in ExecuteC

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")

	siteFiles, err := handWrittenDocFiles(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, docFile := range append(append([]string(nil), skillDocFiles...), siteFiles...) {
		path := filepath.Join(repoRoot, docFile)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", docFile, err)
		}
		for _, span := range brontoCodeSpans(string(data)) {
			for _, prob := range docSpanProblems(root, span) {
				t.Errorf("%s: %s (from code span %q)", docFile, prob, span.text)
			}
		}
	}
}

// docSpanProblems is the doc-rot checker proper: it validates one
// "bronto ..." code span against the real command tree and returns a
// problem string per defect found (empty = span is fine). Factored out of
// TestSkillDocCommandsAreReal so the checker itself is testable — see
// TestDocCheckerCatchesUnknownFlags, which pins that the checker can
// actually fail on the defect classes it claims to guard against.
//
// Checks performed: the first token after "bronto" must be a registered
// top-level command or root-level long flag; while the resolved command is
// a non-runnable group, subsequent bare-word tokens must keep resolving to
// registered subcommands (via cobra's own Command.Find). Tokens that are
// "<placeholders>", quoted strings, or anything after the first
// non-subcommand token are ordinary arguments. Spans marked
// skilldoc:ignore are exempt.
func docSpanProblems(root *cobra.Command, span codeSpan) []string {
	if span.ignore {
		return nil
	}
	m := brontoInvocation.FindStringSubmatch(span.text)
	if m == nil {
		return nil
	}
	token := m[1]
	if strings.HasPrefix(token, "<") && strings.HasSuffix(token, ">") {
		return nil
	}
	if strings.HasPrefix(token, "--") {
		flags := map[string]bool{}
		root.Flags().VisitAll(func(f *pflag.Flag) { flags["--"+f.Name] = true })
		if !flags[token] {
			return []string{fmt.Sprintf("%q is not a registered flag", token)}
		}
		return nil
	}
	var cmd *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == token {
			cmd = c
			break
		}
	}
	if cmd == nil {
		return []string{fmt.Sprintf("%q is not a registered command", token)}
	}
	return deeperTokenProblems(span, cmd)
}

// deeperTokenProblems resolves the code span's tokens past the first one,
// descending through the command tree via cobra's own Command.Find as
// long as the current command is a non-runnable group (HasSubCommands
// and not Runnable). Descent stops — treating everything from there on
// as ordinary positional args/flags rather than further subcommands — at
// the first token that is a flag ("-..."), a "<placeholder>", the start
// of a quoted string (double or single quote), or once the resolved
// command is runnable (a leaf, or a group with its own default action).
//
// Past the descent, every long-flag token ("--x" or "--x=v") must exist
// on the resolved command (its own flags plus inherited persistent ones).
// The 2026-07-23 audit found the old checker stopped cold at the first
// "-" token, so a renamed or phantom flag in any example sailed through —
// exactly the drift class this guard exists for. Tokens inside quoted
// arguments are skipped (a quoted query is data, not flags), as are
// "<placeholder>" flag values and short flags (too example-polymorphic to
// pin: -f is a different flag on different commands).
func deeperTokenProblems(span codeSpan, cmd *cobra.Command) []string {
	words := strings.Fields(span.text)
	if len(words) < 3 { // "bronto" + first token + at least one more
		return nil
	}
	var probs []string
	cur := cmd
	descending := true
	var inQuote byte
	for _, w := range words[2:] {
		if inQuote != 0 {
			if strings.HasSuffix(w, string(inQuote)) {
				inQuote = 0
			}
			continue
		}
		if shellOperators[w] {
			break // the rest of the line is another program (| jq ..., && ...)
		}
		if w[0] == '\'' || w[0] == '"' {
			if len(w) < 2 || !strings.HasSuffix(w, w[:1]) {
				inQuote = w[0]
			}
			descending = false
			continue
		}
		if descending {
			switch {
			// A runnable group with positional args (setup <agent>) still
			// descends into a subcommand the word names (setup verify).
			case !cur.HasSubCommands() || (cur.Runnable() && !IsHelpOnlyGroup(cur) && !hasSubcommandNamed(cur, w)):
				descending = false
			case strings.HasPrefix(w, "-"), strings.HasPrefix(w, "<"):
				descending = false
			default:
				next, _, _ := cur.Find([]string{w})
				if next == cur {
					probs = append(probs, fmt.Sprintf("%q is not a registered subcommand of %q", w, cur.CommandPath()))
					return probs
				}
				cur = next
				continue
			}
		}
		if strings.HasPrefix(w, "--") {
			name := strings.TrimPrefix(strings.SplitN(w, "=", 2)[0], "--")
			if name == "" || name == "help" { // bare "--" separator; lazily-added help flag
				continue
			}
			if cur.Flags().Lookup(name) == nil && cur.InheritedFlags().Lookup(name) == nil {
				probs = append(probs, fmt.Sprintf("--%s is not a flag of %q", name, cur.CommandPath()))
			}
		}
	}
	return probs
}

// shellOperators end a bronto invocation inside a code span: whatever
// follows ("| jq -r ...", "&& echo ok", "> out.json") belongs to another
// program or the shell, so its flags are not bronto's.
var shellOperators = map[string]bool{"|": true, "||": true, "&&": true, ";": true, ">": true, ">>": true, "2>": true, "2>&1": true, "<": true, "&": true}

// TestDocCheckerCatchesUnknownFlags tests the checker itself: a doc-rot
// guard that cannot fail on a defect class guards nothing (the 2026-07-23
// audit found exactly that — renamed or phantom flags in examples sail
// through because the checker stops at the first "-" token). Every span
// here uses a real command with a flag that does not exist on it; the
// checker must report a problem for each.
func TestDocCheckerCatchesUnknownFlags(t *testing.T) {
	root := NewRootCmd()
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()

	bad := []string{
		"bronto search 'error' --no-such-flag",
		"bronto monitors list --definitely-not-real",
		"bronto tail --nope 5m",
		"bronto monitors update <id> --frobnicate x",
		"bronto search 'a | b' --no-such-flag", // a quoted pipe is data, not a shell pipe
	}
	for _, text := range bad {
		if probs := docSpanProblems(root, codeSpan{text: text}); len(probs) == 0 {
			t.Errorf("checker accepted %q — unknown flag not caught", text)
		}
	}

	good := []string{
		"bronto search 'error' --since 1h -o json",
		"bronto monitors list -o json",
		"bronto tail --window 30s",
		"bronto exports create --dataset <id> --since 1h --wait",
		"bronto send --dataset <id> --message 'one event' --dry-run",
		"bronto api GET /monitors -f limit=10",
		"bronto search 'status >= 500' -o json | jq --raw-output .message",
		"bronto datasets list -o json && echo --not-a-bronto-flag",
	}
	for _, text := range good {
		if probs := docSpanProblems(root, codeSpan{text: text}); len(probs) != 0 {
			t.Errorf("checker rejected valid span %q: %v", text, probs)
		}
	}
}

type codeSpan struct {
	text   string
	ignore bool
}

// brontoCodeSpans extracts every "bronto "-prefixed code span from doc:
// each line of a fenced ``` block is treated as one span, and each
// single-backtick `...` span outside a fence is checked independently. A
// span's ignore bit is set when its source line contains ignoreMarker.
//
// A shell prompt ("$ bronto ...") counts as a bronto span, with the prompt
// stripped. Inside a ```console block only prompt lines are commands — the
// lines after them are expected output (the snippet-tester convention in
// docs/AGENTS.md), so an output line that happens to start with "bronto "
// is not checked.
func brontoCodeSpans(doc string) []codeSpan {
	var spans []codeSpan
	inFence, console := false, false
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			info := strings.Fields(strings.TrimLeft(trimmed, "`"))
			console = inFence && len(info) > 0 && info[0] == "console"
			continue
		}
		ignore := strings.Contains(line, ignoreMarker)
		if inFence {
			text, prompted := strings.CutPrefix(trimmed, "$ ")
			if console && !prompted {
				continue
			}
			if strings.HasPrefix(text, "bronto ") {
				spans = append(spans, codeSpan{text: strings.TrimSpace(text), ignore: ignore})
			}
			continue
		}
		for _, m := range inlineCodeSpan.FindAllStringSubmatch(line, -1) {
			text, _ := strings.CutPrefix(m[1], "$ ")
			if strings.HasPrefix(text, "bronto ") {
				spans = append(spans, codeSpan{text: text, ignore: ignore})
			}
		}
	}
	return spans
}

// TestBrontoCodeSpansExtraction pins the extractor's handling of the docs
// site's snippet conventions: "$ " prompts are stripped (so prompted
// commands are checked at all), and console-block output lines are not
// mistaken for commands.
func TestBrontoCodeSpansExtraction(t *testing.T) {
	doc := strings.Join([]string{
		"Run `bronto ping` or `$ bronto version`.",
		"{/* test: tty */}",
		"```console",
		"$ bronto search 'status >= 500' --since 1h",
		"bronto output line that is not a command",
		"$ echo not-bronto",
		"```",
		"```sh",
		"$ bronto tail --window 30s",
		"bronto datasets list # skilldoc:ignore",
		"```",
	}, "\n")
	var got []string
	for _, s := range brontoCodeSpans(doc) {
		got = append(got, fmt.Sprintf("%s|%v", s.text, s.ignore))
	}
	want := []string{
		"bronto ping|false",
		"bronto version|false",
		"bronto search 'status >= 500' --since 1h|false",
		"bronto tail --window 30s|false",
		"bronto datasets list # skilldoc:ignore|true",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("spans:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestSkillDocCoversAllCommands is the other half of doc-rot protection:
// TestSkillDocCommandsAreReal catches PHANTOM commands in the docs; this
// catches MISSING ones — every registered top-level command must at least
// be named in skill.md, so new commands can't ship invisible to agents.
// (The 2026-07-19 fresh-eyes review found eleven resources absent.)
func TestSkillDocCoversAllCommands(t *testing.T) {
	root := NewRootCmd()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "..", "..", "skill.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	for _, c := range root.Commands() {
		name := c.Name()
		switch name {
		case "help", "completion": // cobra builtins
			continue
		}
		if c.Hidden {
			continue // hidden easter eggs are deliberately undocumented
		}
		if !strings.Contains(doc, name) {
			t.Errorf("skill.md never mentions the %q command — agents won't know it exists", name)
		}
	}
}

func hasSubcommandNamed(c *cobra.Command, name string) bool {
	for _, s := range c.Commands() {
		if s.Name() == name || s.HasAlias(name) {
			return true
		}
	}
	return false
}
