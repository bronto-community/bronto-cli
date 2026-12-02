package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

const otelKeyTTL = 2592000 // 30 days

var timeNow = time.Now

type otelKeyPlan struct {
	Name, Role, Secret, Note string
	Expiry                   int64
	Create                   bool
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
		exp := jsonInt(row["expires_at"])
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
	body, _ := json.Marshal(map[string]any{"name": p.Name, "roles": []string{p.Role}, "ttl": otelKeyTTL})
	doc, err := doJSONRequest(ctx, app, http.MethodPost, "/api-keys", body)
	if err != nil {
		return p, err
	}
	row, _ := doc.(map[string]any)
	p.Secret, _ = row["api_key"].(string)
	if p.Secret == "" {
		return p, clierr.New("auth_key_unavailable", "key creation returned no secret; check Bronto before retrying")
	}
	if p.Expiry = jsonInt(row["expires_at"]); p.Expiry <= timeNow().Unix() {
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
