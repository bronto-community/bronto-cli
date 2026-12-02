package cli

import (
	"fmt"

	"github.com/bronto-community/bronto-cli/internal/output"
)

// onboardingOutput follows the same terminal/pipe rule as change plans.
func onboardingOutput(app *App, value any, text string) error {
	format, err := app.DetectFormat(false)
	if err != nil {
		return err
	}
	if format == output.FormatTable {
		_, err = fmt.Fprintln(app.Stdout, text)
		return err
	}
	p, err := app.Printer(false)
	if err != nil {
		return err
	}
	return p.PrintJSON(value)
}
