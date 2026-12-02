package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPManualOutput(t *testing.T) {
	for _, agent := range mcpAgents {
		for _, tty := range []bool{false, true} {
			var b bytes.Buffer
			app := &App{Stdout: &b, StdoutIsTTY: tty}
			if err := printMCP(app, agent, "bronto-eu", "https://mcp.eu.bronto.io/mcp"); err != nil {
				t.Fatal(err)
			}
			text := b.String()
			if !tty {
				var v map[string]any
				if err := json.Unmarshal(b.Bytes(), &v); err != nil {
					t.Fatal(err)
				}
				text = v["text"].(string)
			}
			wanted := map[string]string{"claude-code": "claude mcp add --transport http --scope user", "codex": "codex mcp login", "cursor": "mcpServers"}[agent]
			if !strings.Contains(text, wanted) || !strings.Contains(text, "https://mcp.eu.bronto.io/mcp") {
				t.Fatal(text)
			}
		}
	}
}

func TestInspectMCP(t *testing.T) {
	for _, agent := range mcpAgents {
		b, _, err := editMCP(nil, agent, "bronto-eu", "https://mcp.eu.bronto.io/mcp", false)
		if err != nil {
			t.Fatal(err)
		}
		s := inspectMCP(b, agent, "bronto-eu", "https://mcp.eu.bronto.io/mcp")
		if !s.Present || !s.Matches {
			t.Fatal(s)
		}
		if inspectMCP(b, agent, "bronto-eu", "other").Matches {
			t.Fatal("mismatch")
		}
		if inspectMCP(b, agent, "missing", "other", true).Present { // explicit --name: exact match only
			t.Fatal("missing")
		}
		if inspectMCP([]byte("broken"), agent, "n", "u").Error == "" {
			t.Fatal("parse")
		}
	}
}

// mcp status without --name must find a Bronto server whatever it's called
// (an entry named after another host was missed when status looked for the region's name).
func TestInspectMCPFindsBrontoEntryByURL(t *testing.T) {
	data := []byte(`{"mcpServers":{"other":{"url":"https://example.com/mcp"},"bronto-us":{"type":"http","url":"https://mcp.us.bronto.io/mcp"}}}`)
	s := inspectMCP(data, "claude-code", "bronto-eu", "https://mcp.us.bronto.io/mcp")
	if !s.Present || s.Name != "bronto-us" || !s.Matches {
		t.Fatalf("Bronto entry not found by URL: %+v", s)
	}
	if s := inspectMCP(data, "claude-code", "bronto-eu", "https://mcp.us.bronto.io/mcp", true); s.Present {
		t.Fatalf("an explicit --name must match exactly: %+v", s)
	}
	// With two Bronto entries, the one with the profile's URL wins, whatever
	// the names' sort order.
	two := []byte(`{"mcpServers":{"OLD":{"url":"https://mcp.us.bronto.io/mcp"},"bronto-eu":{"url":"https://mcp.eu.bronto.io/mcp"}}}`)
	if s := inspectMCP(two, "claude-code", "x", "https://mcp.eu.bronto.io/mcp"); s.Name != "bronto-eu" || !s.Matches {
		t.Fatalf("the entry matching the profile wasn't preferred: %+v", s)
	}
	if isBrontoMCPURL("https://example.com/mcp") || !isBrontoMCPURL("https://mcp.us.bronto.io/mcp") {
		t.Fatal("isBrontoMCPURL")
	}
}
