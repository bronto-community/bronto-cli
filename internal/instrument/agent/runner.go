package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	// Smoke is the one shell command the agent may run.
	Smoke string
	// MaxTurns and MaxBudgetUSD cap a run; zero leaves the cap out.
	MaxTurns     int
	MaxBudgetUSD float64
	Model        string
	// Bare skips hooks, plugins, CLAUDE.md discovery and keychain reads
	// (Claude Code then needs ANTHROPIC_API_KEY). Right for CI.
	Bare bool
}

// AllowedTools are the only tools the agent gets: read and search, edit
// and write under the working directory, and the smoke command.
func AllowedTools(smoke string) []string {
	tools := []string{"Read", "Glob", "Grep", "Edit(./**)", "Write(./**)"}
	if smoke != "" {
		tools = append(tools, "Bash("+smoke+")", "Bash("+smoke+":*)")
	}
	return tools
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
	for _, t := range AllowedTools(o.Smoke) {
		args = append(args, "--allowedTools", t)
	}
	args = append(args, "--disallowedTools", "WebFetch", "--disallowedTools", "WebSearch")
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
	Subtype           string        `json:"subtype"` // success, error_max_turns, error_max_budget_usd, ...
	IsError           bool          `json:"is_error"`
	Turns             int           `json:"turns"`
	CostUSD           float64       `json:"cost_usd"`
	InputTokens       int           `json:"input_tokens"`
	OutputTokens      int           `json:"output_tokens"`
	CacheReadTokens   int           `json:"cache_read_tokens"`
	CacheCreateTokens int           `json:"cache_creation_tokens"`
	PermissionDenials int           `json:"permission_denials"`
	Summary           string        `json:"summary"`
	ToolCalls         int           `json:"tool_calls"`
	Wall              time.Duration `json:"wall_ns"`
}

// streamEvent is the subset of Claude Code's stream-json events we read.
type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		Content []struct {
			Type  string          `json:"type"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
	IsError           bool              `json:"is_error"`
	NumTurns          int               `json:"num_turns"`
	TotalCostUSD      float64           `json:"total_cost_usd"`
	Result            string            `json:"result"`
	PermissionDenials []json.RawMessage `json:"permission_denials"`
	Usage             struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// ParseStream reads stream-json events, writes one progress line per tool
// call to progress, and returns the final result.
func ParseStream(r io.Reader, progress io.Writer) (Result, error) {
	var res Result
	found := false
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
					if progress != nil {
						_, _ = fmt.Fprintf(progress, "  agent: %s %s\n", c.Name, toolDetail(c.Input))
					}
				}
			}
		case "result":
			found = true
			res.Subtype, res.IsError, res.Turns, res.CostUSD, res.Summary = ev.Subtype, ev.IsError, ev.NumTurns, ev.TotalCostUSD, ev.Result
			res.InputTokens, res.OutputTokens = ev.Usage.InputTokens, ev.Usage.OutputTokens
			res.CacheReadTokens, res.CacheCreateTokens = ev.Usage.CacheReadInputTokens, ev.Usage.CacheCreationInputTokens
			res.PermissionDenials = len(ev.PermissionDenials)
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	if !found {
		return res, errors.New("the agent ended without a result")
	}
	return res, nil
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
func AgentEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BRONTO_") || strings.HasPrefix(name, "OTEL_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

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
	out, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	res, perr := ParseStream(out, progress)
	werr := cmd.Wait()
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
