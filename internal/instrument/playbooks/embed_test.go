package playbooks

import (
	"regexp"
	"strings"
	"testing"
)

// OpenTelemetry Python SDK 1.46 moved LoggingHandler out of
// opentelemetry.sdk._logs into opentelemetry-instrumentation-logging. An
// agent told only "LoggingHandler from opentelemetry.sdk._logs" writes an
// import that fails with a current SDK, so the export rules must name the new
// home, and any playbook line that shows the old import must name the SDK
// version it applies to.
func TestPythonLoggingHandlerImport(t *testing.T) {
	common, err := Get(CommonName)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"from opentelemetry.instrumentation.logging.handler import LoggingHandler",
		"opentelemetry-instrumentation-logging",
		"SDK 1.46",
	} {
		if !strings.Contains(common, want) {
			t.Errorf("_common.md lacks %q", want)
		}
	}

	oldImport := regexp.MustCompile(`LoggingHandler[^\n]*opentelemetry\.sdk\._logs|opentelemetry\.sdk\._logs[^\n]*LoggingHandler`)
	for _, name := range append(Names(), CommonName) {
		text, err := Get(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(text, "\n") {
			if oldImport.MatchString(line) && !strings.Contains(line, "1.45") && !strings.Contains(line, "1.46") {
				t.Errorf("%s.md shows the pre-1.46 LoggingHandler import without naming the SDK version it applies to: %s", name, line)
			}
		}
	}
}
