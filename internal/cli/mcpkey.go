package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// With --auth key (mcp add) or --mcp-auth key (setup), the agent sends an API
// key to the Bronto MCP server in a header instead of signing in with OAuth:
// nothing to sign in to after setup, so an account created in the terminal
// (no password yet) works straight away. OAuth stays the default.

// mcpKeyHeader is the header the Bronto MCP server reads an API key from.
const mcpKeyHeader = "X-BRONTO-API-KEY"

// mcpKeyTTL is how long an MCP key lives, like the telemetry key: rerunning
// setup or mcp add replaces one that is about to expire.
const mcpKeyTTL = otelKeyTTL

// mcpKeyRenewWithin is how close to expiry a key is replaced rather than kept.
const mcpKeyRenewWithin = 7 * 24 * time.Hour

// mcpKeyRoles are the MCP key's roles: what the MCP server's tools need,
// searching and creating dashboards, monitors and saved searches.
var mcpKeyRoles = []string{"SearchApi", "AdminApi"}

// mcpKeyAccount is where the MCP key is kept (keychain or credentials file),
// so a rerun can reuse it and remove can delete it.
func mcpKeyAccount(agent string) string {
	if dir := agentHomeOverride(agent); agent != "cursor" && dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		return "mcp:" + agent + ":" + filepath.Clean(dir)
	}
	return "mcp:" + agent
}

var mcpKeyStore = func(agent, key string) error {
	return secrets.StoreIn(mcpKeyAccount(agent), key, !otelKeychain())
}

var mcpKeyLoad = func(agent string) (string, error) {
	key, _, err := secrets.Get(mcpKeyAccount(agent))
	return key, err
}

var mcpKeyDelete = func(agent string) error { return secrets.Delete(mcpKeyAccount(agent)) }

type mcpKeyPlan struct {
	Name, Secret string
	Expiry       int64
	Create       bool
}

// headers is what the agent sends; the secret is a placeholder until a new
// key is created, which only the planned diff sees.
func (p mcpKeyPlan) headers() map[string]string {
	secret := p.Secret
	if secret == "" {
		secret = "<new key>"
	}
	return map[string]string{mcpKeyHeader: secret}
}

// change is the plan line for the key.
func (p mcpKeyPlan) change() fileChange {
	c := fileChange{File: "Bronto MCP API key", Action: "none", After: p.Name,
		Note: "search and create (dashboards, monitors, saved searches); expires " +
			time.Unix(p.Expiry, 0).UTC().Format("2 Jan 2006") + "; rerun to renew"}
	if p.Create {
		c.Action = "add"
	}
	return c
}

// resolveMCPKey only reads: it keeps the stored key while Bronto still lists
// it with more than mcpKeyRenewWithin to go, and plans a new one otherwise.
func resolveMCPKey(ctx context.Context, app *App, agent, host string) (mcpKeyPlan, error) {
	base := "bronto-mcp-" + agent + "-" + host
	p := mcpKeyPlan{Name: base, Create: true, Expiry: timeNow().Add(mcpKeyTTL * time.Second).Unix()}
	payload, err := doJSONRequest(ctx, app, http.MethodGet, "/api-keys", nil)
	if err != nil {
		return p, err
	}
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
	local, _ := mcpKeyLoad(agent)
	used := map[string]bool{}
	for _, v := range keys {
		row, _ := v.(map[string]any)
		name, _ := row["name"].(string)
		used[name] = true
		if local == "" || (name != base && !strings.HasPrefix(name, base+"-")) {
			continue
		}
		prefix, _ := row["api_key"].(string)
		id, _ := row["id"].(string)
		matches := (len(prefix) >= 8 && strings.HasPrefix(local, prefix)) || (id != "" && strings.HasPrefix(local, id+"."))
		if !matches {
			continue
		}
		exp := epochSeconds(jsonInt(row["expires_at"]))
		if exp > timeNow().Add(mcpKeyRenewWithin).Unix() {
			return mcpKeyPlan{Name: name, Secret: local, Expiry: exp}, nil
		}
	}
	for i := 1; used[p.Name]; i++ {
		p.Name = fmt.Sprintf("%s-%d", base, i)
	}
	return p, nil
}

func createMCPKey(ctx context.Context, app *App, p mcpKeyPlan) (mcpKeyPlan, error) {
	if !p.Create {
		return p, nil
	}
	body, _ := json.Marshal(map[string]any{"name": p.Name, "roles": mcpKeyRoles, "ttl": mcpKeyTTL})
	doc, err := doJSONRequest(ctx, app, http.MethodPost, "/api-keys", body)
	if err != nil {
		return p, err
	}
	row, _ := doc.(map[string]any)
	if p.Secret, _ = row["api_key"].(string); p.Secret == "" {
		return p, clierr.New("auth_key_unavailable", "key creation returned no secret; check Bronto before retrying")
	}
	if exp := epochSeconds(jsonInt(row["expires_at"])); exp > 0 {
		p.Expiry = exp
	}
	return p, nil
}

// planMCPKeyFor plans the MCP key for agent. It needs the profile's
// credentials, so it signs the app in; a dry run doesn't call the API and
// plans a new key (whether one can be kept is checked when it's applied).
func planMCPKeyFor(cmd *cobra.Command, app *App, agent string) (*App, *mcpKeyPlan, error) {
	host, err := otelHostname()
	if err != nil || host == "" {
		host = "host"
	}
	p := mcpKeyPlan{Name: "bronto-mcp-" + agent + "-" + host, Create: true,
		Expiry: timeNow().Add(mcpKeyTTL * time.Second).Unix()}
	if app.DryRun {
		return nil, &p, nil
	}
	api, err := NewApp(cmd)
	if err != nil {
		return nil, nil, err
	}
	if p, err = resolveMCPKey(cmd.Context(), api, agent, host); err != nil {
		return nil, nil, err
	}
	return api, &p, nil
}

// applyMCPKey creates the planned key if it's new and stores it, before the
// agent's config is written with it.
func applyMCPKey(ctx context.Context, api *App, agent string, m *mcpChange) error {
	if m.key == nil || m.remove {
		return nil
	}
	if m.key.Create {
		if api == nil {
			return clierr.New("auth_key_unavailable", "no signed-in profile to create the MCP key with")
		}
		p, err := createMCPKey(ctx, api, *m.key)
		if err != nil {
			return err
		}
		m.key = &p
	}
	if err := mcpKeyStore(agent, m.key.Secret); err != nil {
		return clierr.New("auth_key_unavailable", "could not store the MCP key: "+err.Error())
	}
	return nil
}

func agentDisplayName(agent string) string {
	return map[string]string{"claude-code": "Claude Code", "codex": "Codex", "cursor": "Cursor"}[agent]
}

// mcpAuthMode checks an --auth / --mcp-auth value.
func mcpAuthMode(v string) (key bool, err error) {
	switch v {
	case "", "oauth":
		return false, nil
	case "key":
		return true, nil
	}
	return false, clierr.New("usage_invalid_flag", fmt.Sprintf("%q is not oauth or key", v))
}
