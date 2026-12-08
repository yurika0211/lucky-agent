package agent

import (
	"testing"
	"time"
)

func TestIntentRouterTimeoutFromEnv(t *testing.T) {
	t.Setenv(intentRouterTimeoutEnv, "")
	if got := intentRouterTimeoutFromEnv(); got != defaultIntentRouterTimeout {
		t.Fatalf("default = %v, want %v", got, defaultIntentRouterTimeout)
	}
	t.Setenv(intentRouterTimeoutEnv, "2500")
	if got := intentRouterTimeoutFromEnv(); got != 2500*time.Millisecond {
		t.Fatalf("override = %v, want 2.5s", got)
	}
	for _, raw := range []string{"0", "-5", "abc", "1.5"} {
		t.Setenv(intentRouterTimeoutEnv, raw)
		if got := intentRouterTimeoutFromEnv(); got != defaultIntentRouterTimeout {
			t.Fatalf("%q = %v, want the default", raw, got)
		}
	}
}

// A run of fallbacks is one warning, not one log line per turn, and a single
// success clears the run.
func TestIntentFallbackStreakWarnsAndResets(t *testing.T) {
	a, _, _ := foregroundHarness(t)
	for i := 1; i <= intentFallbackWarnStreak*2; i++ {
		a.recordIntentRoute("fallback_timeout", time.Second, 0)
		if got := a.intentFallbackStreak.Load(); got != int64(i) {
			t.Fatalf("streak = %d, want %d", got, i)
		}
	}
	a.recordIntentRoute("model", time.Second, 0)
	if got := a.intentFallbackStreak.Load(); got != 0 {
		t.Fatalf("streak after success = %d, want 0", got)
	}
	a.recordIntentRoute("cache_hit", 0, 0)
	if got := a.intentFallbackStreak.Load(); got != 0 {
		t.Fatalf("cache_hit must not start a streak: %d", got)
	}
	for _, result := range []string{"fallback_error", "fallback_invalid", "fallback_confidence", "fallback_canceled", "fallback_empty"} {
		a.recordIntentRoute(result, time.Second, 0)
	}
	if got := a.intentFallbackStreak.Load(); got != 5 {
		t.Fatalf("streak = %d, want 5", got)
	}
}
