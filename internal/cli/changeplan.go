package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/spf13/cobra"
)

// fileChange is the public description of a proposed edit. Before, After and
// Note are summaries shown to the user, so callers must redact credentials.
type fileChange struct {
	File   string `json:"file"`
	Action string `json:"action"` // add, replace, remove, none
	Before string `json:"before"`
	After  string `json:"after"`
	Note   string `json:"note"`
}

type changePlan struct {
	Changes []fileChange `json:"changes"`
}

// Confirm always prints the complete plan, including under --quiet/--yes.
// A true result authorizes applying it; false means dry-run, no changes, or
// declined.
func (p changePlan) Confirm(cmd *cobra.Command, app *App, yes bool) (bool, error) {
	changed := false
	for i := range p.Changes {
		p.Changes[i].Note = strings.TrimSpace(p.Changes[i].Note)
	}
	for _, c := range p.Changes {
		switch c.Action {
		case "add", "replace", "remove":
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
			action := map[string]string{"add": "added", "replace": "changed (replaces your existing settings)", "remove": "removed", "none": "unchanged"}[c.Action]
			line := fmt.Sprintf("  %s: %s → %s\n", action, c.Before, c.After)
			if c.Before == "" {
				line = fmt.Sprintf("  %s: %s\n", action, c.After)
			}
			if _, err = fmt.Fprint(app.Stdout, line); err != nil {
				return false, err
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
		return false, clierr.New("usage_confirmation_required", "these changes require confirmation").WithHint("show this plan to the user, then rerun with --yes")
	}
	if _, err := fmt.Fprint(app.Stderr, "Apply these changes? [y/N]: "); err != nil {
		return false, err
	}
	line, err := readLineContext(cmd.Context(), cmd.InOrStdin())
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
	writeMode         os.FileMode // when set, the mode the file is written with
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
		b, name, err := createBackup(f.Change.File)
		backup = name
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
	writeMode := f.mode
	if f.writeMode != 0 {
		writeMode = f.writeMode
	}
	if err := tmp.Chmod(writeMode); err != nil {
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

// createBackup creates a new, exclusive backup file named after the current
// time. Two changes to one file within one clock tick (Windows' clock is
// coarse) would get the same name, so a taken name gets a numbered suffix.
func createBackup(file string) (*os.File, string, error) {
	stamp := file + ".bak-" + timeNow().UTC().Format("20060102T150405.000000000Z")
	for i := 0; ; i++ {
		name := stamp
		if i > 0 {
			name = fmt.Sprintf("%s-%d", stamp, i)
		}
		b, err := os.OpenFile(filepath.Clean(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil || !errors.Is(err, os.ErrExist) || i == 99 {
			return b, name, err
		}
	}
}

func planFileError(path string, err error) error {
	return clierr.New("config_io_error", fmt.Sprintf("could not read or write %s: %v", path, err))
}

// readLineContext is readLine that gives up when ctx ends (Ctrl-C), so a
// prompt doesn't block the interrupt: the read goes on in the background
// while the process exits (130, as for any interrupted run).
func readLineContext(ctx context.Context, r io.Reader) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := readLine(r)
		ch <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		return res.line, res.err
	}
}

// readLine reads one line of an answer a byte at a time, so a second prompt
// still gets what was typed after the first (a buffered reader would keep
// it). The error is io.EOF when the input ends before a newline.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				return string(line), nil
			}
			line = append(line, b[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}
