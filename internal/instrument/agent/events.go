package agent

import (
	"encoding/json"
	"os"
	"strings"
)

// EventKind says what an Event reports.
type EventKind string

const (
	// EventTool: the agent called a tool.
	EventTool EventKind = "tool"
	// EventToolDone: a tool call returned.
	EventToolDone EventKind = "tool_done"
	// EventEdit: a file edit or write succeeded.
	EventEdit EventKind = "edit"
)

// Event is something the agent did, as its stream reported it: a tool
// call, its return, or a successful file edit.
type Event struct {
	Kind   EventKind
	Tool   string // Read, Edit, Bash, ...
	Detail string // the file or command the call is about
	Failed bool   // EventToolDone: the call returned an error

	// EventEdit only: the file as the tool named it, whether the edit
	// created it (Edit with an empty old_string, or Write), and the lines
	// it added and removed, from the tool's input.
	Path           string
	Created        bool
	Added, Removed int
}

// editInput is the part of an Edit, MultiEdit or Write input we read.
type editInput struct {
	FilePath  string `json:"file_path"`
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
	Content   string `json:"content"`
	Edits     []struct {
		OldString string `json:"old_string"`
		NewString string `json:"new_string"`
	} `json:"edits"`
}

// editEvent is the EventEdit for a successful edit tool call. existed says
// whether the file was there when the call was made (see fileExists): a
// Write over it is a modification.
func editEvent(tool string, raw json.RawMessage, existed bool) Event {
	var in editInput
	_ = json.Unmarshal(raw, &in)
	e := Event{Kind: EventEdit, Tool: tool, Detail: in.FilePath, Path: in.FilePath}
	switch tool {
	case "Write":
		e.Created, e.Added = !existed, countLines(in.Content)
	case "MultiEdit":
		for _, ed := range in.Edits {
			a, r := lineDelta(ed.OldString, ed.NewString)
			e.Added, e.Removed = e.Added+a, e.Removed+r
		}
	default:
		e.Created = in.OldString == ""
		e.Added, e.Removed = lineDelta(in.OldString, in.NewString)
	}
	return e
}

// lineDelta is how many lines replacing old with new adds and removes:
// the lines left once the common leading and trailing lines are dropped.
func lineDelta(old, new string) (added, removed int) {
	a, b := splitLines(old), splitLines(new)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	return len(b), len(a)
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func countLines(s string) int { return len(splitLines(s)) }

// fileExists reports whether the file a Write call names exists now. It is
// asked when the call is read from the stream, before the tool runs, so the
// answer is the file's state before the write.
func fileExists(tool string, raw json.RawMessage) bool {
	if tool != "Write" {
		return false
	}
	var in editInput
	_ = json.Unmarshal(raw, &in)
	if in.FilePath == "" {
		return false
	}
	_, err := os.Stat(in.FilePath)
	return err == nil
}
