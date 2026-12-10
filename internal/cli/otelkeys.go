package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
	"github.com/spf13/cobra"
)

const otelKeyTTL = 2592000 // 30 days

// The telemetry key is kept like the CLI's own credential: in the OS
// keychain, or the owner-only credentials file where there is none. The agent
// reads it through its headers helper (Claude Code's otelHeadersHelper,
// Codex's [otel].headers_helper), which runs "bronto setup headers <agent>".
// An agent started with CLAUDE_CONFIG_DIR or CODEX_HOME gets its own entry: it
// runs the helper with that variable set, so the helper finds the same one.
func otelKeyAccount(agent string) string {
	if dir := agentHomeOverride(agent); agent != "cursor" && dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		return "otel:" + agent + ":" + filepath.Clean(dir)
	}
	return "otel:" + agent
}

// otelKeychain reports whether the key can go in the OS keychain here. It
// can't in an agent's sandbox: the key then goes in the credentials file,
// and the helper is told to read it there and nowhere else, so it never
// picks up an older key from the keychain instead.
var otelKeychain = secrets.KeychainAvailable

var otelKeyStore = func(agent, key string) (fallback bool, err error) {
	file := !otelKeychain()
	return file, secrets.StoreIn(otelKeyAccount(agent), key, file)
}
var otelKeyLoad = func(agent string) (string, error) {
	key, _, err := secrets.Get(otelKeyAccount(agent))
	return key, err
}
var otelKeyLoadFile = func(agent string) (string, error) { return secrets.GetFile(otelKeyAccount(agent)) }
var otelKeyDelete = func(agent string) error { return secrets.Delete(otelKeyAccount(agent)) }

// brontoExecutable is the running binary. The helper runs it by absolute
// path: an agent started from the Dock or Start menu has a minimal PATH.
var brontoExecutable = os.Executable

func headersHelperArgs(agent string) string { return " setup headers " + agent }

// configDirFlag tells the helper where the credentials file is when setup ran
// with BRONTO_CONFIG_DIR: the agent that runs the helper doesn't inherit it.
const configDirFlag = " --config-dir "

// keyStoreFileFlag tells the helper the key is in the credentials file.
const keyStoreFileFlag = " --key-store file"

// helperGOOS is the platform whose shell runs the helper; a var for tests.
var helperGOOS = runtime.GOOS

// quoteHelperWord quotes one word of the helper command for the shell the
// agent runs it with: always, so no character in a path is read as syntax.
func quoteHelperWord(s, what string) (string, error) {
	if helperGOOS == "windows" {
		// cmd.exe drops ^ and expands %NAME% even inside double quotes.
		if strings.ContainsAny(s, "^%\"") {
			return "", clierr.New("config_io_error", "the "+what+" path contains ^, % or \", which the Windows headers helper cannot use safely").
				WithHint("Move it to a path without these characters and rerun setup.")
		}
		return `"` + s + `"`, nil
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'", nil
}

func headersHelperCommand(agent string) (string, error) {
	exe, err := brontoExecutable()
	if err != nil {
		return "", clierr.New("config_io_error", "could not find the bronto executable for the headers helper: "+err.Error())
	}
	cmd, err := quoteHelperWord(exe, "bronto executable")
	if err != nil {
		return "", err
	}
	cmd += headersHelperArgs(agent)
	if !otelKeychain() {
		cmd += keyStoreFileFlag
	}
	if dir := os.Getenv("BRONTO_CONFIG_DIR"); dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		q, err := quoteHelperWord(dir, "BRONTO_CONFIG_DIR")
		if err != nil {
			return "", err
		}
		cmd += configDirFlag + q
	}
	return cmd, nil
}

func isOurHeadersHelper(s, agent string) bool {
	s = strings.TrimSpace(s)
	if before, _, ok := strings.Cut(s, configDirFlag); ok {
		s = before
	}
	return strings.HasSuffix(strings.TrimSuffix(s, keyStoreFileFlag), headersHelperArgs(agent))
}

// helperKey is the key our headers helper s gives the agent: from the
// credentials file when it has --key-store file, as the helper reads it, so
// an older key in the keychain isn't taken for it.
func helperKey(s, agent string) string {
	s = strings.TrimSpace(s)
	if before, _, ok := strings.Cut(s, configDirFlag); ok {
		s = before
	}
	load := otelKeyLoad
	if strings.HasSuffix(s, keyStoreFileFlag) {
		load = otelKeyLoadFile
	}
	key, _ := load(agent)
	return key
}

// codexHeadersHelperSince is the first Codex with [otel].headers_helper.
var codexHeadersHelperSince = [3]int{0, 170, 0}

// codexHasHeadersHelper reports whether the installed Codex can read its key
// through [otel].headers_helper. Unknown (no Codex on PATH, Windows, an
// unreadable version) means no: the key then goes in config.toml.
var codexHasHeadersHelper = func() bool {
	if !runAgentCLIs {
		return false
	}
	path, err := agentLookPath("codex")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output() // #nosec G204 -- the user's own codex binary
	if err != nil {
		return false
	}
	v, ok := parseVersion(string(out))
	return ok && !versionLess(v, codexHeadersHelperSince)
}

// parseVersion finds the first x.y.z in s, e.g. in "codex-cli 0.173.0".
func parseVersion(s string) ([3]int, bool) {
	for _, field := range strings.Fields(s) {
		parts := strings.SplitN(strings.TrimPrefix(field, "v"), ".", 3)
		if len(parts) != 3 {
			continue
		}
		var v [3]int
		ok := true
		for i, p := range parts {
			p, _, _ = strings.Cut(p, "-") // 0.170.0-alpha.1
			n, err := strconv.Atoi(p)
			if err != nil {
				ok = false
				break
			}
			v[i] = n
		}
		if ok {
			return v, true
		}
	}
	return [3]int{}, false
}

func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// newSetupHeadersCmd prints an agent's export headers for its headers helper.
func newSetupHeadersCmd() *cobra.Command {
	var configDir, keyStore string
	cmd := &cobra.Command{
		Use:    "headers <agent>",
		Short:  "Print an agent's telemetry headers from the OS keychain (run by the agent's headers helper)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if configDir != "" {
				// The credentials file setup used; the keychain doesn't need it.
				if err := os.Setenv("BRONTO_CONFIG_DIR", configDir); err != nil {
					return err
				}
			}
			// A trial that has ended: put the earlier settings back and send
			// nothing more, even if putting them back fails. Trial state that
			// can't be read fails closed: no key without knowing a trial hasn't
			// ended.
			s, ok, err := activeTrial(args[0])
			if err != nil {
				return err
			}
			if ok && !timeNow().Before(s.ends()) {
				msg, err := endTrial(args[0])
				if err != nil {
					msg = "The Bronto trial for " + args[0] + " has ended, but its earlier settings couldn't be put back (" + err.Error() + "): run bronto setup remove " + args[0]
				}
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), msg)
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "{}")
				return err
			}
			var key string
			switch keyStore {
			case "":
				key, err = otelKeyLoad(args[0])
			case "file":
				key, err = otelKeyLoadFile(args[0])
			default:
				return clierr.New("usage_invalid_flag", "--key-store must be file")
			}
			if err != nil || key == "" {
				return clierr.New("auth_key_unavailable", "no stored telemetry key for "+args[0]).WithHint("Run: bronto setup " + args[0])
			}
			b, _ := json.Marshal(map[string]string{"x-bronto-api-key": key, "x-bronto-collection": args[0]}) // #nosec G117 -- printed for the agent only
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return err
		},
	}
	cmd.Flags().StringVar(&configDir, "config-dir", "", "the directory setup stored the key's fallback credentials file under (BRONTO_CONFIG_DIR)")
	cmd.Flags().StringVar(&keyStore, "key-store", "", "file: the key is in the credentials file, not the OS keychain")
	return cmd
}

type otelKeyPlan struct {
	Name, Role, Secret, Note string
	Expiry                   int64
	Create                   bool
	TTL                      int64 // seconds; 0 is otelKeyTTL
}

// withTrial makes a key that is still to be created last as long as a trial,
// at least an hour: the helper stops handing it out when the trial ends.
func (p otelKeyPlan) withTrial(d time.Duration) otelKeyPlan {
	if !p.Create || d == 0 {
		return p
	}
	d = max(d, minTrialKeyTTL)
	p.TTL = int64(d / time.Second)
	p.Expiry = timeNow().Add(d).Unix()
	return p
}

// resolveOTelKey only reads. A listed key is not a recoverable secret: it is
// reused only when local (the key already in the agent's settings) matches it.
func resolveOTelKey(ctx context.Context, app *App, agent, host, local string) (otelKeyPlan, error) {
	p := otelKeyPlan{Name: "bronto-otel-" + agent + "-" + host, Create: true, Expiry: timeNow().Add(otelKeyTTL * time.Second).Unix()}
	roles, err := doJSONRequest(ctx, app, http.MethodGet, "/roles", nil)
	if err != nil {
		return p, err
	}
	for _, r := range rowsFromPayload(roles, "roles") {
		id, _ := r["role_id"].(string)
		name, _ := r["display_name"].(string)
		kind, _ := r["role_type"].(string)
		if id == "IngestionApi" || (strings.EqualFold(strings.ReplaceAll(name, " ", ""), "IngestionApi") && kind == "API") {
			if p.Role != "" && p.Role != id {
				return p, clierr.New("auth_insufficient_role", "more than one ingestion role matched")
			}
			p.Role = id
		}
	}
	if p.Role == "" {
		return p, clierr.New("auth_insufficient_role", "could not find the IngestionApi role in GET /roles")
	}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, "/api-keys", nil)
	if err != nil {
		return p, err
	}
	// Refuse an unrecognised response instead of assuming there are no keys.
	var keys []any
	switch v := payload.(type) {
	case []any:
		keys = v
	case map[string]any:
		var ok bool
		if keys, ok = v["api_keys"].([]any); !ok {
			return p, clierr.New("auth_key_unavailable", "API key list has an unexpected shape")
		}
	default:
		return p, clierr.New("auth_key_unavailable", "API key list has an unexpected shape")
	}
	baseName := p.Name
	used := map[string]bool{}
	for _, v := range keys {
		row, _ := v.(map[string]any)
		name, _ := row["name"].(string)
		used[name] = true
	}
	for _, v := range keys {
		row, _ := v.(map[string]any)
		name, _ := row["name"].(string)
		if name != baseName && !strings.HasPrefix(name, baseName+"-replacement-") {
			continue
		}
		exp := epochSeconds(jsonInt(row["expires_at"]))
		if exp > 0 && exp <= timeNow().Unix() {
			continue
		}
		rolesOK := false
		if a, ok := row["roles"].([]any); ok && len(a) == 1 {
			rolesOK = a[0] == p.Role
		}
		if !rolesOK || exp == 0 {
			return p, clierr.New("auth_key_unavailable", "the existing key "+name+" is not a finite-lived ingestion-only key; review it in Bronto")
		}
		prefix, _ := row["api_key"].(string)
		id, _ := row["id"].(string)
		if local != "" && ((len(prefix) >= 8 && strings.HasPrefix(local, prefix)) || (id != "" && strings.HasPrefix(local, id+"."))) {
			p.Name, p.Create, p.Secret, p.Expiry = name, false, local, exp
			return p, nil
		}
		p.Note = "the existing key isn't in this machine's settings, so a replacement is created and the old key left to expire"
		for i := 1; ; i++ {
			if candidate := fmt.Sprintf("%s-replacement-%d", baseName, i); !used[candidate] {
				p.Name = candidate
				break
			}
		}
	}
	return p, nil
}

func createOTelKey(ctx context.Context, app *App, p otelKeyPlan) (otelKeyPlan, error) {
	if !p.Create {
		return p, nil
	}
	ttl := p.TTL
	if ttl == 0 {
		ttl = otelKeyTTL
	}
	body, _ := json.Marshal(map[string]any{"name": p.Name, "roles": []string{p.Role}, "ttl": ttl})
	doc, err := doJSONRequest(ctx, app, http.MethodPost, "/api-keys", body)
	if err != nil {
		return p, err
	}
	row, _ := doc.(map[string]any)
	p.Secret, _ = row["api_key"].(string)
	if p.Secret == "" {
		return p, clierr.New("auth_key_unavailable", "key creation returned no secret; check Bronto before retrying")
	}
	if p.Expiry = epochSeconds(jsonInt(row["expires_at"])); p.Expiry <= timeNow().Unix() {
		return p, clierr.New("auth_key_unavailable", "key creation returned an expired key; check Bronto before retrying")
	}
	return p, nil
}

func jsonInt(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return i
	case float64:
		return int64(n)
	}
	return 0
}

// epochSeconds reads an expires_at that the API documents in seconds but
// returns in milliseconds: no expiry in seconds is past 1e11 (year 5138).
func epochSeconds(n int64) int64 {
	if n > 1e11 {
		return n / 1000
	}
	return n
}
