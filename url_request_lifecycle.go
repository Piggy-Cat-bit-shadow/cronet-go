package cronet

import "sync"

// URLRequest is a single-use object: native Cronet rejects a second Start,
// but E865's Cronet_UrlRequestImpl::InitWithParams only checks request_, not
// started_. After a terminal callback request_ is null while started_ stays
// true, so a native re-init returns SUCCESS and leaves the object in an
// inconsistent state (IsDone becomes false and Start returns ALREADY_STARTED).
//
// Track successful initialization/start in Go so the wrapper returns the
// documented ALREADY_INITIALIZED result for that reuse instead of corrupting
// the native state. The entry is released on Destroy; the native pointer is
// not valid after Destroy in any case.
var (
	urlRequestLifecycleAccess sync.Mutex
	urlRequestUsed            = make(map[uintptr]bool)
)

func registerURLRequest(ptr uintptr) {
	urlRequestLifecycleAccess.Lock()
	urlRequestUsed[ptr] = false
	urlRequestLifecycleAccess.Unlock()
}

func unregisterURLRequest(ptr uintptr) {
	urlRequestLifecycleAccess.Lock()
	delete(urlRequestUsed, ptr)
	urlRequestLifecycleAccess.Unlock()
}

func markURLRequestUsed(ptr uintptr) {
	urlRequestLifecycleAccess.Lock()
	if _, ok := urlRequestUsed[ptr]; ok {
		urlRequestUsed[ptr] = true
	}
	urlRequestLifecycleAccess.Unlock()
}

func urlRequestWasUsed(ptr uintptr) bool {
	urlRequestLifecycleAccess.Lock()
	used := urlRequestUsed[ptr]
	urlRequestLifecycleAccess.Unlock()
	return used
}
