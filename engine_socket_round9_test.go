package cronet

import (
	"sync"
	"sync/atomic"
	"testing"
)

// The UDP socket-close notification crosses the native boundary with a numeric
// id and is looked up in this registry. A missing or duplicated delivery would
// either leak the Go closure (and the resources it owns) or run a user callback
// twice; neither had a test before.
func TestRound9SocketCloseRegistryNotifiesExactlyOnce(t *testing.T) {
	if id := registerSocketClose(nil); id != 0 {
		t.Fatalf("registerSocketClose(nil) = %d, want 0", id)
	}
	var calls atomic.Int64
	callback := func() { calls.Add(1) }
	first := registerSocketClose(callback)
	second := registerSocketClose(callback)
	if first == 0 || second == 0 || first == second {
		t.Fatalf("callback ids must be non-zero and unique: %d, %d", first, second)
	}
	notifySocketClose(first)
	notifySocketClose(first)
	notifySocketClose(0)
	notifySocketClose(^uint64(0))
	if got := calls.Load(); got != 1 {
		t.Fatalf("a close notification must run its callback once, got %d", got)
	}
	notifySocketClose(second)
	if got := calls.Load(); got != 2 {
		t.Fatalf("the second id must have its own callback, got %d", got)
	}
}

func TestRound9SocketCloseRegistryConcurrentNotify(t *testing.T) {
	const count = 256
	var calls atomic.Int64
	ids := make([]uint64, 0, count)
	for index := 0; index < count; index++ {
		ids = append(ids, registerSocketClose(func() { calls.Add(1) }))
	}
	var wait sync.WaitGroup
	for _, id := range ids {
		wait.Add(2)
		go func(id uint64) {
			defer wait.Done()
			notifySocketClose(id)
		}(id)
		go func(id uint64) {
			defer wait.Done()
			notifySocketClose(id)
		}(id)
	}
	wait.Wait()
	if got := calls.Load(); got != count {
		t.Fatalf("duplicate notifications ran %d callbacks, want exactly %d", got, count)
	}
}
