//go:build with_purego && (386 || arm || mipsle)

package cronet

import (
	"sync"
	"sync/atomic"

	"github.com/sagernet/cronet-go/internal/cronet"

	"github.com/ebitengine/purego"
)

type urlRequestCallbackEntry struct {
	handler   URLRequestCallbackHandler
	destroyed atomic.Bool
}

var (
	urlRequestCallbackAccess sync.RWMutex
	urlRequestCallbackMap    map[uintptr]*urlRequestCallbackEntry

	urlRequestCallbackOnRedirectReceived uintptr
	urlRequestCallbackOnResponseStarted  uintptr
	urlRequestCallbackOnReadCompleted    uintptr
	urlRequestCallbackOnSucceeded        uintptr
	urlRequestCallbackOnFailed           uintptr
	urlRequestCallbackOnCanceled         uintptr
)

func init() {
	urlRequestCallbackMap = make(map[uintptr]*urlRequestCallbackEntry)

	urlRequestCallbackOnRedirectReceived = purego.NewCallback(onRedirectReceivedCallback)
	urlRequestCallbackOnResponseStarted = purego.NewCallback(onResponseStartedCallback)
	urlRequestCallbackOnReadCompleted = purego.NewCallback(onReadCompletedCallback)
	urlRequestCallbackOnSucceeded = purego.NewCallback(onSucceededCallback)
	urlRequestCallbackOnFailed = purego.NewCallback(onFailedCallback)
	urlRequestCallbackOnCanceled = purego.NewCallback(onCanceledCallback)
}

func urlRequestCallbackEntryFor(self uintptr) *urlRequestCallbackEntry {
	urlRequestCallbackAccess.RLock()
	entry := urlRequestCallbackMap[self]
	urlRequestCallbackAccess.RUnlock()
	if entry == nil || entry.destroyed.Load() {
		return nil
	}
	return entry
}

func instanceOfURLRequestCallback(self uintptr) URLRequestCallbackHandler {
	entry := urlRequestCallbackEntryFor(self)
	if entry == nil {
		return nil
	}
	return entry.handler
}

func onRedirectReceivedCallback(self, request, info, newLocationUrl uintptr) uintptr {
	handler := instanceOfURLRequestCallback(self)
	if handler == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	handler.OnRedirectReceived(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
		cronet.GoString(newLocationUrl),
	)
	return 0
}

func onResponseStartedCallback(self, request, info uintptr) uintptr {
	handler := instanceOfURLRequestCallback(self)
	if handler == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	handler.OnResponseStarted(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
	)
	return 0
}

// On 32-bit platforms, uint64 is passed as two 32-bit values (low, high) on the stack
func onReadCompletedCallback(self, request, info, buffer, bytesReadLow, bytesReadHigh uintptr) uintptr {
	handler := instanceOfURLRequestCallback(self)
	if handler == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	bytesRead := uint64(bytesReadLow) | (uint64(bytesReadHigh) << 32)
	handler.OnReadCompleted(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
		Buffer{buffer},
		int64(bytesRead),
	)
	return 0
}

func onSucceededCallback(self, request, info uintptr) uintptr {
	entry := urlRequestCallbackEntryFor(self)
	if entry == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	entry.handler.OnSucceeded(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
	)
	// Terminal callback - safe to cleanup
	cleanupURLRequestCallback(self, entry)
	return 0
}

func onFailedCallback(self, request, info, err uintptr) uintptr {
	entry := urlRequestCallbackEntryFor(self)
	if entry == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	entry.handler.OnFailed(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
		Error{err},
	)
	// Terminal callback - safe to cleanup
	cleanupURLRequestCallback(self, entry)
	return 0
}

func onCanceledCallback(self, request, info uintptr) uintptr {
	entry := urlRequestCallbackEntryFor(self)
	if entry == nil {
		return 0 // Post-destroy callback, silently ignore
	}
	entry.handler.OnCanceled(
		URLRequestCallback{self},
		URLRequest{request},
		URLResponseInfo{info},
	)
	// Terminal callback - safe to cleanup
	cleanupURLRequestCallback(self, entry)
	return 0
}

// cleanupURLRequestCallback removes only the entry that actually handled the
// terminal callback. A handler is allowed to destroy its callback and allocate
// a new one; the native allocator can hand out the same address again, so an
// unconditional delete would remove the new callback's registration.
func cleanupURLRequestCallback(ptr uintptr, entry *urlRequestCallbackEntry) {
	urlRequestCallbackAccess.Lock()
	if urlRequestCallbackMap[ptr] == entry {
		delete(urlRequestCallbackMap, ptr)
	}
	urlRequestCallbackAccess.Unlock()
}

func NewURLRequestCallback(handler URLRequestCallbackHandler) URLRequestCallback {
	if handler == nil {
		panic("nil url request callback handler")
	}
	ptr := cronet.UrlRequestCallbackCreateWith(
		urlRequestCallbackOnRedirectReceived,
		urlRequestCallbackOnResponseStarted,
		urlRequestCallbackOnReadCompleted,
		urlRequestCallbackOnSucceeded,
		urlRequestCallbackOnFailed,
		urlRequestCallbackOnCanceled,
	)
	urlRequestCallbackAccess.Lock()
	urlRequestCallbackMap[ptr] = &urlRequestCallbackEntry{handler: handler}
	urlRequestCallbackAccess.Unlock()
	return URLRequestCallback{ptr}
}

func (c URLRequestCallback) Destroy() {
	urlRequestCallbackAccess.Lock()
	entry := urlRequestCallbackMap[c.ptr]
	if entry != nil {
		entry.destroyed.Store(true)
		delete(urlRequestCallbackMap, c.ptr)
	}
	urlRequestCallbackAccess.Unlock()
	cronet.UrlRequestCallbackDestroy(c.ptr)
}
