package agent

import (
	"context"
	"strings"
	"testing"
)

func TestParseIntentRoute(t *testing.T) {
	tests := []struct {
		name       string
		in         string
		want       RequestProfile
		confidence *float64
		reason     string
	}{
		{"json with confidence", `{"profile":"code_task","confidence":0.42}`, RequestProfileCodeTask, ptrFloat(0.42), ""},
		{"json without confidence", `{"profile":"code_task"}`, RequestProfileCodeTask, nil, ""},
		{"fenced", "```json\n{\"profile\":\"tool_task\",\"confidence\":0.8}\n```", RequestProfileToolTask, ptrFloat(0.8), ""},
		{"extra", `result: {"profile":"chat","confidence":1}`, RequestProfileChat, ptrFloat(1), ""},
		{"invalid profile", `{"profile":"unknown","confidence":0.5}`, "", nil, "invalid_profile"},
		{"long_task", `{"profile":"long_task","confidence":0.7}`, RequestProfileLongTask, ptrFloat(0.7), ""},
		{"missing profile", `{"confidence":0.5}`, "", nil, "invalid_profile"},
		{"confidence above range", `{"profile":"chat","confidence":1.5}`, "", nil, "invalid_confidence"},
		{"confidence below range", `{"profile":"chat","confidence":-0.1}`, "", nil, "invalid_confidence"},
		{"quoted confidence", `{"profile":"chat","confidence":"0.9"}`, RequestProfileChat, ptrFloat(0.9), ""},
		{"percent confidence", `{"profile":"chat","confidence":90}`, "", nil, "invalid_confidence"},
		{"worded confidence", `{"profile":"chat","confidence":"high"}`, RequestProfileChat, nil, ""},
		{"null confidence", `{"profile":"chat","confidence":null}`, RequestProfileChat, nil, ""},
		{"not json", `sorry, I cannot classify this`, "", nil, "invalid_json"},
		{"empty", "", "", nil, "invalid_json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseIntentRoute(tt.in)
			if got.Profile != tt.want || got.Reason != tt.reason {
				t.Fatalf("parseIntentRoute(%q) = %+v, want profile %q reason %q", tt.in, got, tt.want, tt.reason)
			}
			switch {
			case tt.confidence == nil && got.Confidence != nil:
				t.Fatalf("confidence = %v, want nil", *got.Confidence)
			case tt.confidence != nil && got.Confidence == nil:
				t.Fatalf("confidence = nil, want %v", *tt.confidence)
			case tt.confidence != nil && *got.Confidence != *tt.confidence:
				t.Fatalf("confidence = %v, want %v", *got.Confidence, *tt.confidence)
			}
		})
	}
}

func ptrFloat(v float64) *float64 { return &v }

// The model's own rating must survive into the decision: two replies that
// differ only in confidence must not collapse to one number.
func TestModelConfidenceIsNotAConstant(t *testing.T) {
	decide := func(t *testing.T, reply string) RequestProfileDecision {
		t.Helper()
		a, cfg, _ := intentModelHarness(t, modelReply(reply))
		return a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "这段日志和预期不一致"}, cfg, providerSnapshot{provider: a.provider})
	}
	low := decide(t, `{"profile":"chat","confidence":0.2}`)
	high := decide(t, `{"profile":"chat","confidence":0.95}`)
	if low.Source != intentModelSource || high.Source != intentModelSource {
		t.Fatalf("sources = %q %q, want %q", low.Source, high.Source, intentModelSource)
	}
	if low.Confidence == high.Confidence {
		t.Fatalf("confidence identical for rated replies: %v and %v", low.Confidence, high.Confidence)
	}
	if low.Confidence != 0.2 || high.Confidence != 0.95 {
		t.Fatalf("confidence = %v and %v, want 0.2 and 0.95", low.Confidence, high.Confidence)
	}
}

// A model that answers without a rating keeps its profile but must not inherit
// a default constant, and the source has to say so.
func TestModelWithoutConfidenceIsMarked(t *testing.T) {
	a, cfg, _ := intentModelHarness(t, modelReply(`{"profile":"chat"}`))
	got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "这段日志和预期不一致"}, cfg, providerSnapshot{provider: a.provider})
	if got.Profile != RequestProfileChat || got.Source != intentModelNoConfidenceSource {
		t.Fatalf("decision = %+v, want chat from %q", got, intentModelNoConfidenceSource)
	}
	if got.Confidence != 0 {
		t.Fatalf("confidence = %v, want 0 (unknown)", got.Confidence)
	}
}

// An out-of-range rating rejects the whole reply, because the profile and the
// rating come from the same answer.
func TestModelConfidenceOutOfRangeFallsBack(t *testing.T) {
	for _, reply := range []string{`{"profile":"chat","confidence":1.5}`, `{"profile":"chat","confidence":-0.1}`} {
		a, cfg, _ := intentModelHarness(t, modelReply(reply))
		got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "运行测试并修复失败"}, cfg, providerSnapshot{provider: a.provider})
		if !strings.HasPrefix(got.Source, intentFallbackSourcePrefix) {
			t.Fatalf("reply %s: source = %q, want %q prefix", reply, got.Source, intentFallbackSourcePrefix)
		}
		if got.Profile != RequestProfileCodeTask {
			t.Fatalf("reply %s: profile = %q, want keyword code_task", reply, got.Profile)
		}
		if got.Confidence == 0.9 {
			t.Fatalf("reply %s: confidence fell back to the old constant", reply)
		}
	}
}
