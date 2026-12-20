//go:build !with_purego

package cronet

import (
	"testing"
	"time"
)

func waitDialerCellGone(t *testing.T, token uintptr) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := dialerContextCells.Load(token); !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("dialer context cell for token %d was not released", token)
}

// TestAuditRemoveLastDialerReleasesCgoContextBeforeStart covers the
// SetDialer(non-nil) -> SetDialer(nil) -> successful StartWithParams path. The
// last dialer is removed before Start, so native has no factory and will not
// invoke idle; the Go side must clear idle registration and still release the
// C context cell when the Engine is destroyed.
func TestAuditRemoveLastDialerReleasesCgoContextBeforeStart(t *testing.T) {
	engine := NewEngine()
	engine.SetDialer(func(string, uint16) int { return -104 })
	value, ok := engineDialerContexts.Load(engine.ptr)
	if !ok {
		t.Fatal("dialer token missing after SetDialer")
	}
	token := value.(uintptr)
	engine.SetDialer(nil)
	if _, ok := dialerIdleRegistered.Load(token); ok {
		t.Fatal("idle registration must be cleared when the last dialer is removed")
	}
	params := NewEngineParams()
	params.SetEnableCheckResult(false)
	if result := engine.StartWithParams(params); result != ResultSuccess {
		t.Fatalf("StartWithParams after removing all dialers: %v", result)
	}
	params.Destroy()
	engine.Destroy()
	waitDialerCellGone(t, token)
}

// TestAuditRemoveOneDialerKeepsOtherDialerContext verifies removing only TCP
// while UDP remains does not clear idle or free the shared context cell.
func TestAuditRemoveOneDialerKeepsOtherDialerContext(t *testing.T) {
	engine := NewEngine()
	engine.SetDialer(func(string, uint16) int { return -104 })
	engine.SetUDPDialer(func(string, uint16) (int, string, uint16, func()) {
		return -104, "", 0, nil
	})
	value, ok := engineDialerContexts.Load(engine.ptr)
	if !ok {
		t.Fatal("dialer token missing")
	}
	token := value.(uintptr)
	engine.SetDialer(nil)
	if _, ok := dialerContextCells.Load(token); !ok {
		t.Fatal("shared context cell freed while UDP dialer remains")
	}
	udpDialerAccess.RLock()
	_, hasUDP := udpDialerMap[token]
	udpDialerAccess.RUnlock()
	if !hasUDP {
		t.Fatal("UDP dialer map entry unexpectedly removed")
	}
	engine.SetUDPDialer(nil)
	engine.Destroy()
	waitDialerCellGone(t, token)
}

// TestAuditNeverStartedEngineDestroyReleasesCgoContext covers Engine.Destroy
// immediately after setting a dialer without StartWithParams. On a new native
// library the destructor posts the idle callback asynchronously; on an older
// library legacy Destroy waits and Go frees the cell after native destroy.
func TestAuditNeverStartedEngineDestroyReleasesCgoContext(t *testing.T) {
	engine := NewEngine()
	engine.SetDialer(func(string, uint16) int { return -104 })
	value, ok := engineDialerContexts.Load(engine.ptr)
	if !ok {
		t.Fatal("dialer token missing")
	}
	token := value.(uintptr)
	engine.Destroy()
	waitDialerCellGone(t, token)
}
