// Package config resolves CLI configuration with the precedence
// flags > env > project .bronto.toml > user config > defaults (spec §6),
// tracking the source of every value.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

type Source string

const (
	SourceFlag     Source = "flag"
	SourceEnv      Source = "env"
	SourceProject  Source = "project"
	SourceUser     Source = "user"
	SourceDefault  Source = "default"
	SourceKeychain Source = "keychain"
)

type Value struct {
	Val    string
	Source Source
}

type LoadOptions struct {
	Flags         map[string]string
	Getenv        func(string) string
	WorkDir       string
	UserConfigDir string // parent dir; config lives at <dir>/bronto/config.toml
	// Lenient skips value validation (region) so `bronto config` can still
	// show and repair a file holding an invalid value.
	Lenient bool
}

type Config struct {
	values        map[string]Value
	profile       string
	projectFile   string
	profileInFile bool
}

var envKeys = map[string]string{
	"api_key":     "BRONTO_API_KEY",
	"base_url":    "BRONTO_BASE_URL",
	"app_url":     "BRONTO_APP_URL",
	"org_id":      "BRONTO_ORG_ID",
	"profile":     "BRONTO_PROFILE",
	"region":      "BRONTO_REGION",
	"timeout":     "BRONTO_TIMEOUT",
	"max_retries": "BRONTO_MAX_RETRIES",
	"ingest_url":  "BRONTO_INGEST_URL",
	"mcp_url":     "BRONTO_MCP_URL",
	"ask_url":     "BRONTO_ASK_URL",
	"ask_model":   "BRONTO_ASK_MODEL",
	"ask_api_key": "BRONTO_ASK_API_KEY",
}

// userFileKeys are settable from the user's own config file (under the
// user config dir). api_key is deliberately absent: secrets never come
// from files. ask_url/ask_model configure the LLM endpoint for
// `bronto ask` (ask_api_key is env-only, see SetUserValue); app_url is the
// web-UI base for `search --url/--open` deep links.
var userFileKeys = []string{"profile", "region", "base_url", "app_url", "org_id", "output", "default_dataset", "timeout", "max_retries", "ingest_url", "mcp_url", "ask_url", "ask_model"}

// projectFileKeys are settable from a discovered .bronto.toml. It walks UP
// from the working directory (loadProjectFile), so a project file can
// belong to an untrusted repo you cd into — it must NOT be able to
// redirect where the authenticated API key is sent. base_url and
// ingest_url are therefore excluded here (they name the host directly);
// region is included but validated (validateRegion) so it cannot smuggle
// a host through the "https://api.%s.bronto.io" template. 2026-07-23
// audit, HIGH. ask_url and app_url are likewise excluded: a project file
// must not redirect where `bronto ask` sends the question, nor where
// `search --open` points the browser.
var projectFileKeys = []string{"profile", "region", "output", "default_dataset", "timeout", "max_retries"}

type userFile struct {
	DefaultProfile string                       `toml:"default_profile"`
	Profiles       map[string]map[string]string `toml:"profiles"`
}

func Load(opts LoadOptions) (*Config, error) {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	c := &Config{values: map[string]Value{}}
	set := c.setIfAbsent

	// 1. flags
	for k, v := range opts.Flags {
		set(k, v, SourceFlag)
	}
	// 2. env
	for key, env := range envKeys {
		set(key, opts.Getenv(env), SourceEnv)
	}
	// 3. project file
	proj, projPath, err := loadProjectFile(opts.WorkDir)
	if err != nil {
		return nil, err
	}
	if proj != nil {
		c.projectFile = projPath
		if _, has := proj["api_key"]; has {
			return nil, clierr.New("config_secret_in_project_file",
				fmt.Sprintf("refusing to read api_key from %s", projPath)).
				WithHint("Move the key to the BRONTO_API_KEY environment variable or run 'bronto auth login'.")
		}
		for _, k := range projectFileKeys {
			set(k, proj[k], SourceProject)
		}
	}
	// 4. user config (profile section)
	uf, err := loadUserFile(opts.UserConfigDir, opts.Getenv)
	if err != nil {
		return nil, err
	}
	if uf != nil {
		set("profile", uf.DefaultProfile, SourceUser)
		c.profile = c.values["profile"].Val
		p, ok := uf.Profiles[c.profile]
		c.profileInFile = ok
		if ok {
			if _, has := p["api_key"]; has {
				return nil, clierr.New("config_secret_in_config_file",
					"refusing to read api_key from the user config file").
					WithHint("Use the BRONTO_API_KEY environment variable or 'bronto auth login' (keychain).")
			}
			for _, k := range userFileKeys {
				set(k, p[k], SourceUser)
			}
		}
	} else {
		c.profile = c.values["profile"].Val
	}
	// 5. defaults
	set("region", "eu", SourceDefault)

	// region is interpolated into "https://api.%s.bronto.io" (BaseURL) and
	// "https://ingestion.%s.bronto.io" (ingest.URL). A value containing a
	// slash, "@", or dot moves the host off bronto.io entirely (e.g.
	// region="evil.com/" -> host api.evil.com), so a project file could use
	// it as a base_url bypass. Constrain it to a plain slug wherever it
	// came from. base_url/ingest_url are exempt: they are only settable
	// from trusted sources (flags/env/user config) and are full URLs by
	// design. 2026-07-23 audit, HIGH.
	if v, ok := c.values["region"]; ok && !opts.Lenient {
		if err := validateRegion(v.Val); err != nil {
			return nil, err
		}
	}
	// A malformed base_url would otherwise surface as a retryable
	// network_error on the first request (or, with a query string, as a
	// silently mangled path), so reject it as the config error it is.
	for _, k := range []string{"base_url", "ingest_url", "mcp_url"} {
		if v, ok := c.values[k]; ok && !opts.Lenient {
			if err := validateURLSetting(k, v.Val); err != nil {
				return nil, err
			}
			if k != "mcp_url" && opts.Getenv(allowInsecureHTTPEnv) == "" {
				if err := refuseCleartextURL(k, v.Val); err != nil {
					return nil, err
				}
			}
		}
	}
	return c, nil
}

// allowInsecureHTTPEnv is the explicit opt-in for sending the API key over
// plain http:// to a non-loopback host.
const allowInsecureHTTPEnv = "BRONTO_ALLOW_INSECURE_HTTP"

// refuseCleartextURL rejects an http:// base_url or ingest_url whose host
// isn't loopback: the API key would cross the network unencrypted. It
// expects a URL validateURLSetting already accepted.
func refuseCleartextURL(key, val string) error {
	u, err := url.Parse(val)
	if err != nil {
		return err
	}
	if u.Scheme != "http" {
		return nil
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return clierr.New("config_insecure_url",
		fmt.Sprintf("%s uses http:// for the non-local host %q, which would send the API key unencrypted", key, host)).
		WithHint("Use an https:// URL. For a trusted private network, set " + allowInsecureHTTPEnv + "=1 to allow it.")
}

// ValidateURL checks a URL-valued setting that Load leaves alone because
// only one command reads it (ask_url): a malformed value then fails as a
// config_invalid_url in that command instead of breaking every other one.
func ValidateURL(key, val string) error { return validateURLSetting(key, val) }

// validateURLSetting checks a URL-valued setting: absolute http(s) with a
// host. base_url also may not carry a query or fragment, since request
// paths are appended to it ("…/pfx?x=1" + "/logs" is not a URL anyone
// means).
func validateURLSetting(key, val string) error {
	u, err := url.Parse(val)
	switch {
	case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "":
		example := "https://api.eu.bronto.io"
		switch key {
		case "ingest_url":
			example = "https://ingestion.eu.bronto.io"
		case "mcp_url":
			example = "https://mcp.eu.bronto.io/mcp"
		case "ask_url":
			example = "https://api.openai.com/v1/chat/completions"
		}
		return clierr.New("config_invalid_url", fmt.Sprintf("%s must be an http(s) URL, got %q", key, redactURLForError(val))).
			WithHint("Example: " + example)
	case key == "base_url" && (u.RawQuery != "" || u.Fragment != "" || u.ForceQuery):
		return clierr.New("config_invalid_url", fmt.Sprintf("base_url can't have a query string or fragment, got %q", redactURLForError(val))).
			WithHint("Use only scheme, host and an optional path prefix, e.g. https://example.com/bronto")
	}
	return nil
}

// redactURLForError is a rejected URL as an error message may show it: the
// password masked, and everything from the first ? or # dropped, since
// tokens live there too. It works on values that don't parse.
func redactURLForError(s string) string {
	s = RedactURLString(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

// RedactURLString masks the password of a URL's userinfo
// ("https://user:xxxxx@host"), for printing a configured URL. Values that
// don't parse are returned unchanged.
func RedactURLString(s string) string {
	u, err := url.Parse(s)
	if err == nil {
		if u.User == nil {
			return s
		}
		return u.Redacted()
	}
	// Malformed ("https://u:pw@host:bad", a bad %-escape): url.Parse
	// finds no userinfo, so mask everything between the scheme and the
	// last '@' before any query or fragment by hand. A value without a
	// "user:password@" part (an ordinary setting) is returned unchanged.
	prefix, rest := "", s
	if i := strings.Index(s, "://"); i >= 0 {
		prefix, rest = s[:i+3], s[i+3:]
	}
	auth := rest
	if j := strings.IndexAny(rest, "?#"); j >= 0 {
		auth = rest[:j]
	}
	at := strings.LastIndex(auth, "@")
	if at < 0 {
		return s
	}
	user, _, hasPassword := strings.Cut(auth[:at], ":")
	if !hasPassword {
		return s
	}
	return prefix + user + ":xxxxx" + rest[at:]
}

// regionPattern is a conservative slug: lowercase alphanumerics and
// dashes, starting alphanumeric. It admits every real Bronto region
// (eu, us, us-2, …) while excluding anything that could smuggle a host
// (/, @, ., :, whitespace, uppercase).
var regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func validateRegion(r string) error {
	if !regionPattern.MatchString(r) {
		return clierr.New("config_invalid_region",
			fmt.Sprintf("invalid region %q", r)).
			WithHint("Region must be a slug like 'eu' or 'us' (lowercase letters, digits, dashes), e.g. 'bronto config set region eu'. Use base_url for a custom endpoint.")
	}
	return nil
}

func loadUserFile(dir string, getenv func(string) string) (*userFile, error) {
	if override := getenv("BRONTO_CONFIG_DIR"); override != "" {
		dir = override
	}
	if dir == "" {
		d, err := os.UserConfigDir()
		if err != nil {
			return nil, nil //nolint:nilerr // no resolvable config dir simply means no user config layer
		}
		dir = d
	}
	path := filepath.Join(dir, "bronto", "config.toml")
	b, err := os.ReadFile(path) // #nosec G304 -- fixed filename under the user's own config dir
	if err != nil {
		return nil, nil //nolint:nilerr // absent user config file is fine
	}
	uf, err := parseUserFile(b)
	if err != nil {
		return nil, clierr.New("config_parse_error", fmt.Sprintf("cannot parse %s: %v", path, err))
	}
	return uf, nil
}

// HasProfile reports whether the user config file has a [profiles.<name>]
// section. dir semantics match LoadOptions.UserConfigDir ("" = default,
// BRONTO_CONFIG_DIR honored).
func HasProfile(dir, name string) (bool, error) {
	uf, err := loadUserFile(dir, os.Getenv)
	if err != nil {
		return false, err // config_parse_error propagates
	}
	if uf == nil {
		return false, nil
	}
	_, ok := uf.Profiles[name]
	return ok, nil
}

// SettableKeys returns the config keys accepted by `bronto config set`
// (a copy of userFileKeys), for shell completion of the key argument.
func SettableKeys() []string {
	return append([]string(nil), userFileKeys...)
}

// ListProfiles returns the names of every [profiles.<name>] section in the
// user config file (sorted), for shell completion of --profile. dir
// semantics match HasProfile.
func ListProfiles(dir string) ([]string, error) {
	uf, err := loadUserFile(dir, os.Getenv)
	if err != nil {
		return nil, err
	}
	if uf == nil {
		return nil, nil
	}
	names := make([]string, 0, len(uf.Profiles))
	for name := range uf.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func (c *Config) Get(key string) (Value, bool) {
	v, ok := c.values[key]
	return v, ok
}

func (c *Config) Values() map[string]Value {
	out := make(map[string]Value, len(c.values))
	for k, v := range c.values {
		out[k] = v
	}
	return out
}

// ProfileConfigured reports whether the user config file has a section
// for the selected profile.
func (c *Config) ProfileConfigured() bool { return c.profileInFile }

// ProjectFile is the path of the .bronto.toml that was read, or "".
func (c *Config) ProjectFile() string { return c.projectFile }

func (c *Config) APIKey() string  { return c.values["api_key"].Val }
func (c *Config) Profile() string { return c.values["profile"].Val }

// MCPURL returns the trusted override or the region MCP endpoint.
func (c *Config) MCPURL() string {
	if v, ok := c.Get("mcp_url"); ok {
		return v.Val
	}
	return fmt.Sprintf("https://mcp.%s.bronto.io/mcp", c.values["region"].Val)
}

func (c *Config) BaseURL() string {
	if v, ok := c.values["base_url"]; ok {
		// Tolerate a trailing slash (common when pasting staging URLs):
		// every caller appends "/path", so strip it here once.
		return strings.TrimRight(v.Val, "/")
	}
	return fmt.Sprintf("https://api.%s.bronto.io", c.values["region"].Val)
}

// setIfAbsent records key=val from src only if key is unset and val is
// non-empty — the "first writer wins, skip empties" precedence rule at the
// heart of Load's resolution pipeline.
func (c *Config) setIfAbsent(key, val string, src Source) {
	if val == "" {
		return
	}
	if _, exists := c.values[key]; !exists {
		c.values[key] = Value{Val: val, Source: src}
	}
}

// Inject adds a resolved value from an out-of-band source (keychain)
// without disturbing precedence: no-op when the key is already set.
func (c *Config) Inject(key, val string, src Source) { c.setIfAbsent(key, val, src) }
