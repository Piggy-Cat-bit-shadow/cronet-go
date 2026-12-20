package cronet

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing/common/logger"
)

type round11HeaderLogger struct {
	logger.ContextLogger
	logged chan string
}

func (l *round11HeaderLogger) DebugContext(_ context.Context, args ...any) {
	select {
	case l.logged <- fmt.Sprint(args...):
	default:
	}
}

// WaitForHeaders returns the shared headers map to its caller. The logger is
// invoked asynchronously, so it must snapshot its fields (including
// headers[":status"]) before close(handshake) publishes the map; otherwise a
// caller that immediately mutates its returned map races with the logger.
func TestRound11ResponseHeaderLoggerSnapshotsBeforeMapPublish(t *testing.T) {
	runtime.GOMAXPROCS(4)
	const iterations = 2000
	for iteration := 0; iteration < iterations; iteration++ {
		conn, handler, _ := newCallbackTestConn(t)
		// newCallbackTestConn pre-closes handshake for other tests. Replace it
		// with a fresh gate so the caller wakes only from this callback.
		conn.handshake = make(chan struct{})
		capture := &round11HeaderLogger{ContextLogger: logger.NOP(), logged: make(chan string, 4)}
		conn.logger = capture
		headers := map[string]string{":status": "200"}
		waiterReturned := make(chan struct{})
		go func() {
			got, err := conn.WaitForHeaders()
			if err == nil {
				// The returned map is caller-owned now; mutate it immediately.
				got[":status"] = "MUTATED-BY-CALLER"
				close(waiterReturned)
			}
		}()
		// Give the waiter a chance to block in WaitForHeaders before publishing.
		runtime.Gosched()
		handler.OnResponseHeadersReceived(BidirectionalStream{}, headers, "h2")
		select {
		case message := <-capture.logged:
			if !strings.Contains(message, "status: 200") || strings.Contains(message, "MUTATED") {
				t.Fatalf("iteration %d: logger observed a post-publish map mutation: %q", iteration, message)
			}
		case <-time.After(time.Second):
			t.Fatal("header logger was not called")
		}
		select {
		case <-waiterReturned:
		case <-time.After(time.Second):
			t.Fatal("WaitForHeaders did not return")
		}
	}
}
