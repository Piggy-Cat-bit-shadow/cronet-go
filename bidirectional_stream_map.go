package cronet

import (
	"sync"
	"sync/atomic"
)

type bidirectionalStreamEntry struct {
	callback  BidirectionalStreamCallback
	destroyed atomic.Bool
}

var (
	bidirectionalStreamAccess sync.RWMutex
	bidirectionalStreamMap    map[uintptr]*bidirectionalStreamEntry
)

func init() {
	bidirectionalStreamMap = make(map[uintptr]*bidirectionalStreamEntry)
}

func bidirectionalStreamEntryFor(ptr uintptr) *bidirectionalStreamEntry {
	bidirectionalStreamAccess.RLock()
	entry := bidirectionalStreamMap[ptr]
	bidirectionalStreamAccess.RUnlock()
	if entry == nil || entry.destroyed.Load() {
		return nil
	}
	return entry
}

func instanceOfBidirectionalStreamCallback(ptr uintptr) BidirectionalStreamCallback {
	entry := bidirectionalStreamEntryFor(ptr)
	if entry == nil {
		return nil
	}
	return entry.callback
}

// cleanupBidirectionalStream removes only the entry that actually handled the
// terminal callback. A handler is allowed to destroy its stream and allocate a
// new one; the native allocator can hand out the same address again, so an
// unconditional delete would remove the new stream's registration.
func cleanupBidirectionalStream(ptr uintptr, entry *bidirectionalStreamEntry) {
	bidirectionalStreamAccess.Lock()
	if bidirectionalStreamMap[ptr] == entry {
		delete(bidirectionalStreamMap, ptr)
	}
	bidirectionalStreamAccess.Unlock()
}
