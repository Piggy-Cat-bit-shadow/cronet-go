//go:build with_purego

package cronet

import "testing"

// The purego binding dispatches the native dialer callbacks through global
// maps keyed by the Engine's generation token (not its reusable native
// pointer). These maps were never covered: a missing entry makes every custom
// dial fail with -104, and a stale entry after Destroy keeps the user's dialer
// alive. The native Engine is not asked to dial here.
func TestRound9PuregoDialerMapLifecycle(t *testing.T) {
	engine := NewEngine()
	params := NewEngineParams()
	params.SetEnableQuic(false)

	dialer := Dialer(func(string, uint16) int { return -104 })
	udpDialer := UDPDialer(func(string, uint16) (int, string, uint16, func()) {
		return -104, "", 0, nil
	})
	engine.SetDialer(dialer)
	engine.SetUDPDialer(udpDialer)

	engineToken, tokenPresent := registeredDialerToken(engine.ptr)
	if !tokenPresent || engineToken == 0 {
		t.Fatal("SetDialer did not register a dialer generation token for the Engine")
	}
	dialerAccess.RLock()
	storedDialer := dialerMap[engineToken]
	dialerAccess.RUnlock()
	if storedDialer == nil {
		t.Fatal("SetDialer did not register a dialer for the Engine")
	}
	udpDialerAccess.RLock()
	storedUDPDialer := udpDialerMap[engineToken]
	udpDialerAccess.RUnlock()
	if storedUDPDialer == nil {
		t.Fatal("SetUDPDialer did not register a dialer for the Engine")
	}
	if result := engine.StartWithParams(params); result != ResultSuccess {
		params.Destroy()
		engine.Destroy()
		t.Fatalf("StartWithParams = %v", result)
	}
	params.Destroy()
	engine.Shutdown()
	engine.Destroy()

	dialerAccess.RLock()
	_, dialerPresent := dialerMap[engineToken]
	dialerAccess.RUnlock()
	udpDialerAccess.RLock()
	_, udpDialerPresent := udpDialerMap[engineToken]
	udpDialerAccess.RUnlock()
	if dialerPresent || udpDialerPresent {
		t.Fatalf("Destroy left registered dialers: dialer=%v udp=%v", dialerPresent, udpDialerPresent)
	}
	if _, ok := registeredDialerToken(engine.ptr); ok {
		t.Fatal("Destroy left the engine's dialer generation token registered")
	}

	// nil clears an already registered entry even before the engine is started.
	engine2 := NewEngine()
	defer engine2.Destroy()
	engine2.SetDialer(dialer)
	engine2.SetUDPDialer(udpDialer)
	engine2.SetDialer(nil)
	engine2.SetUDPDialer(nil)
	engine2Token, engine2TokenPresent := registeredDialerToken(engine2.ptr)
	if !engine2TokenPresent || engine2Token == 0 {
		t.Fatal("SetDialer(nil)/SetUDPDialer(nil) lost the Engine generation token needed for map checks")
	}
	dialerAccess.RLock()
	_, dialerPresent = dialerMap[engine2Token]
	dialerAccess.RUnlock()
	udpDialerAccess.RLock()
	_, udpDialerPresent = udpDialerMap[engine2Token]
	udpDialerAccess.RUnlock()
	if dialerPresent || udpDialerPresent {
		t.Fatalf("SetDialer(nil)/SetUDPDialer(nil) left registered entries: dialer=%v udp=%v", dialerPresent, udpDialerPresent)
	}
}
