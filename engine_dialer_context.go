package cronet

import (
	"sync"
	"sync/atomic"
)

// engineDialerContexts maps a native Engine pointer to a process-unique token
// that is passed to C++ as the custom dialer context.
//
// Native shutdown no longer waits for a blocked custom dialer callback. A late
// callback can therefore run after Cronet_Engine_Destroy; if the native engine
// allocation is reused by a new Engine, the old code (which keyed dialer maps
// directly by the engine pointer) could dispatch that callback to the new
// engine's dialer. A monotonic token is never reused and prevents that.
var engineDialerContexts sync.Map

var nextEngineDialerContext atomic.Uint64

func dialerContextForEngine(ptr uintptr) uintptr {
	if value, ok := engineDialerContexts.Load(ptr); ok {
		return value.(uintptr)
	}
	token := uintptr(nextEngineDialerContext.Add(1))
	if token == 0 {
		token = uintptr(nextEngineDialerContext.Add(1))
	}
	actual, _ := engineDialerContexts.LoadOrStore(ptr, token)
	return actual.(uintptr)
}

func releaseDialerContext(ptr uintptr) (uintptr, bool) {
	value, ok := engineDialerContexts.LoadAndDelete(ptr)
	if !ok {
		return 0, false
	}
	return value.(uintptr), true
}

// unregisterEngineDialers removes this engine generation's dialer entries.
// It MUST run before the native engine address is freed: once the address is
// reusable, a new Engine may register its own (fresh-token) dialer there and a
// later pointer-keyed cleanup would delete the new engine's entries.
func unregisterEngineDialers(ptr uintptr) {
	context, ok := releaseDialerContext(ptr)
	if !ok {
		return
	}
	dialerAccess.Lock()
	delete(dialerMap, context)
	dialerAccess.Unlock()
	udpDialerAccess.Lock()
	delete(udpDialerMap, context)
	udpDialerAccess.Unlock()
}
