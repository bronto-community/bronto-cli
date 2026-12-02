package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/spf13/cobra"
)

// fileChange is the public description of a proposed edit. Before, After and
// Note are caller-supplied summaries: callers must redact credentials. Raw
// file contents belong only in plannedFile, never in the displayed plan.
type settingChange struct {
	Name   string `json:"name"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type fileChange struct {
	File     string          `json:"file"`
	Action   string          `json:"action"` // add, replace, remove, none
	Before   string          `json:"before"`
	After    string          `json:"after"`
	Note     string          `json:"note"`
	Settings []settingChange `json:"settings,omitempty"`
}

type changePlan struct {
	Changes []fileChange `json:"changes"`
}

// Confirm always prints the complete plan, including under --quiet/--yes.
// A true result authorizes applying it; false means dry-run, no changes, or
// declined. Callers must check the result before any file or API mutation.
// Approval is deliberately separate from writing so later commands can also
// include API actions (such as key creation) in the same confirmation.
func (p changePlan) Confirm(cmd *cobra.Command, app *App, yes bool) (bool, error) {
	changed := false
	for i := range p.Changes {
		p.Changes[i].Note = strings.TrimSpace(p.Changes[i].Note)
	}
	for _, c := range p.Changes {
		switch c.Action {
		case "add", "change", "replace", "remove":
			changed = true
		case "none":
		default:
			return false, clierr.New("config_invalid_plan", "unknown change action: "+c.Action)
		}
	}
	format, err := app.DetectFormat(false)
	if err != nil {
		return false, err
	}
	// Filtering a confirmation could hide a replacement. Keep the whole plan.
	if app.JQ != nil || len(app.FieldFilter) > 0 || app.ListFieldsOnly || app.RawOutput {
		return false, clierr.New("usage_invalid_flags", "change plans cannot be filtered; review the complete plan")
	}
	printer := output.NewPrinter(app.Stdout, format)
	switch format {
	case output.FormatJSON, output.FormatJSONL:
		err = printer.PrintJSON(p)
	case output.FormatTable:
		for _, c := range p.Changes {
			if _, err = fmt.Fprintln(app.Stdout, c.File); err != nil {
				return false, err
			}
			if len(c.Settings) > 0 {
				for _, v := range c.Settings {
					action := "changed"
					if v.Before == "" {
						action = "added"
					}
					if v.After == "" {
						action = "removed"
					}
					line := fmt.Sprintf("  %s %s: %s → %s\n", action, v.Name, v.Before, v.After)
					if v.Before == "" {
						line = fmt.Sprintf("  added %s → %s\n", v.Name, v.After)
					}
					if v.After == "" {
						line = fmt.Sprintf("  removed %s: %s\n", v.Name, v.Before)
					}
					if _, err = fmt.Fprint(app.Stdout, line); err != nil {
						return false, err
					}
				}
			} else {
				action := map[string]string{"add": "added", "change": "changed", "replace": "changed (replaces your existing settings)", "remove": "removed", "none": "unchanged"}[c.Action]
				line := fmt.Sprintf("  %s: %s → %s\n", action, c.Before, c.After)
				if c.Before == "" {
					line = fmt.Sprintf("  %s: %s\n", action, c.After)
				}
				if _, err = fmt.Fprint(app.Stdout, line); err != nil {
					return false, err
				}
			}
			if c.Note != "" {
				if _, err = fmt.Fprintln(app.Stdout, "  "+c.Note); err != nil {
					return false, err
				}
			}
		}
	default:
		return false, clierr.New("usage_invalid_flags", "change plans support table, json or jsonl output")
	}
	if err != nil {
		return false, err
	}
	if app.DryRun || !changed {
		return false, nil
	}
	if yes {
		return true, nil
	}
	if !app.StdoutIsTTY || !stdinIsTTY() {
		return false, clierr.New("confirmation_required", "these changes require confirmation").WithHint("show this plan to the user, then rerun with --yes")
	}
	if _, err := fmt.Fprint(app.Stderr, "Apply these changes? [y/N]: "); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	// An incomplete line at EOF is not affirmative consent.
	return err == nil && strings.EqualFold(strings.TrimSpace(line), "y"), nil
}

// plannedFile holds an immutable snapshot, separate from the safe description.
// Use prepareFileChange, show Change in a changePlan, then Apply only after
// Confirm returns true. Remove means removing settings, not deleting the file.
type plannedFile struct {
	Change            fileChange
	original, updated []byte
	exists            bool
	mode              os.FileMode
}

// prepareFileChange performs no writes. validate parses the file's format;
// edit is a pure old-bytes -> new-bytes function. Missing files pass nil to
// edit. An existing empty file must still pass validate. Editors should return
// the original bytes for semantic no-ops to preserve formatting and comments.
func prepareFileChange(change fileChange, validate func([]byte) error, edit func([]byte) ([]byte, error)) (*plannedFile, error) {
	old, mode, exists, err := readPlanFile(change.File)
	if err != nil {
		return nil, err
	}
	if exists {
		if err := validate(old); err != nil {
			return nil, clierr.New("config_parse_error", change.File+" does not parse; fix it before retrying")
		}
	}
	updated, err := edit(bytes.Clone(old))
	if err != nil {
		return nil, err
	}
	if err := validate(updated); err != nil {
		return nil, clierr.New("config_parse_error", "proposed contents for "+change.File+" do not parse")
	}
	if bytes.Equal(old, updated) {
		change.Action = "none"
	} else if !exists {
		change.Action = "add"
	}
	return &plannedFile{Change: change, original: old, updated: bytes.Clone(updated), exists: exists, mode: mode}, nil
}

func readPlanFile(path string) ([]byte, os.FileMode, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0o600, false, nil
	}
	if err != nil {
		return nil, 0, false, planFileError(path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, false, clierr.New("config_invalid_plan", path+" must be a regular file")
	}
	b, err := os.ReadFile(path) // #nosec G304 -- caller-selected agent config path, checked as a regular file above
	if err != nil {
		return nil, 0, false, planFileError(path, err)
	}
	return b, info.Mode().Perm(), true, nil
}

// Apply refuses a stale snapshot, backs up existing bytes with exclusive
// creation, then replaces the file via a temporary file in the same directory.
// There is no cross-file transaction; callers must report any returned error.
func (f *plannedFile) Apply() (string, error) {
	if bytes.Equal(f.original, f.updated) {
		return "", nil
	}
	current, mode, exists, err := readPlanFile(f.Change.File)
	if err != nil {
		return "", err
	}
	if exists != f.exists || (exists && mode != f.mode) || !bytes.Equal(current, f.original) {
		return "", clierr.New("config_changed", f.Change.File+" changed after the plan was prepared; rerun to review a fresh plan")
	}
	dir := filepath.Dir(f.Change.File)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", planFileError(dir, err)
	}
	backup := ""
	if f.exists {
		backup = f.Change.File + ".bak-" + time.Now().UTC().Format("20060102T150405.000000000Z")
		b, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", planFileError(backup, err)
		}
		_, writeErr := b.Write(f.original)
		closeErr := b.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return backup, planFileError(backup, err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".bronto-change-*")
	if err != nil {
		return backup, planFileError(f.Change.File, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(f.mode); err != nil {
		_ = tmp.Close()
		return backup, planFileError(f.Change.File, err)
	}
	_, writeErr := tmp.Write(f.updated)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return backup, planFileError(f.Change.File, err)
	}
	if err := os.Rename(tmp.Name(), f.Change.File); err != nil {
		return backup, planFileError(f.Change.File, err)
	}
	return backup, nil
}

func planFileError(path string, err error) error {
	return clierr.New("config_io_error", fmt.Sprintf("could not read or write %s: %v", path, err))
}
