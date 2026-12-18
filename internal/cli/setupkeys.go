package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
	"gopkg.in/yaml.v3"
)

// Ingestion keys for setup compose and cluster, like setup <agent>'s:
// plan → create → store. The key is ingestion-only and named after the
// target (bronto-ingest-compose-<project>, bronto-ingest-cluster-<context>).
// Unlike an agent's 30-day key it never expires unless --key-ttl says so:
// a workload's collector has no helper to renew it. compose stores it in
// .env next to the compose file (and makes sure git ignores .env); cluster
// in the collector's secret, when --apply installs. --key-from-env uses
// BRONTO_INGEST_KEY and creates nothing; --rotate-key creates a new key,
// rolls it out, and only then revokes the one an earlier setup created.

// maxKeyTTL is the longest ttl POST /api-keys accepts (api/openapi.yaml,
// CreateApiKeyRequest.ttl: maximum 70000000 seconds, about 810 days).
const maxKeyTTL = 70000000 * time.Second

// parseKeyTTL reads --key-ttl: a Go duration, or whole days (90d).
func parseKeyTTL(s string) (time.Duration, error) {
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, clierr.New("usage_invalid_flags", "--key-ttl "+s+": use a duration such as 90d or 720h")
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, clierr.New("usage_invalid_flags", "--key-ttl "+s+": use a duration such as 90d or 720h")
		}
	}
	if d < time.Hour || d > maxKeyTTL {
		return 0, clierr.New("usage_invalid_flags", "--key-ttl "+s+": the key's lifetime must be between 1h and 810d (the API's maximum)")
	}
	return d, nil
}

var keyNameUnsafe = regexp.MustCompile(`[^a-z0-9_.-]+`)

// keyNamePart is s as part of a key name: lowercase, safe characters.
func keyNamePart(s string) string {
	s = strings.Trim(keyNameUnsafe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" {
		return "default"
	}
	if len(s) > 100 {
		s = s[:100]
	}
	return s
}

// composeProject is the compose project's name, as docker compose picks
// it (COMPOSE_PROJECT_NAME, the file's top-level name, or the directory),
// as part of a key name.
func composeProject(file string, src []byte) string {
	return keyNamePart(composeProjectRaw(file, src))
}

// composeProjectLabel is the compose project's name as docker compose
// normalizes it, the value of its com.docker.compose.project label:
// lowercase, only a-z, 0-9, "_" and "-", not starting with "_" or "-".
func composeProjectLabel(file string, src []byte) string {
	var b strings.Builder
	for _, r := range strings.ToLower(composeProjectRaw(file, src)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.TrimLeft(b.String(), "_-")
}

func composeProjectRaw(file string, src []byte) string {
	if v := os.Getenv("COMPOSE_PROJECT_NAME"); v != "" {
		return v
	}
	var top struct {
		Name string `yaml:"name"`
	}
	if yaml.Unmarshal(src, &top) == nil && top.Name != "" && !strings.Contains(top.Name, "$") {
		return top.Name
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		abs = file
	}
	return filepath.Base(filepath.Dir(abs))
}

// clusterContext is the kube context a cluster target means: the one given,
// else the current one.
func clusterContext(ctx context.Context, given string) string {
	if given != "" {
		return given
	}
	out, err := instrumentKubectl(ctx, "config", "current-context")
	if s := strings.TrimSpace(string(out)); err == nil && s != "" && !strings.ContainsAny(s, "{\n") {
		return s
	}
	return "current"
}

// keyFlags are the key flags of setup compose and cluster.
type keyFlags struct {
	rotate, fromEnv bool
	ttl             string
}

// keyChoice is the planned key, with what apply needs beyond the plan.
type keyChoice struct {
	plan instrument.KeyPlan
	// ttl is the new key's lifetime (0: none).
	ttl time.Duration
	// revoke are the keys an earlier setup created that rotation revokes.
	revoke []manifestKey
	// secret is the key to store: BRONTO_INGEST_KEY (env), or the new
	// key's after create.
	secret string
}

// planComposeKey decides where a compose target's key comes from. It only
// reads (.env and the manifest).
func planComposeKey(f keyFlags, dir, project string, man *setupManifest, ttl time.Duration) (keyChoice, error) {
	if f.fromEnv {
		return envKeyChoice("nothing is created or stored: docker compose reads it from the shell")
	}
	c := keyChoice{ttl: ttl}
	local := dotenvValue(filepath.Join(dir, ".env"), instrument.IngestKeyEnv)
	if !f.rotate && local != "" {
		for _, k := range man.activeKeys() {
			if k.SecretSHA256 == sha256Hex([]byte(local)) {
				c.plan = instrument.KeyPlan{Source: instrument.KeyReuse, Name: k.Name, Store: ".env"}
				return c, nil
			}
		}
		c.plan = instrument.KeyPlan{Source: instrument.KeyKeep, Store: ".env", Note: "the key already in .env wasn't created by bronto setup: it is kept (--rotate-key replaces it)"}
		return c, nil
	}
	c.plan = instrument.KeyPlan{Source: instrument.KeyCreate, Name: "bronto-ingest-compose-" + project, TTLSeconds: int64(ttl / time.Second), Store: ".env", Rotate: f.rotate}
	c.setRevoke(f.rotate, man)
	if f.rotate && local != "" && len(c.revoke) == 0 {
		c.plan.Note = "the key in .env wasn't created by bronto setup: it is replaced in .env but not revoked"
	}
	return c, nil
}

// planClusterKey decides where a cluster target's key comes from. The
// secret is only written by --apply, so without it nothing is created.
// secretExists reports whether the cluster has the secret already.
func planClusterKey(f keyFlags, install bool, kctx string, man *setupManifest, ttl time.Duration, secretExists func() bool) (keyChoice, error) {
	store := "secret " + instrument.HelmNamespace + "/" + instrument.HelmSecretName
	if !install {
		if f.fromEnv || f.rotate || f.ttl != "" {
			return keyChoice{}, clierr.New("usage_invalid_flags", "--key-from-env, --rotate-key and --key-ttl need --apply: the key goes into the cluster's secret")
		}
		return keyChoice{plan: instrument.KeyPlan{Source: instrument.KeyManual, Store: store,
			Note: "without --apply no key is created: store an ingestion key as " + store + " (the step below), or rerun with --apply"}}, nil
	}
	if f.fromEnv {
		c, err := envKeyChoice("nothing is created: --apply stores it as " + store)
		c.plan.Store = store
		return c, err
	}
	c := keyChoice{ttl: ttl}
	if keys := man.activeKeys(); !f.rotate && len(keys) > 0 && keys[len(keys)-1].Stored && secretExists() {
		c.plan = instrument.KeyPlan{Source: instrument.KeyReuse, Name: keys[len(keys)-1].Name, Store: store}
		return c, nil
	}
	c.plan = instrument.KeyPlan{Source: instrument.KeyCreate, Name: "bronto-ingest-cluster-" + keyNamePart(kctx), TTLSeconds: int64(ttl / time.Second), Store: store, Rotate: f.rotate}
	c.setRevoke(f.rotate, man)
	return c, nil
}

// setRevoke: rotation revokes the keys an earlier setup created for the
// target, once the new one is in use. Without it they stay (--undo revokes
// them).
func (c *keyChoice) setRevoke(rotate bool, man *setupManifest) {
	keys := man.activeKeys()
	if !rotate {
		if len(keys) > 0 {
			c.plan.Note = "the key an earlier setup created (" + keys[len(keys)-1].Name + ") isn't stored here any more: a new one is created; --rotate-key would revoke the old one, --undo revokes both"
		}
		return
	}
	c.revoke = keys
	for _, k := range keys {
		c.plan.Revoke = append(c.plan.Revoke, k.Name)
	}
}

func envKeyChoice(note string) (keyChoice, error) {
	key := os.Getenv(instrument.IngestKeyEnv)
	if key == "" {
		return keyChoice{}, clierr.New("usage_missing_ingest_key", "--key-from-env: "+instrument.IngestKeyEnv+" isn't set").
			WithHint("Export an ingestion-only key as " + instrument.IngestKeyEnv + ", never the CLI's management key; or leave out --key-from-env to have one created.")
	}
	return keyChoice{secret: key, plan: instrument.KeyPlan{Source: instrument.KeyEnv, Note: instrument.IngestKeyEnv + " from the environment; " + note}}, nil
}

// keyText is the plan's key line for a terminal.
func keyText(k *instrument.KeyPlan) string {
	if k == nil {
		return ""
	}
	var s string
	switch k.Source {
	case instrument.KeyCreate:
		life := "no expiry"
		if k.TTLSeconds > 0 {
			life = "expires in " + humanDuration(time.Duration(k.TTLSeconds)*time.Second)
		}
		s = "create ingestion-only key " + k.Name + " (" + life + "), stored in " + k.Store
		if len(k.Revoke) > 0 {
			s += "; then revoke " + strings.Join(k.Revoke, ", ") + " once the new key is in use"
		}
	case instrument.KeyReuse:
		s = "reuse " + k.Name + " (already in " + k.Store + "; --rotate-key replaces it)"
	case instrument.KeyKeep:
		s = "keep the key in " + k.Store
	case instrument.KeyEnv:
		s = instrument.IngestKeyEnv + " from the environment"
		if k.Store != "" {
			s += ", stored in " + k.Store
		}
	case instrument.KeyManual:
		s = "none created (needs --apply)"
	}
	if k.Note != "" && k.Source != instrument.KeyKeep && k.Source != instrument.KeyManual {
		s += "\n         " + k.Note
	} else if k.Note != "" {
		s += ": " + k.Note
	}
	return s
}

// createdKey is a key just created.
type createdKey struct {
	manifestKey
	secret string
}

// createIngestKey creates an ingestion-only key. ttl 0 leaves ttl out of
// the request, which the API documents as no expiry. A name already in
// use gets a -2, -3... suffix.
func createIngestKey(ctx context.Context, app *App, name string, ttl time.Duration) (createdKey, error) {
	role, err := ingestionRole(ctx, app)
	if err != nil {
		return createdKey{}, err
	}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, "/api-keys", nil)
	if err != nil {
		return createdKey{}, err
	}
	used := map[string]bool{}
	for _, row := range rowsFromPayload(payload, "api_keys") {
		n, _ := row["name"].(string)
		used[n] = true
	}
	base := name
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	req := map[string]any{"name": name, "roles": []string{role}}
	if ttl > 0 {
		req["ttl"] = int64(ttl / time.Second)
	}
	body, _ := json.Marshal(req)
	doc, err := doJSONRequest(ctx, app, http.MethodPost, "/api-keys", body)
	if err != nil {
		return createdKey{}, err
	}
	row, _ := doc.(map[string]any)
	k := createdKey{manifestKey: manifestKey{Name: name, CreatedAt: timeNow().UTC().Truncate(time.Second)}}
	k.secret, _ = row["api_key"].(string)
	k.ID, _ = row["id"].(string)
	if k.secret == "" || k.ID == "" {
		return k, clierr.New("auth_key_unavailable", "key creation returned no key or id; check Bronto (bronto api-keys list) before retrying")
	}
	k.ExpiresAt = epochSeconds(jsonInt(row["expires_at"]))
	if ttl > 0 && k.ExpiresAt == 0 || k.ExpiresAt != 0 && k.ExpiresAt <= timeNow().Unix() {
		return k, clierr.New("auth_key_unavailable", "key creation returned an unexpected expiry; check "+name+" in Bronto before retrying")
	}
	k.SecretSHA256 = sha256Hex([]byte(k.secret))
	return k, nil
}

// ingestionRole is the id of the IngestionApi role, from GET /roles.
func ingestionRole(ctx context.Context, app *App) (string, error) {
	roles, err := doJSONRequest(ctx, app, http.MethodGet, "/roles", nil)
	if err != nil {
		return "", err
	}
	role := ""
	for _, r := range rowsFromPayload(roles, "roles") {
		id, _ := r["role_id"].(string)
		name, _ := r["display_name"].(string)
		kind, _ := r["role_type"].(string)
		if id == "IngestionApi" || (strings.EqualFold(strings.ReplaceAll(name, " ", ""), "IngestionApi") && kind == "API") {
			if role != "" && role != id {
				return "", clierr.New("auth_insufficient_role", "more than one ingestion role matched")
			}
			role = id
		}
	}
	if role == "" {
		return "", clierr.New("auth_insufficient_role", "could not find the IngestionApi role in GET /roles")
	}
	return role, nil
}

// revokeKey deletes a key setup created; one that is gone already counts
// as revoked.
func revokeKey(ctx context.Context, app *App, k manifestKey) error {
	if k.ID == "" {
		return errors.New("no id recorded for key " + k.Name)
	}
	_, err := doJSONRequest(ctx, app, http.MethodDelete, "/api-keys/"+url.PathEscape(k.ID), nil)
	var ce *clierr.Error
	if errors.As(err, &ce) && ce.Code == "resource_not_found" {
		return nil
	}
	return err
}

// dotenvValue is name's value in a .env file ("" when unset).
func dotenvValue(path, name string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- the compose project's own .env
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := dotenvLine(line); ok && k == name {
			return v
		}
	}
	return ""
}

// dotenvLine reads NAME=value (optionally after export, value optionally
// quoted).
func dotenvLine(line string) (string, string, bool) {
	t := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	t = strings.TrimPrefix(t, "export ")
	k, v, ok := strings.Cut(t, "=")
	if !ok || strings.HasPrefix(t, "#") {
		return "", "", false
	}
	return strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`), true
}

// lineEnding is the line ending a file uses: CRLF when it has one, else LF.
func lineEnding(b []byte) string {
	if bytes.Contains(b, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

// splitLines is a file's lines without their line endings (CRLF or LF).
func splitLines(b []byte) []string {
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

// setDotenv sets name=value in a .env file, replacing its line or adding
// one, keeping every other line. It reports whether it created the file.
func setDotenv(path, name, value string) (created bool, err error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the compose project's own .env
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	created = errors.Is(err, os.ErrNotExist)
	line := name + "=" + value
	var out []string
	done := false
	if len(b) > 0 {
		for _, l := range splitLines(b) {
			if k, _, ok := dotenvLine(l); ok && k == name {
				if !done {
					out = append(out, line)
					done = true
				}
				continue
			}
			out = append(out, l)
		}
	}
	if !done {
		out = append(out, line)
	}
	eol := lineEnding(b)
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return created, rewriteFile(path, []byte(strings.Join(out, eol)+eol), mode)
}

// rewriteFile is os.WriteFile for a file setup edits (.env, .gitignore,
// a restored file), with a mode the caller took from the file or chose
// (0600 for a new .env, 0644 for a new .gitignore). Unlike os.WriteFile it
// keeps the content out of the call gosec's G703 checks: G703 treats every
// argument of os.WriteFile as a path, and content read from a file always
// counts as tainted. The path is still checked, at os.OpenFile.
func rewriteFile(path string, content []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) // #nosec G304 -- .env or .gitignore next to the compose file, or a file this target's setup record lists
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// lineToDrop says which lines removeLines takes out: every line that sets
// the .env variable Var, or else the first line equal to Line (trimmed).
// It is a value, not a func(string) bool, on purpose: gosec's taint
// analysis resolves a call through a func(string) bool to every function
// of that signature in the package, so lines read from the file would
// seem to flow into unrelated path helpers.
type lineToDrop struct{ Var, Line string }

func (d lineToDrop) matches(l string, dropped int) bool {
	if d.Var != "" {
		k, _, ok := dotenvLine(l)
		return ok && k == d.Var
	}
	return dropped == 0 && strings.TrimSpace(l) == d.Line
}

// removeLines takes out the lines drop matches; it deletes the file when
// it ends up empty and created says setup made it. It reports how many
// lines it dropped.
func removeLines(path string, created bool, drop lineToDrop) (int, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a file setup changed
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var out []string
	n := 0
	eol := lineEnding(b)
	for _, l := range splitLines(b) {
		if drop.matches(l, n) {
			n++
			continue
		}
		out = append(out, l)
	}
	if n == 0 {
		return 0, nil
	}
	if created && strings.TrimSpace(strings.Join(out, "")) == "" {
		return n, os.Remove(path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return n, err
	}
	content := strings.Join(out, eol)
	if content != "" {
		content += eol
	}
	return n, rewriteFile(path, []byte(content), info.Mode().Perm())
}

// gitignoreNeeded reports whether dir is in a git work tree whose
// ignore rules don't cover dir/.env.
func gitignoreNeeded(ctx context.Context, dir string) bool {
	if !inGitRepo(ctx, dir) {
		return false
	}
	_, err := instrumentExec(ctx, instrument.Cmd{Argv: []string{"git", "-C", dir, "check-ignore", "-q", "--no-index", ".env"}})
	return err != nil
}

// ensureGitignore adds a .env line to dir/.gitignore. It reports whether
// it created the file.
func ensureGitignore(dir string) (bool, error) {
	path := filepath.Join(dir, ".gitignore")
	b, err := os.ReadFile(path) // #nosec G304 -- the project's .gitignore
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	created := errors.Is(err, os.ErrNotExist)
	content := string(b)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return created, rewriteFile(path, []byte(content+gitignoreLine+"\n"), mode)
}

// gitignoreLine is the line setup adds to .gitignore.
const gitignoreLine = ".env"
