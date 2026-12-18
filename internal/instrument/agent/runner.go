package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ClaudeOptions configure a headless Claude Code run.
type ClaudeOptions struct {
	// Binary is the claude executable (default "claude").
	Binary string
	// Dir is the target directory; the agent runs in it and may edit
	// only files under it.
	Dir string
	// Smoke is the pinned smoke command the agent may run, exactly: a copy
	// of the script outside Dir, which the edit rules don't reach.
	Smoke string
	// ReadDirs are directories the agent may read besides Dir: the git
	// work tree Dir is in, the downloaded OpenTelemetry skills.
	ReadDirs []string
	// MaxTurns and MaxBudgetUSD cap a run; zero leaves the cap out.
	MaxTurns     int
	MaxBudgetUSD float64
	Model        string
	// Bare skips hooks, plugins, CLAUDE.md discovery and keychain reads
	// (Claude Code then needs ANTHROPIC_API_KEY). Right for CI.
	Bare bool
	// OnEvent, when set, gets each tool call and file edit as the stream
	// reports it, for a live view.
	OnEvent func(Event)
	// Commands are the other shell commands the agent may run, each
	// exactly: the check run's build commands (go build, mvn compile).
	Commands []string
	// WebDomains are the hosts the agent may fetch from with WebFetch,
	// to look up package versions; none leaves WebFetch out. Ignored with
	// Bare, which offers no WebFetch, and without WebFetchGuard.
	WebDomains []string
	// WebFetchGuard is the shell command (quoted as needed) of a
	// PreToolUse hook that gets WebDomains as arguments and refuses any
	// other host: Claude Code lets WebFetch reach its own pre-approved
	// documentation hosts whatever the allow rules say, and only a deny
	// rule or a hook stops that. Empty: no WebFetch.
	WebFetchGuard string
}

// WebDomains are the hosts an agent following an OpenTelemetry skill may
// fetch from (no Go module proxy or pkg.go.dev: both fetch arbitrary
// module origins, so a URL could carry data out; Go versions come from
// GitHub releases): the package registries of the supported languages, GitHub,
// and the OpenTelemetry docs and ecosystem explorer, where the skills look
// up current versions, release notes and what an instrumentation emits.
var WebDomains = []string{
	"pypi.org", "files.pythonhosted.org",
	"registry.npmjs.org",
	"repo1.maven.org", "search.maven.org",
	"api.nuget.org", "nuget.org", "www.nuget.org",
	"rubygems.org",
	"github.com", "api.github.com", "raw.githubusercontent.com",
	"opentelemetry.io", "explorer.opentelemetry.io",
}

// Tools is the tool set the agent is offered, with --bare or without.
// Claude Code with --bare (an API key) has only these three, whatever
// --tools says; passing them as --tools gives a logged-in run the same
// set, so the prompt and the permission rules hold in both modes. New
// files are created with Edit and an empty old_string; the prompt lists
// the target's files, so no search tools are needed. A run with
// WebDomains (not Bare) also gets WebFetch, limited to those hosts.
var Tools = []string{"Bash", "Edit", "Read"}

// AllowedTools are the permission rules: read the target and readDirs
// (its git work tree, the downloaded OpenTelemetry skills), and edit under
// the target. Anything else is denied. The smoke command the agent may
// run (ClaudeOptions.Smoke) is a pinned copy outside the target: it could
// otherwise edit the script, then run it.
//
// dir is the resolved target. The rules use absolute paths with Claude
// Code's "//" prefix (a single "/" anchors at the settings source, "./" at
// the current directory, which does not match once symlinks like /tmp ->
// /private/tmp are resolved).
func AllowedTools(dir string, readDirs ...string) []string {
	tools := []string{"Read(" + pathGlob(dir) + ")"}
	for _, d := range readDirs {
		if d != "" && d != dir {
			tools = append(tools, "Read("+pathGlob(d)+")")
		}
	}
	return append(tools, "Edit("+pathGlob(dir)+")")
}

// pathGlob is a permission rule's pattern for everything under dir.
func pathGlob(dir string) string {
	return "/" + filepath.ToSlash(dir) + "/**" // "/" + "/abs/path" gives the "//" anchor
}

// allowedTools are AllowedTools plus the options' commands (each exactly
// as given) and, outside Bare, WebFetch for WebDomains only.
func allowedTools(o ClaudeOptions) []string {
	tools := AllowedTools(o.Dir, o.ReadDirs...)
	if o.Smoke != "" {
		tools = append(tools, "Bash("+o.Smoke+")")
	}
	for _, c := range o.Commands {
		tools = append(tools, "Bash("+c+")")
	}
	for _, d := range webDomains(o) {
		tools = append(tools, "WebFetch(domain:"+d+")")
	}
	return tools
}

func webDomains(o ClaudeOptions) []string {
	if o.Bare || o.WebFetchGuard == "" {
		return nil
	}
	return o.WebDomains
}

// guardSettings is the --settings value with the WebFetch guard hook.
func guardSettings(o ClaudeOptions) string {
	command := o.WebFetchGuard
	for _, d := range webDomains(o) {
		command += " " + d
	}
	hook := map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "WebFetch",
		"hooks":   []any{map[string]any{"type": "command", "command": command}},
	}}}}
	b, _ := json.Marshal(hook)
	return string(b)
}

// ClaudeArgs are the arguments for claude. The prompt goes on stdin. In
// dontAsk mode anything not allowed is denied without a prompt, and no
// settings files are read, so a user's or the target repo's allow rules
// can't widen the tool set.
func ClaudeArgs(o ClaudeOptions) []string {
	args := []string{
		"-p",
		"--output-format", "stream-json", "--verbose",
		"--permission-mode", "dontAsk",
		"--setting-sources", "",
		"--strict-mcp-config",
		"--no-session-persistence",
	}
	tools := Tools
	if len(webDomains(o)) > 0 {
		tools = append(append([]string{}, Tools...), "WebFetch")
	}
	args = append(args, "--tools", strings.Join(tools, ","))
	for _, t := range allowedTools(o) {
		args = append(args, "--allowedTools", t)
	}
	if len(webDomains(o)) == 0 {
		args = append(args, "--disallowedTools", "WebFetch")
	} else {
		args = append(args, "--settings", guardSettings(o))
	}
	args = append(args, "--disallowedTools", "WebSearch")
	if o.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(o.MaxTurns))
	}
	if o.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(o.MaxBudgetUSD, 'f', -1, 64))
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	if o.Bare {
		args = append(args, "--bare")
	}
	return args
}

// Result is what a run reported in its final stream event.
type Result struct {
	Subtype           string  `json:"subtype"` // success, error_max_turns, error_max_budget_usd, ...
	IsError           bool    `json:"is_error"`
	Turns             int     `json:"turns"`
	CostUSD           float64 `json:"cost_usd"`
	InputTokens       int     `json:"input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	CacheReadTokens   int     `json:"cache_read_tokens"`
	CacheCreateTokens int     `json:"cache_creation_tokens"`
	PermissionDenials int     `json:"permission_denials"`
	// DeniedEdits are the file edits and writes that were denied.
	DeniedEdits []string      `json:"denied_edits,omitempty"`
	Summary     string        `json:"summary"`
	ToolCalls   int           `json:"tool_calls"`
	Wall        time.Duration `json:"wall_ns"`
}

// streamEvent is the subset of Claude Code's stream-json events we read.
type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	} `json:"message"`
	IsError           bool    `json:"is_error"`
	NumTurns          int     `json:"num_turns"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	Result            string  `json:"result"`
	PermissionDenials []struct {
		ToolName  string          `json:"tool_name"`
		ToolUseID string          `json:"tool_use_id"`
		ToolInput json.RawMessage `json:"tool_input"`
	} `json:"permission_denials"`
	Usage struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// ParseStream reads stream-json events, writes one progress line per tool
// call to progress, and returns the final result.
func ParseStream(r io.Reader, progress io.Writer) (Result, error) {
	return parseStream(r, progress, nil)
}

// parseStream is ParseStream that also reports events to onEvent.
func parseStream(r io.Reader, progress io.Writer, onEvent func(Event)) (Result, error) {
	var res Result
	found := false
	type call struct {
		name, detail string
		input        json.RawMessage
		existed      bool // a Write's file was there before the call
	}
	calls := map[string]call{}
	emit := func(e Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	denied := map[string]string{} // tool_use_id -> "Tool path"
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var ev streamEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "assistant":
			for _, c := range ev.Message.Content {
				if c.Type == "tool_use" {
					res.ToolCalls++
					calls[c.ID] = call{c.Name, toolDetail(c.Input), c.Input, fileExists(c.Name, c.Input)}
					if progress != nil {
						_, _ = fmt.Fprintf(progress, "  agent: tries %s %s\n", c.Name, toolDetail(c.Input))
					}
					emit(Event{Kind: EventTool, Tool: c.Name, Detail: toolDetail(c.Input)})
				}
			}
		case "user":
			for _, c := range ev.Message.Content {
				if c.Type != "tool_result" {
					continue
				}
				cl := calls[c.ToolUseID]
				if c.IsError && isEditTool(cl.name) && looksDenied(c.Content) {
					denied[c.ToolUseID] = cl.name + " " + cl.detail
				}
				if !c.IsError && isEditTool(cl.name) {
					emit(editEvent(cl.name, cl.input, cl.existed))
				}
				emit(Event{Kind: EventToolDone, Tool: cl.name, Detail: cl.detail, Failed: c.IsError})
			}
		case "result":
			found = true
			res.Subtype, res.IsError, res.Turns, res.CostUSD, res.Summary = ev.Subtype, ev.IsError, ev.NumTurns, ev.TotalCostUSD, ev.Result
			res.InputTokens, res.OutputTokens = ev.Usage.InputTokens, ev.Usage.OutputTokens
			res.CacheReadTokens, res.CacheCreateTokens = ev.Usage.CacheReadInputTokens, ev.Usage.CacheCreationInputTokens
			res.PermissionDenials = len(ev.PermissionDenials)
			for i, d := range ev.PermissionDenials {
				if !isEditTool(d.ToolName) {
					continue
				}
				id := d.ToolUseID
				if id == "" {
					id = "denial-" + strconv.Itoa(i)
				}
				denied[id] = d.ToolName + " " + toolDetail(d.ToolInput)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	for _, d := range denied {
		res.DeniedEdits = append(res.DeniedEdits, strings.TrimSpace(d))
	}
	sort.Strings(res.DeniedEdits)
	if !found {
		return res, errors.New("the agent ended without a result")
	}
	return res, nil
}

func isEditTool(name string) bool {
	switch name {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return true
	}
	return false
}

// looksDenied is whether a tool_result's content is a permission refusal.
func looksDenied(raw json.RawMessage) bool {
	t := strings.ToLower(string(raw))
	return strings.Contains(t, "permission") || strings.Contains(t, "denied")
}

// toolDetail is the file or command a tool call is about.
func toolDetail(raw json.RawMessage) string {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return ""
	}
	for _, k := range []string{"file_path", "command", "pattern", "path"} {
		if v, ok := in[k].(string); ok {
			if len(v) > 100 {
				v = v[:100] + "…"
			}
			return v
		}
	}
	return ""
}

// AgentEnv is the agent's environment: no Bronto credentials, and no
// OpenTelemetry settings, so the agent's own smoke runs export nowhere.
// Python doesn't write bytecode: the pinned smoke script reaches the app's
// code through symlinks, so a __pycache__ would land in the user's tree.
func AgentEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BRONTO_") || strings.HasPrefix(name, "OTEL_") || name == "PYTHONDONTWRITEBYTECODE" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PYTHONDONTWRITEBYTECODE=1")
}

// claudeWaitDelay is how long RunClaude waits for output to close after
// Claude Code exits.
const claudeWaitDelay = 2 * time.Second

// RunClaude runs Claude Code headless with prompt on stdin, streaming
// progress, and returns its result.
func RunClaude(ctx context.Context, o ClaudeOptions, prompt string, progress, stderr io.Writer) (Result, error) {
	bin := o.Binary
	if bin == "" {
		bin = "claude"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return Result{}, fmt.Errorf("%s isn't on PATH", bin)
	}
	cmd := exec.CommandContext(ctx, path, ClaudeArgs(o)...) // #nosec G204 -- fixed flags; the prompt goes on stdin
	cmd.Dir = o.Dir
	cmd.Env = AgentEnv(os.Environ())
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Stderr = stderr
	// A process the agent left running must not hold Wait forever.
	cmd.WaitDelay = claudeWaitDelay
	// The stream goes through our own pipe, not the process's: a child
	// the agent left running keeps the process's pipe open, and the
	// parser would wait on it forever. Wait gives up on it after
	// WaitDelay, and closing pw then ends the parser.
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	type parsed struct {
		res  Result
		perr error
	}
	done := make(chan parsed, 1)
	go func() {
		r, e := parseStream(pr, progress, o.OnEvent)
		_, _ = io.Copy(io.Discard, pr) // keep Wait's copy from blocking after an early stop
		done <- parsed{r, e}
	}()
	werr := cmd.Wait()
	_ = pw.Close()
	p := <-done
	res, perr := p.res, p.perr
	res.Wall = time.Since(start)
	if perr != nil {
		if werr != nil {
			return res, fmt.Errorf("%w: %w", werr, perr)
		}
		return res, perr
	}
	// claude exits non-zero when a cap ends the run; the result says so.
	return res, nil
}

// ResolveDir is the absolute path of dir with symlinks resolved, so the
// agent's working directory and its edit rules name the same real path.
func ResolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// Snapshot maps each file under dir (outside VCS, virtualenv, dependency
// and cache directories) to a hash of its content.
func Snapshot(dir string) (map[string]string, error) {
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".venv", "venv", "node_modules", "__pycache__", ".mypy_cache", ".pytest_cache":
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path) // #nosec G304,G122 -- walking the user's target directory
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(dir, path)
		snap[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	return snap, err
}

// PyCacheDirs are the __pycache__ directories under dir (outside VCS,
// virtualenv and dependency directories), relative and slash-separated.
func PyCacheDirs(dir string) (map[string]bool, error) {
	found := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		switch d.Name() {
		case ".git", ".venv", "venv", "node_modules":
			return filepath.SkipDir
		case "__pycache__":
			rel, _ := filepath.Rel(dir, path)
			found[filepath.ToSlash(rel)] = true
			return filepath.SkipDir
		}
		return nil
	})
	return found, err
}

// RemoveNewPyCacheDirs removes the __pycache__ directories under dir that
// weren't there before (a PyCacheDirs result), so bytecode a run wrote
// into the user's tree doesn't stay behind. It returns the ones removed.
func RemoveNewPyCacheDirs(dir string, before map[string]bool) ([]string, error) {
	now, err := PyCacheDirs(dir)
	if err != nil {
		return nil, err
	}
	var removed []string
	for rel := range now {
		if before[rel] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			return removed, err
		}
		removed = append(removed, rel)
	}
	sort.Strings(removed)
	return removed, nil
}

// Names are a snapshot's files, sorted.
func Names(snap map[string]string) []string {
	out := make([]string, 0, len(snap))
	for f := range snap {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// ChangedFiles lists the files added, changed or removed between two
// snapshots, sorted.
func ChangedFiles(before, after map[string]string) []string {
	var out []string
	for f, h := range after {
		if before[f] != h {
			out = append(out, f)
		}
	}
	for f := range before {
		if _, ok := after[f]; !ok {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}
