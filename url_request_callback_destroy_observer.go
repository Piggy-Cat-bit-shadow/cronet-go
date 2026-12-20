package cronet

import "sync/atomic"

// urlRequestCallbackDestroyObserver is a test-only hook that records calls
// made by URLRequestCallback.Destroy immediately before the native stub is
// released. Tests use it to prove that RoundTripper owns exactly one native
// destruction per callback, rather than merely emptying the Go registry.
var urlRequestCallbackDestroyObserver atomic.Pointer[func(uintptr)]

func observeURLRequestCallbackDestroy(ptr uintptr) {
	if observer := urlRequestCallbackDestroyObserver.Load(); observer != nil {
		(*observer)(ptr)
	}
}
