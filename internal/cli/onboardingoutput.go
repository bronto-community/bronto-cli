package cli

import (
	"encoding/json"
	"fmt"

	"github.com/bronto-community/bronto-cli/internal/output"
)

// onboardingOutput prints text on a terminal and value as JSON otherwise,
// like change plans. --fields goes through the shared printer either way.
func onboardingOutput(app *App, value any, text string) error {
	format, err := app.DetectFormat(false)
	if err != nil {
		return err
	}
	if format == output.FormatTable && len(app.FieldFilter) == 0 && !app.ListFieldsOnly {
		_, err = fmt.Fprintln(app.Stdout, text)
		return err
	}
	// The printer filters fields on maps and slices of maps, not structs.
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var rows any
	if err := json.Unmarshal(b, &rows); err != nil {
		return err
	}
	p, err := app.Printer(false)
	if err != nil {
		return err
	}
	return p.PrintJSON(rows)
}
