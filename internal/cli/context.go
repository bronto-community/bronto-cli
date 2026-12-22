package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/itchyny/gojq"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/config"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/secrets"
	"github.com/bronto-community/bronto-cli/internal/version"
)

// secretLookup resolves a stored API key for a profile. Package-level so
// tests can stub the keychain/fallback-file lookup.
var secretLookup = secrets.Get

// stdoutIsTTY reports whether the process stdout is a terminal.
// Package-level so tests can stub the TTY-dependent output path.
var stdoutIsTTY = func() bool {
	return isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
}

// App bundles everything a command needs. Built once per invocation.
type App struct {
	Config      *config.Config
	Stdout      io.Writer
	Stderr      io.Writer
	HTTPClient  *http.Client
	StdoutIsTTY bool
	OutputFlag  string
	Quiet       bool
	Color       bool

	// FieldFilter is the parsed --fields list (nil unless set). ListFieldsOnly
	// is true when --fields was given the literal value "?": list available
	// field names instead of printing data.
	FieldFilter    []string
	ListFieldsOnly bool
	// JQ is the compiled --jq expression, or nil. Compiled here (before any
	// network call) so a bad expression fails fast as a usage error.
	JQ *gojq.Code
	// JQListHint is set when the --jq expression starts with .[]: list
	// output runs --jq once per item, so the printer hints that the
	// leading .[] is almost certainly a mistake (see output.JQListHint).
	JQListHint bool
	// RawOutput is --raw-output/-r: string --jq results print unquoted.
	RawOutput bool

	// Debug is --debug: API traffic is printed on stderr as it happens.
	Debug bool

	// notes, when set, prints Notef's notices instead: setup's animated
	// renderer, which draws them above its live region.
	notes interface {
		Note(format string, args ...any)
	}

	// SecretLookupErr holds a genuine (non-"not found") error from the
	// keychain/credentials-file lookup — e.g. a corrupt credentials file.
	// NewApp treats this as "no stored key" (never fails the command over
	// it) and warns once on stderr, but callers such as 'auth status' that
	// need to surface the underlying problem instead of reporting a plain
	// "no key" can check this field.
	SecretLookupErr error

	// Session is the profile's browser-login session, already refreshed,
	// when that is the credential in use. Requests then carry its ID token
	// instead of an API key.
	Session *secrets.Session

	// DryRun makes doJSONRequest print mutating calls as a plan instead of
	// executing them (reads still run, so dataset-name resolution works).
	DryRun bool
}

// NewApp builds the App for a command, failing on invalid configuration.
func NewApp(cmd *cobra.Command) (*App, error) { return newApp(cmd, appOptions{}) }

// appOptions tunes newApp for the few commands that must run on a broken
// configuration.
type appOptions struct {
	// noCredentials is for local config commands: never look up or refresh a session.
	noCredentials bool
	// lenientConfig ignores invalid region/timeout/max_retries/output
	// values (falling back to defaults) instead of failing. `bronto config`
	// uses it: it is how a user inspects and repairs those values, so it
	// must not be locked out by them.
	lenientConfig bool
	// allowNewProfile accepts a profile that has neither a stored key nor
	// a config section yet: auth login and config set create one, config
	// list/get only inspect, and auth logout is idempotent.
	allowNewProfile bool
	// offline is for a command run that makes no API request (search
	// --local): a stored browser session is neither refreshed nor
	// required, so the command works with no network and a session that
	// has expired.
	offline bool
	// tolerateSessionErr keeps a failed session load or refresh from
	// failing newApp: the error lands in App.SecretLookupErr instead.
	// `auth status` uses it so it can report the expired session as its
	// row rather than exit before printing one.
	tolerateSessionErr bool
}

func newApp(cmd *cobra.Command, opts appOptions) (*App, error) {
	flags := map[string]string{}
	for _, name := range []string{"api-key", "profile", "region", "base-url", "output", "timeout", "max-retries"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			key := map[string]string{
				"api-key": "api_key", "base-url": "base_url",
				"profile": "profile", "region": "region", "output": "output",
				"timeout": "timeout", "max-retries": "max_retries",
			}[name]
			flags[key] = f.Value.String()
		}
	}
	cfg, err := config.Load(config.LoadOptions{Flags: flags, Lenient: opts.lenientConfig})
	if err != nil {
		return nil, err
	}
	quiet, _ := cmd.Flags().GetBool("quiet")
	var secretLookupErr error
	var session *secrets.Session
	var pendingSession string
	var pendingFallback, havePending bool
	if !opts.noCredentials && cfg.APIKey() == "" {
		switch key, fb, err := secretLookup(profileOrDefault(cfg.Profile())); {
		case err == nil && secrets.IsSession(key) && opts.offline:
			// Leave the session unloaded: refreshing it would be a network
			// call this run doesn't need.
		case err == nil && secrets.IsSession(key):
			// Loaded (and possibly refreshed over the network) further
			// down, after the flag checks: a usage error must win over
			// an expired session.
			pendingSession, pendingFallback, havePending = key, fb, true
		case err == nil:
			cfg.Inject("api_key", key, config.SourceKeychain)
			if fb && !quiet {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
					"Warning: OS keychain unavailable — using the credentials file fallback.")
			}
		case errors.Is(err, secrets.ErrNotFound):
			// Nothing stored under this profile. That's fine for the
			// default profile, but a named profile with no key and no
			// config section is almost always a typo (--profile p2x), and
			// running on would silently use the default region instead.
			if v, ok := cfg.Get("profile"); ok && v.Val != "default" && !opts.allowNewProfile &&
				!cfg.ProfileConfigured() {
				return nil, clierr.New("profile_not_found", fmt.Sprintf("no profile named %q", v.Val)).
					WithHint(fmt.Sprintf("Run 'bronto auth login --profile %s' to create it, or check the spelling.", v.Val))
			}
		default:
			// A genuine lookup error (e.g. a corrupt credentials file):
			// treat it as "no stored key" so the command still runs (an
			// env/flag key, or no key at all, still works), but don't let
			// it pass silently — warn once, and expose it on App for
			// callers like 'auth status' that want to surface it.
			secretLookupErr = err
			if !quiet {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"Warning: could not read stored credentials: %v\n", err)
			}
		}
	}
	noColor, _ := cmd.Flags().GetBool("no-color")
	outFlag := ""
	if v, ok := cfg.Get("output"); ok {
		outFlag = v.Val
		if _, ferr := output.ParseFormat(outFlag); ferr != nil && opts.lenientConfig {
			outFlag = ""
		}
	}
	var fieldFilter []string
	listFieldsOnly := false
	if f := cmd.Flags().Lookup("fields"); f != nil && f.Changed {
		// -o raw ignores --fields entirely (its whole point is to print the
		// @raw value / whole row verbatim), so silently accepting the
		// combination would just mean --fields is quietly a no-op. Mirror
		// the --jq check below and reject it up front instead.
		if outFlag == string(output.FormatRaw) {
			return nil, clierr.New("usage_invalid_flags",
				"--fields is not supported with -o raw").
				WithHint("Pass -o json, jsonl, csv, or table alongside --fields, or drop --fields.")
		}
		vals, _ := cmd.Flags().GetStringSlice("fields")
		if len(vals) == 1 && vals[0] == "?" {
			listFieldsOnly = true
		} else {
			fieldFilter = vals
		}
	}
	ttyNow := stdoutIsTTY()
	var jqCode *gojq.Code
	var jqListHint bool
	if f := cmd.Flags().Lookup("jq"); f != nil && f.Changed && f.Value.String() != "" {
		// Reject a --jq/-o mismatch up front — before compiling the
		// expression or running any command (a mutation must never execute
		// only to have its response dropped by a late format check). --jq
		// needs json/jsonl. With an explicit -o, check it. With no -o, the
		// only incompatible default is a TTY, which DetectFormat resolves to
		// table for every command; piped defaults (json non-streaming /
		// jsonl streaming) are both fine.
		incompatible := false
		if outFlag != "" {
			if of, ferr := output.ParseFormat(outFlag); ferr == nil &&
				of != output.FormatJSON && of != output.FormatJSONL {
				incompatible = true
			}
		} else if ttyNow {
			incompatible = true
		}
		if incompatible {
			return nil, clierr.New("usage_invalid_flags",
				"--jq requires -o json or jsonl").
				WithHint("Pass -o json or -o jsonl alongside --jq.")
		}
		code, err := output.CompileJQ(f.Value.String())
		if err != nil {
			return nil, err
		}
		jqCode = code
		jqListHint = strings.HasPrefix(strings.TrimSpace(f.Value.String()), ".[]")
	}
	rawOutput, _ := cmd.Flags().GetBool("raw-output")
	if rawOutput && jqCode == nil {
		// -r only changes how --jq results print; accepting it alone would
		// make it a silent no-op (same reasoning as --fields with -o raw).
		return nil, clierr.New("usage_invalid_flags", "--raw-output requires --jq").
			WithHint("Example: bronto monitors get <id> --jq .id -r")
	}
	// Session warnings go to stderr; once setup's animated renderer is
	// attached to the App they go through it, above its live region.
	var appRef *App
	lateWarn := &noticeWriter{w: cmd.ErrOrStderr(), app: &appRef}
	if havePending {
		s, serr := loadSession(cmd.Context(), profileOrDefault(cfg.Profile()), pendingSession, lateWarn)
		switch {
		case serr == nil:
			session = s
		case opts.allowNewProfile || opts.lenientConfig || opts.tolerateSessionErr:
			// login, logout and config must still run on an expired
			// or unreadable session: they are how it gets replaced.
			secretLookupErr = serr
		default:
			return nil, serr
		}
		if pendingFallback && !quiet {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
				"Warning: OS keychain unavailable — using the credentials file fallback.")
		}
	}
	// CRITICAL: httpClient captures cfg.APIKey() at construction time, so the
	// keychain injection above MUST happen before this line.
	httpClient := api.NewHTTPClient(cfg.APIKey(), version.Version)
	if tr, ok := httpClient.Transport.(*api.Transport); ok && session != nil {
		tr.BearerSource = &sessionTokens{profile: profileOrDefault(cfg.Profile()), warn: lateWarn, s: session}
	}
	debugOn, _ := cmd.Flags().GetBool("debug")
	if debugOn {
		if tr, ok := httpClient.Transport.(*api.Transport); ok {
			tr.Base = &api.DebugTransport{Base: tr.Base, W: cmd.ErrOrStderr()}
		}
	}
	if v, ok := cfg.Get("timeout"); ok {
		secs, err := config.ParseTimeout(v)
		switch {
		case err == nil:
			httpClient.Timeout = time.Duration(secs) * time.Second
		case !opts.lenientConfig:
			return nil, err
		}
	}
	if v, ok := cfg.Get("max_retries"); ok {
		n, err := config.ParseMaxRetries(v)
		switch {
		case err == nil:
			if tr, ok := httpClient.Transport.(*api.Transport); ok {
				tr.MaxRetries = n
			}
		case !opts.lenientConfig:
			return nil, err
		}
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	app := &App{
		DryRun:          dryRun,
		Config:          cfg,
		Stdout:          cmd.OutOrStdout(),
		Stderr:          cmd.ErrOrStderr(),
		HTTPClient:      httpClient,
		StdoutIsTTY:     ttyNow,
		OutputFlag:      outFlag,
		Quiet:           quiet,
		FieldFilter:     fieldFilter,
		ListFieldsOnly:  listFieldsOnly,
		JQ:              jqCode,
		JQListHint:      jqListHint,
		RawOutput:       rawOutput,
		SecretLookupErr: secretLookupErr,
		Session:         session,
		Color:           output.ColorEnabled(noColor, ttyNow, os.Getenv),
		Debug:           debugOn,
	}
	appRef = app
	// A .bronto.toml can pick the profile, which brings that profile's key
	// and base_url along (possibly production). Say so every time, so a
	// command never runs against another account unnoticed.
	if v, ok := cfg.Get("profile"); ok && v.Source == config.SourceProject {
		app.Notef("Using profile %q from %s.\n", v.Val, cfg.ProjectFile())
	}
	return app, nil
}

// HasCredential reports whether requests will be authenticated, with an
// API key or a browser-login session.
func (a *App) HasCredential() bool { return a.Config.APIKey() != "" || a.Session != nil }

// Notef prints a non-data confirmation ("Deleted widget x.") to stderr
// unless --quiet is set. Dry-run plans and errors are not notices: they
// describe the result, so they stay unconditional.
func (a *App) Notef(format string, args ...any) {
	if a.Quiet {
		return
	}
	if a.notes != nil {
		a.notes.Note(format, args...)
		return
	}
	_, _ = fmt.Fprintf(a.Stderr, format, args...)
}

// DetectFormat resolves the effective output format for this invocation.
// Commands that need to branch on the format themselves (tail, traces
// show/shape) call this instead of output.DetectFormat directly, then hand
// the result to PrinterFor — keeping format detection defined in one place.
func (a *App) DetectFormat(streaming bool) (output.Format, error) {
	return output.DetectFormat(a.OutputFlag, a.StdoutIsTTY, streaming)
}

// PrinterFor returns a printer for an already-detected format with the
// session's --fields/--jq/--fields=? tools applied. This is the required
// path for commands that branch on the format themselves instead of going
// straight through Printer: calling output.NewPrinter directly bypasses
// --fields and --jq silently.
func (a *App) PrinterFor(format output.Format) (*output.Printer, error) {
	if a.JQ != nil && format != output.FormatJSON && format != output.FormatJSONL {
		return nil, clierr.New("usage_invalid_flags", "--jq requires -o json or jsonl").
			WithHint("Pass -o json or -o jsonl alongside --jq.")
	}
	p := output.NewPrinter(a.Stdout, format)
	if !a.Quiet {
		p.SetNoticeWriter(a.Stderr)
	}
	if a.Color {
		p.SetCellColorizer(levelCellColor)
	}
	if a.ListFieldsOnly {
		p.SetListFields(true)
	} else if len(a.FieldFilter) > 0 {
		p.SetFieldFilter(a.FieldFilter)
	}
	if a.JQ != nil {
		p.SetJQ(a.JQ)
		p.SetJQListHint(a.JQListHint)
		p.SetRawOutput(a.RawOutput)
	}
	return p, nil
}

func (a *App) Printer(streaming bool) (*output.Printer, error) {
	f, err := a.DetectFormat(streaming)
	if err != nil {
		return nil, err
	}
	return a.PrinterFor(f)
}

// levelCellColor colors severity cells in tables (search @status, event
// level fields) using the shared levelColor palette. Other columns are
// untouched.
func levelCellColor(column, value string) string {
	switch column {
	case "@status", "level", "message_kvs.level", "severity":
		return levelColor(value)
	}
	return ""
}

// noticeWriter is a stderr writer for warnings raised while the App is
// still being built: when the finished App has a notes sink (setup's
// animated renderer), they go through it instead.
type noticeWriter struct {
	w   io.Writer
	app **App
}

func (n *noticeWriter) Write(p []byte) (int, error) {
	if a := *n.app; a != nil && a.notes != nil {
		a.notes.Note("%s", p)
		return len(p), nil
	}
	return n.w.Write(p)
}
