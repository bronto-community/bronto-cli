package agent

import (
	"encoding/json"
	"io"
	"net/url"
	"strings"
)

// WebFetchAllowed reads a Claude Code PreToolUse hook's input and says
// whether its WebFetch call may go ahead: only when the URL's host is one
// of hosts exactly (case aside). The reason says why not. Input that isn't
// a WebFetch call with a parseable URL is refused: the hook fails closed.
func WebFetchAllowed(input io.Reader, hosts []string) (bool, string) {
	var in struct {
		ToolName  string `json:"tool_name"`
		ToolInput struct {
			URL string `json:"url"`
		} `json:"tool_input"`
	}
	if err := json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&in); err != nil {
		return false, "bronto couldn't read the tool call: " + err.Error()
	}
	if in.ToolName != "WebFetch" {
		return true, "" // the hook only matches WebFetch; anything else is the permission rules' business
	}
	u, err := url.Parse(in.ToolInput.URL)
	if err != nil || u.Hostname() == "" {
		return false, "bronto couldn't tell the host of " + in.ToolInput.URL
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	for _, h := range hosts {
		if strings.EqualFold(h, host) {
			return true, ""
		}
	}
	return false, host + " isn't one of the hosts bronto setup allows (" + strings.Join(hosts, ", ") + "): skip this lookup"
}
