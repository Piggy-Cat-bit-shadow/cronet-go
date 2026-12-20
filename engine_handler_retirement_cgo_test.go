//go:build !with_purego

package cronet

import "testing"

type round15MockEngineHandler struct {
	name string
}

func (*round15MockEngineHandler) StartWithParams(Engine, EngineParams) Result { return ResultSuccess }
func (*round15MockEngineHandler) StartNetLogToFile(Engine, string, bool) bool { return false }
func (*round15MockEngineHandler) StopNetLog(Engine)                           {}
func (*round15MockEngineHandler) Shutdown(Engine) Result                      { return ResultSuccess }
func (h *round15MockEngineHandler) GetVersionString(Engine) string            { return h.name }
func (h *round15MockEngineHandler) GetDefaultUserAgent(Engine) string         { return h.name }
func (*round15MockEngineHandler) AddRequestFinishedListener(Engine, URLRequestFinishedInfoListener, Executor) {
}
func (*round15MockEngineHandler) RemoveRequestFinishedListener(Engine, URLRequestFinishedInfoListener) {
}

func TestRound15MockEngineHandlerRetiredBeforeNativeAddressRelease(t *testing.T) {
	oldHandler := &round15MockEngineHandler{name: "old"}
	newHandler := &round15MockEngineHandler{name: "new"}
	engine := NewEngineWith(oldHandler)
	ptr := engine.ptr
	if ptr == 0 {
		t.Fatal("NewEngineWith returned a zero Engine pointer")
	}
	var hookCalls int
	afterEngineNativeDestroyForTesting = func(destroyed Engine) {
		hookCalls++
		if destroyed.ptr != ptr {
			t.Errorf("post-native-destroy hook engine=%#x, want %#x", destroyed.ptr, ptr)
		}
		engineHandlerAccess.RLock()
		current := engineHandlerMap[ptr]
		engineHandlerAccess.RUnlock()
		if current != nil {
			t.Errorf("old mock handler is still registered at native address release: %T", current)
		}
		// The native allocator may now reuse the freed address for a new
		// NewEngineWith. Model that registration in the hook: the old
		// generation's remaining Destroy work must not delete it.
		engineHandlerAccess.Lock()
		engineHandlerMap[ptr] = newHandler
		engineHandlerAccess.Unlock()
	}
	t.Cleanup(func() {
		afterEngineNativeDestroyForTesting = nil
		engineHandlerAccess.Lock()
		delete(engineHandlerMap, ptr)
		engineHandlerAccess.Unlock()
	})
	engine.Destroy()
	if hookCalls != 1 {
		t.Fatalf("post-native-destroy hook calls = %d, want 1", hookCalls)
	}
	engineHandlerAccess.RLock()
	current := engineHandlerMap[ptr]
	engineHandlerAccess.RUnlock()
	if current != newHandler {
		t.Fatalf("old generation Destroy removed/overwrote the new generation's handler: got %T want %T", current, newHandler)
	}
}
