package main

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/cli"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/instrument"
)

func TestExitStatusNilErrIsZeroNoRender(t *testing.T) {
	code, render := exitStatus(context.Background(), nil)
	if code != 0 || render {
		t.Fatalf("exitStatus(nil, nil) = (%d, %v), want (0, false)", code, render)
	}
}

func TestExitStatusCanceledContextIs130NoRender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wrapped := &url.Error{Op: "Get", URL: "http://example.com", Err: context.Canceled}
	code, render := exitStatus(ctx, wrapped)
	if code != 130 || render {
		t.Fatalf("exitStatus(canceled, wrapped) = (%d, %v), want (130, false)", code, render)
	}
}

func TestExitStatusContextCanceledErrorIs130NoRender(t *testing.T) {
	wrapped := &url.Error{Op: "Get", URL: "http://example.com", Err: context.Canceled}
	code, render := exitStatus(context.Background(), wrapped)
	if code != 130 || render {
		t.Fatalf("exitStatus(live, context.Canceled err) = (%d, %v), want (130, false)", code, render)
	}
}

func TestExitStatusPlainErrorLiveContextIsOneRender(t *testing.T) {
	code, render := exitStatus(context.Background(), errors.New("boom"))
	if code != 1 || !render {
		t.Fatalf("exitStatus(live, plain error) = (%d, %v), want (1, true)", code, render)
	}
}

func TestExitStatusUsageErrorIsTwoRender(t *testing.T) {
	err := clierr.New("usage_invalid_flag", "bad flag")
	code, render := exitStatus(context.Background(), err)
	if code != 2 || !render {
		t.Fatalf("exitStatus(live, usage error) = (%d, %v), want (2, true)", code, render)
	}
}

// TestExitStatusPluginExitPassesCodeThroughUnrendered pins the exec-plugin
// exit-code contract: a plugin's own exit code passes through verbatim,
// with no clierr rendering (the plugin already wrote its own output).
func TestExitStatusPluginExitPassesCodeThroughUnrendered(t *testing.T) {
	code, render := exitStatus(context.Background(), &cli.PluginExit{Code: 7})
	if code != 7 || render {
		t.Fatalf("exitStatus(live, PluginExit{7}) = (%d, %v), want (7, false)", code, render)
	}
}

// TestExitStatusStatusExitIsUnrendered pins setup verify's check mode: the
// report is printed already, so 7 (needs attention) and 6 (no data) pass
// through without an error envelope.
func TestExitStatusStatusExitIsUnrendered(t *testing.T) {
	for _, c := range []int{instrument.ExitNeedsAttention, instrument.ExitNoData} {
		code, render := exitStatus(context.Background(), &cli.StatusExit{Code: c, Status: "x"})
		if code != c || render {
			t.Fatalf("exitStatus(StatusExit{%d}) = (%d, %v), want (%d, false)", c, code, render, c)
		}
	}
	if got := errorType(context.Background(), &cli.StatusExit{Code: 6, Status: "no_data"}); got != "status_no_data" {
		t.Errorf("errorType = %q", got)
	}
	if got := errorType(context.Background(), &cli.StatusExit{Code: 7, Status: "needs_attention"}); got != "status_needs_attention" {
		t.Errorf("errorType = %q", got)
	}
}

// TestExitStatusShutdownErrorRendersAfterInterrupt pins that a failure in
// the clean-up after Ctrl-C (send's final flush) is reported with its own
// exit code, not swallowed into a silent 130.
func TestExitStatusShutdownErrorRendersAfterInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := &cli.ShutdownError{Err: clierr.New("network_error", "connection refused")}
	code, render := exitStatus(ctx, err)
	if code != 1 || !render {
		t.Fatalf("exitStatus(canceled, ShutdownError) = (%d, %v), want (1, true)", code, render)
	}
	if got := errorType(ctx, err); got != "network_error" {
		t.Fatalf("errorType = %q, want network_error", got)
	}
	// A plain cancellation error is still the silent 130.
	if code, render := exitStatus(ctx, context.Canceled); code != 130 || render {
		t.Fatalf("exitStatus(canceled, context.Canceled) = (%d, %v), want (130, false)", code, render)
	}
}
