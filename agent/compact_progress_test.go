package agent

import "testing"

func TestCompactDisplayReportsPrecomputedLocalSummary(t *testing.T) {
	for _, tt := range []struct {
		source string
		want   string
	}{
		{"local", "Context compressed (local)"},
		{"precomputed:local", "Context compressed (local)"},
		{"precomputed:local+repaired", "Context compressed (local)"},
		{"local-mapreduce+repaired", "Context compressed (local)"},
		{"precomputed:local-mapreduce", "Context compressed (local)"},
		{"precomputed:llm", "Context auto-compressed"},
		{"precomputed:mapreduce", "Context compressed (map-reduce)"},
	} {
		t.Run(tt.source, func(t *testing.T) {
			display := CompactDisplay(&CompactSessionResult{Trigger: "auto", SummarySource: tt.source})
			if got := display["title"]; got != tt.want {
				t.Fatalf("title = %q, want %q", got, tt.want)
			}
		})
	}
}
