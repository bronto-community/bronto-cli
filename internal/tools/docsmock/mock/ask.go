package mock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
)

// AskPath is where the mock answers `bronto ask` as an OpenAI-compatible
// chat-completions endpoint. Point BRONTO_ASK_URL at <mock URL> + AskPath.
const AskPath = "/v1/chat/completions"

// serveAsk answers a chat completion with a canned plan from ask.json:
// {"answers": [{"question": "...", "plan": {...}}]}. The question is the
// request's last user message, matched exactly, so every docs example
// gets the same answer and an unknown question fails loudly as an
// unhandled request. Like a real LLM endpoint, it takes no Bronto API key:
// `bronto ask` never sends one there.
func (s *Server) serveAsk(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid chat-completions body")
		return
	}
	question := ""
	for _, m := range req.Messages {
		if m.Role == "user" {
			question = strings.TrimSpace(m.Content)
		}
	}
	var fixture struct {
		Answers []struct {
			Question string         `json:"question"`
			Plan     map[string]any `json:"plan"`
		} `json:"answers"`
	}
	if err := readJSON(filepath.Join(s.dir, "ask.json"), &fixture); err != nil {
		s.logf("docsmock: unhandled %s %s: %v", r.Method, r.URL.Path, err)
		writeError(w, http.StatusNotFound, "docsmock: no ask.json fixture")
		return
	}
	for _, a := range fixture.Answers {
		if a.Question != question {
			continue
		}
		content, err := json.Marshal(a.Plan)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":     "chatcmpl-docsmock",
			"object": "chat.completion",
			"model":  req.Model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": string(content)},
				"finish_reason": "stop",
			}},
		})
		return
	}
	s.logf("docsmock: unhandled ask question %q (add an answer to docs/testdata/mock/ask.json)", question)
	writeError(w, http.StatusNotFound, fmt.Sprintf("docsmock: no canned answer for %q", question))
}
