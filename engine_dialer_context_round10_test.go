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

// TestAuditDialerGenerationsInterleave exercises the ordering required by
// Engine.Destroy: unregister the old generation's token/maps before the native
// address can be reused, then a new engine at the same address registers with
// a fresh token, and the old token's cleanup cannot remove the new entries.
func TestAuditDialerGenerationsInterleave(t *testing.T) {
	const enginePtr = uintptr(0x6a17d040)
	oldDialer := Dialer(func(string, uint16) int { return -1 })
	oldUDPDialer := UDPDialer(func(string, uint16) (int, string, uint16, func()) {
		return -1, "", 0, nil
	})
	newDialer := Dialer(func(string, uint16) int { return -2 })
	newUDPDialer := UDPDialer(func(string, uint16) (int, string, uint16, func()) {
		return -2, "", 0, nil
	})

	oldToken := dialerContextForEngine(enginePtr)
	dialerAccess.Lock()
	dialerMap[oldToken] = oldDialer
	dialerAccess.Unlock()
	udpDialerAccess.Lock()
	udpDialerMap[oldToken] = oldUDPDialer
	udpDialerAccess.Unlock()

	// First engine Destroy begins: its generation is removed before the native
	// address is released.
	unregisterEngineDialers(enginePtr)
	if _, ok := dialerMap[oldToken]; ok {
		t.Fatal("old TCP dialer entry survived unregister")
	}
	if _, ok := udpDialerMap[oldToken]; ok {
		t.Fatal("old UDP dialer entry survived unregister")
	}

	// The native allocator reuses the address for engine B and registers its
	// dialer with a fresh token. Nothing the old generation does may touch it.
	newToken := dialerContextForEngine(enginePtr)
	if newToken == oldToken {
		t.Fatal("new engine at the reused address received the old token")
	}
	dialerAccess.Lock()
	dialerMap[newToken] = newDialer
	dialerAccess.Unlock()
	udpDialerAccess.Lock()
	udpDialerMap[newToken] = newUDPDialer
	udpDialerAccess.Unlock()

	if _, ok := dialerMap[newToken]; !ok {
		t.Fatal("new TCP dialer entry missing")
	}
	if _, ok := udpDialerMap[newToken]; !ok {
		t.Fatal("new UDP dialer entry missing")
	}

	// Cleanup of engine B (a separate generation) removes only B's entries.
	unregisterEngineDialers(enginePtr)
	if _, ok := dialerMap[newToken]; ok {
		t.Fatal("new TCP dialer entry survived its own unregister")
	}
	if _, ok := udpDialerMap[newToken]; ok {
		t.Fatal("new UDP dialer entry survived its own unregister")
	}
}
