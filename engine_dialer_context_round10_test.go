package cronet

import "testing"

// TestAuditDialerContextTokensAreNeverReused exercises the Go side of the
// Round10 orphaned-dialer fix: after an engine pointer is released, a new
// engine reusing that pointer must receive a fresh context token so a late
// callback from the old engine cannot resolve the new engine's dialer.
func TestAuditDialerContextTokensAreNeverReused(t *testing.T) {
	const fakeEngine1 = uintptr(0x6a17d010)
	const fakeEngine2 = uintptr(0x6a17d020)
	first := dialerContextForEngine(fakeEngine1)
	if again := dialerContextForEngine(fakeEngine1); again != first {
		t.Fatalf("same engine ptr got different contexts: %#x vs %#x", first, again)
	}
	other := dialerContextForEngine(fakeEngine2)
	if other == first {
		t.Fatalf("different engines share a dialer context: %#x", first)
	}
	if token, ok := releaseDialerContext(fakeEngine1); !ok || token != first {
		t.Fatalf("release returned (%#x,%v), want (%#x,true)", token, ok, first)
	}
	second := dialerContextForEngine(fakeEngine1)
	if second == first {
		t.Fatalf("reused engine ptr received the old dialer context: %#x", second)
	}
	releaseDialerContext(fakeEngine1)
	releaseDialerContext(fakeEngine2)
}
