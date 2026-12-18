package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

func TestTailNoFollowSinglePollDedupSorted(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"events":[
			{"@sequence":2,"@raw":"second","@time":"t2"},
			{"@sequence":1,"@raw":"first","@time":"t1"},
			{"@sequence":1,"@raw":"first","@time":"t1"}
		]}`))
	}))
	defer srv.Close()

	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "--no-follow", "-d", "11111111-1111-1111-1111-111111111111",
		"--base-url", srv.URL, "--api-key", "k"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("polls = %d, want 1", calls.Load())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 deduped lines, got %q", out.String())
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first["@raw"] != "first" {
		t.Fatalf("ordering wrong: %q", lines[0])
	}
}

func TestTailIncludeExcludeFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"events":[
			{"@sequence":1,"@raw":"error in api"},
			{"@sequence":2,"@raw":"error in healthz"},
			{"@sequence":3,"@raw":"all good"}
		]}`))
	}))
	defer srv.Close()
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "--no-follow", "--include", "error", "--exclude", "healthz",
		"-d", "11111111-1111-1111-1111-111111111111", "--base-url", srv.URL, "--api-key", "k"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); strings.Count(got, "\n") != 0 || !strings.Contains(got, "error in api") {
		t.Fatalf("filtered output = %q", got)
	}
}

func TestTailInvalidRegexIsUsageError(t *testing.T) {
	// A dataset id, not a name: a name is resolved through the API, and
	// with no --base-url that would call the real api.eu.bronto.io.
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "--no-follow", "--include", "([", "-d", "11111111-1111-1111-1111-111111111111", "--api-key", "k"})
	if err := root.Execute(); err == nil {
		t.Fatal("invalid regex must error")
	}
}

// TestTailFollowStopsOnContextCancel pins the interrupt contract: tail
// stops promptly and returns the cancellation error, which main maps to
// exit 130 without an error message.
func TestTailFollowStopsOnContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"events":[]}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "-d", "11111111-1111-1111-1111-111111111111",
		"--interval", "1s", "--base-url", srv.URL, "--api-key", "k"})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled tail must return context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tail did not stop on context cancellation")
	}
}

// TestTailAppliesJQFilter pins: tail builds its printer through
// App.PrinterFor (not output.NewPrinter directly), so --jq is honored
// instead of silently ignored — output lines are the jq results, not the
// full event objects.
func TestTailAppliesJQFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"events":[
			{"@sequence":1,"@raw":"first","@time":"t1"},
			{"@sequence":2,"@raw":"second","@time":"t2"}
		]}`))
	}))
	defer srv.Close()

	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "--no-follow", "--jq", `."@raw"`,
		"-d", "11111111-1111-1111-1111-111111111111", "--base-url", srv.URL, "--api-key", "k"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %q", out.String())
	}
	for i, want := range []string{`"first"`, `"second"`} {
		if lines[i] != want {
			t.Fatalf("line %d = %q, want %q (jq filter must apply, not the full row)", i, lines[i], want)
		}
	}
}

// originColorCode derives the expected ANSI color for an origin by calling
// the SAME production colorIndex the renderer uses — not a re-implementation
// (which previously hid a 32-bit index-overflow divergence).
func originColorCode(origin string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(origin))
	return originColors[colorIndex(h.Sum32())]
}

func TestRenderTailLine(t *testing.T) {
	matching := []*regexp.Regexp{regexp.MustCompile(`err\w*`)}
	nonMatching := []*regexp.Regexp{regexp.MustCompile(`nope`)}

	cases := []struct {
		name       string
		color      bool
		origin     string
		highlights []*regexp.Regexp
		want       string
	}{
		{
			name: "no color, no origin",
			want: "t1 an error",
		},
		{
			name:   "no color, with origin",
			origin: "svc-a",
			want:   "t1 svc-a an error",
		},
		{
			name:       "no color, highlight is irrelevant when color is off",
			highlights: matching,
			want:       "t1 an error",
		},
		{
			name:  "color, no origin, no highlight match",
			color: true,
			want:  "\x1b[2mt1\x1b[0m an error",
		},
		{
			name:       "color, no origin, highlight matches",
			color:      true,
			highlights: matching,
			want:       "\x1b[2mt1\x1b[0m an \x1b[1;33merror\x1b[0m",
		},
		{
			name:       "color, no origin, highlight does not match",
			color:      true,
			highlights: nonMatching,
			want:       "\x1b[2mt1\x1b[0m an error",
		},
		{
			name:   "color, with origin, no highlight",
			color:  true,
			origin: "svc-a",
			want:   "\x1b[2mt1\x1b[0m \x1b[" + originColorCode("svc-a") + "msvc-a\x1b[0m an error",
		},
		{
			name:       "color, with origin, highlight matches",
			color:      true,
			origin:     "svc-b",
			highlights: matching,
			want: "\x1b[2mt1\x1b[0m \x1b[" + originColorCode("svc-b") +
				"msvc-b\x1b[0m an \x1b[1;33merror\x1b[0m",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := map[string]any{"@time": "t1"}
			if c.origin != "" {
				ev["@origin"] = c.origin
			}
			got := renderTailLine(ev, "an error", c.highlights, c.color, nil)
			if got != c.want {
				t.Fatalf("renderTailLine = %q, want %q", got, c.want)
			}
		})
	}
}

// TestRenderTailLineOriginAbsentVsNil pins: a present-but-nil @origin is
// treated the same as an absent one (no origin segment rendered).
func TestRenderTailLineOriginAbsentVsNil(t *testing.T) {
	got := renderTailLine(map[string]any{"@time": "t1", "@origin": nil}, "raw", nil, false, nil)
	if got != "t1 raw" {
		t.Fatalf("nil @origin should be treated as absent, got %q", got)
	}
}

func TestTailRejectsNonStreamingFormats(t *testing.T) {
	for _, f := range []string{"json", "csv"} {
		root := NewRootCmd()
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs([]string{"tail", "--no-follow", "-o", f,
			"-d", "11111111-1111-1111-1111-111111111111", "--api-key", "k"})
		err := root.Execute()
		if err == nil || clierr.ExitCode(err) != 2 {
			t.Fatalf("-o %s: want usage exit 2, got %v (%d)", f, err, clierr.ExitCode(err))
		}
	}
}

func TestBuildFilterFieldForm(t *testing.T) {
	f, err := buildFilter([]string{"gateway~stripe", "plain.*regex"}, []string{"path~health"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.IncludeFields) != 1 || f.IncludeFields[0].Field != "gateway" {
		t.Fatalf("include fields = %+v", f.IncludeFields)
	}
	if len(f.Include) != 1 {
		t.Fatalf("plain includes = %d, want the non-field pattern kept as line regex", len(f.Include))
	}
	if len(f.ExcludeFields) != 1 || f.ExcludeFields[0].Field != "path" {
		t.Fatalf("exclude fields = %+v", f.ExcludeFields)
	}
	if _, err := buildFilter([]string{"gateway~["}, nil); err == nil {
		t.Fatal("invalid field regex must error")
	}
}

func TestRenderTailLineLevelColorAndFields(t *testing.T) {
	ev := map[string]any{"@time": "t1", "@status": "error", "@raw": "boom", "gateway": "stripe"}
	line := renderTailLine(ev, "boom", nil, true, nil)
	if !strings.Contains(line, "\x1b[1;31mERROR\x1b[0m") {
		t.Fatalf("error level must render red: %q", line)
	}
	plain := renderTailLine(ev, "boom", nil, false, nil)
	if plain != "t1 error boom" {
		t.Fatalf("plain line = %q", plain)
	}

	// --fields projection: exactly the requested values, missing as "-"
	got := renderTailLine(ev, "boom", nil, false, []string{"@time", "gateway", "nope"})
	if got != "t1  stripe  -" {
		t.Fatalf("fields line = %q", got)
	}
	colored := renderTailLine(ev, "boom", nil, true, []string{"gateway"})
	if !strings.Contains(colored, "\x1b[1;31m") {
		t.Fatalf("fields line must carry the level color: %q", colored)
	}
}

func TestLevelCellColor(t *testing.T) {
	if levelCellColor("@status", "error") == "" || levelCellColor("level", "warn") == "" {
		t.Fatal("severity columns must color")
	}
	if levelCellColor("name", "error") != "" {
		t.Fatal("non-severity columns must not color")
	}
}

// TestTailFieldsProjectsInTableMode pins that tail --fields renders a
// klp-style projection of just those fields in table mode (the feature #41
// added — renderTailLine has explicit projection support). PR #66 wrongly
// rejected this as a silent no-op; the no-op it targeted was already fixed
// by #41, so the rejection only broke a working feature. This guards
// against regressing it again.
func TestTailFieldsProjectsInTableMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"events":[{"@time":"t1","@origin":"svc-a","@raw":"boom"}]}`))
	}))
	defer srv.Close()
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"tail", "--no-follow", "-o", "table", "--fields", "@time,@origin",
		"-d", "11111111-1111-1111-1111-111111111111", "--base-url", srv.URL, "--api-key", "k"})
	if err := root.Execute(); err != nil {
		t.Fatalf("tail --fields in table mode must project, not error: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "t1  svc-a" {
		t.Fatalf("projection = %q, want %q", got, "t1  svc-a")
	}
}

// TestTailFieldsListRejectedInTableMode covers --fields=? in table mode:
// the table renderer can't enumerate available fields, so only the "?"
// form needs a machine format (projection with real field names works).
func TestTailFieldsListRejectedInTableMode(t *testing.T) {
	_, _, err := runResource(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("server must not be contacted: --fields=? must be rejected before polling")
	}, "", "tail", "--no-follow", "-o", "table", "--fields", "?",
		"-d", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	if err == nil || clierr.ExitCode(err) != 2 {
		t.Fatalf("want usage error exit 2, got %v", err)
	}
}

// TestColorIndexInRangeForHighBitHashes exercises the shared production
// color-index function directly. The origin color pick was
// int(h.Sum32())%len(originColors): on 32-bit builds int(uint32) is
// negative for hashes >= 2^31, and a negative modulo panics with an
// out-of-range index. colorIndex must use unsigned math so every hash maps
// in range. Previously the test helper re-implemented this (correctly,
// unsigned) instead of calling production, hiding the divergence.
func TestColorIndexInRangeForHighBitHashes(t *testing.T) {
	for _, sum := range []uint32{0, 1, 0x7fffffff, 0x80000000, 0xdeadbeef, 0xffffffff} {
		i := colorIndex(sum)
		if i < 0 || i >= len(originColors) {
			t.Errorf("colorIndex(%#x) = %d, out of range [0,%d)", sum, i, len(originColors))
		}
	}
}

func TestTailRejectsBadLimitAndWindow(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"-n", "0"}, "usage_invalid_limit"},
		{[]string{"-n", "-1"}, "usage_invalid_limit"},
		{[]string{"-n", "20000"}, "usage_invalid_limit"},
		{[]string{"--window", "1x"}, "usage_invalid_window"},
		{[]string{"--window", "1h30m"}, "usage_invalid_window"},
		{[]string{"--window", "0s"}, "usage_invalid_window"},
		{[]string{"--window", "00m"}, "usage_invalid_window"},
	} {
		root := NewRootCmd()
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		// An unreachable base URL: validation must fail before any request.
		root.SetArgs(append([]string{"tail", "--no-follow", "-d", "11111111-1111-1111-1111-111111111111",
			"--api-key", "k", "--base-url", "http://127.0.0.1:0"}, tc.args...))
		err := root.Execute()
		var ce *clierr.Error
		if !errors.As(err, &ce) || ce.Code != tc.code {
			t.Fatalf("%v: want %s, got %v", tc.args, tc.code, err)
		}
		if strings.Contains(ce.Message, "--since") || strings.Contains(ce.Hint, "1h30m") {
			t.Fatalf("%v: error must not point at --since or compound durations: %q / %q", tc.args, ce.Message, ce.Hint)
		}
	}
}

func TestTailWindowSpec(t *testing.T) {
	spec, err := tailWindowSpec("5m")
	if err != nil || spec.TimeRange != "Last 5 minutes" {
		t.Fatalf("spec = %+v, err = %v", spec, err)
	}
}

// TestTailNoFollowNoBannerAndLimitWarning pins two stderr behaviors: a
// one-shot --no-follow run doesn't announce "Ctrl-C to stop", and a poll
// that returns exactly --limit events warns that some were not shown.
func TestTailNoFollowNoBannerAndLimitWarning(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"events":[
			{"@sequence":1,"@raw":"a","@time":"t1"},
			{"@sequence":2,"@raw":"b","@time":"t2"}
		]}`))
	}))
	defer srv.Close()

	run := func(limit string) string {
		root := NewRootCmd()
		var errb bytes.Buffer
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&errb)
		root.SetArgs([]string{"tail", "--no-follow", "-n", limit, "-d", "11111111-1111-1111-1111-111111111111",
			"--base-url", srv.URL, "--api-key", "k"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return errb.String()
	}
	stderr := run("2")
	if strings.Contains(stderr, "Ctrl-C") {
		t.Fatalf("--no-follow must not print the follow banner: %q", stderr)
	}
	if !strings.Contains(stderr, "Warning: a poll returned 2 events") {
		t.Fatalf("full poll must warn: %q", stderr)
	}
	if !strings.Contains(string(body), `"limit":2`) {
		t.Fatalf("request body = %s", body)
	}
	if stderr := run("3"); strings.Contains(stderr, "Warning") {
		t.Fatalf("a poll under the limit must not warn: %q", stderr)
	}
}

func TestRenderTailLineEscapesControls(t *testing.T) {
	ev := map[string]any{"@time": "t\x1b[2J", "@status": "error\r", "@origin": "o\x1b]8;;http://x\a"}
	for _, color := range []bool{false, true} {
		got := renderTailLine(ev, "msg\x1b]0;PWNED\a\nnext", nil, color, nil)
		// Only our own SGR color codes may remain.
		plain := regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(got, "")
		if strings.ContainsAny(plain, "\x1b\a\r") || !strings.Contains(got, "\nnext") {
			t.Fatalf("color=%v: %q", color, got)
		}
	}
	if got := renderTailLine(map[string]any{"f": "a\x1bb"}, "", nil, false, []string{"f"}); got != `a\x1bb` {
		t.Fatalf("--fields: %q", got)
	}
}
