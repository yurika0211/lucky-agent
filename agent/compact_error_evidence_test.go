package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

func TestRequiredCompactIdentifiersDistinguishDiagnosticsFromToolData(t *testing.T) {
	const source = "File: /src/sync.ts\nSize: 900 bytes\nShowing from line 7, max 4 lines\n\n"
	const log = "File: /logs/run.log\nSize: 900 bytes\nShowing from line 7, max 4 lines\n\n"
	for _, tc := range []struct {
		name, tool, header, line string
		required                 bool
	}{
		{"source field", "file_read", source, "7| return {failed: 0}", false},
		{"source status setter", "file_read", source, "8| sync.setStatus('error')", false},
		{"numbered log record", "file_read", log, "7| ERROR: could not resolve status", true},
		{"failed file read", "file_read", "", "error: read attempt failed", true},
		{"unknown file format", "file_read", "", "8| proxy failed to start", true},
		{"metric description", "terminal", "", "# HELP requests_failed Number of requests ending in error", false},
		{"zero failures", "terminal", "", "sync: 7 transferred, 0 failed", false},
		{"positive failures", "terminal", "", "sync: 7 transferred, 1 failed", true},
		{"mixed result", "terminal", "", "0 failed; error: disk full", true},
		{"zero is an identifier", "terminal", "", "worker 0 failed to sync", true},
		{"process exit", "terminal", "", "exit status 2", true},
		{"structured status", "terminal", "", "- status error dur 11 sid 324151", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := []provider.Message{{Role: "tool", Name: tc.tool, Content: tc.header + tc.line}}
			got := requiredCompactIdentifiers(source)
			if slices.Contains(got, tc.line) != tc.required {
				t.Errorf("want required=%v for %q, got %q", tc.required, tc.line, got)
			}
		})
	}

	t.Run("path inside source data", func(t *testing.T) {
		data := []provider.Message{{Role: "tool", Name: "file_read", Content: source + "7| // error examples in /src/testdata/cases"}}
		if got := requiredCompactIdentifiers(data); !slices.Contains(got, "/src/testdata/cases") {
			t.Errorf("lost path in a source listing: %q", got)
		}
	})
}

func TestCompactEvidencePrioritizesActionableIdentifiers(t *testing.T) {
	var log strings.Builder
	for i := 0; i < maxCompactIdentifiers; i++ {
		fmt.Fprintf(&log, "ERROR {\"index\":%d,\"message\":%q}\n", i, strings.Repeat("detail ", 32))
	}
	// The exact same prefix is also a full diagnostic later in the log.
	full := "fatal: " + strings.Repeat("x", maxCompactErrorHeadRunes-len("fatal: "))
	fmt.Fprintf(&log, "%s extra details\n%s\n", full, full)
	log.WriteString("/src/Worker.go\nhttps://example.invalid/check\n$ git diff --stat\nfatal: queue unavailable\n")
	messages := []provider.Message{{Role: "tool", Name: "terminal", Content: log.String()}}
	evidence := compactEvidenceBlock(messages)
	lines := strings.Split(evidence, "\n- ")[1:]
	if len(lines) > maxCompactIdentifiers {
		t.Fatalf("evidence exceeded its budget: %d", len(lines))
	}
	for _, want := range []string{"/src/Worker.go", "https://example.invalid/check", "git diff --stat", "fatal: queue unavailable", full} {
		if !slices.Contains(lines, want) {
			t.Errorf("evidence lost %q behind clipped errors", want)
		}
	}
}

func TestCompactEvidenceDistinguishesStackMarkersFromDiagnostics(t *testing.T) {
	messages := []provider.Message{{Role: "tool", Name: "terminal", Content: strings.Join([]string{
		"Traceback (most recent call last):",
		"panic(err)",
		"panic: failed to open /src/Worker.go",
		"exit status 2",
		"error: " + strings.Repeat("界", maxCompactErrorHeadRunes),
	}, "\n")}}
	got := requiredCompactIdentifiers(messages)
	for _, noise := range []string{"Traceback (most recent call last):", "panic(err"} {
		if slices.Contains(got, noise) {
			t.Errorf("stack marker %q was recorded as a diagnostic", noise)
		}
	}
	for _, want := range []string{"panic: failed to open /src/Worker.go", "/src/Worker.go", "exit status 2", "error: " + strings.Repeat("界", maxCompactErrorHeadRunes-7)} {
		if !slices.Contains(got, want) {
			t.Errorf("diagnostic %q was lost despite spare capacity", want)
		}
	}
}

func TestCompactEvidenceOverflowRetainsRecentDiagnosticAndReproduction(t *testing.T) {
	var log strings.Builder
	for i := 0; i < maxCompactIdentifiers; i++ {
		fmt.Fprintf(&log, "error: earlier attempt %d\n", i)
	}
	log.WriteString("/src/Worker.go\nhttps://example.invalid/check\n$ git diff --stat\nfatal: worker unavailable\n")
	evidence := compactEvidenceBlock([]provider.Message{{Role: "tool", Name: "terminal", Content: log.String()}})
	if count := strings.Count(evidence, "\n- "); count != maxCompactIdentifiers {
		t.Fatalf("expected full evidence budget, got %d", count)
	}
	for _, want := range []string{"/src/Worker.go", "https://example.invalid/check", "git diff --stat", "fatal: worker unavailable"} {
		if !strings.Contains(evidence, want) {
			t.Errorf("evidence displaced %q", want)
		}
	}
}
