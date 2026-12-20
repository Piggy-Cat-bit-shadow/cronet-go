package cronet

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

type round10CallbackCloseLogger struct {
	logger.ContextLogger
	armed         atomic.Bool
	entered       chan struct{}
	closeReturned chan error
	client        *NaiveClient
}

func (l *round10CallbackCloseLogger) WarnContext(_ context.Context, args ...any) {
	if !l.armed.CompareAndSwap(true, false) {
		return
	}
	close(l.entered)
	// Deliberately synchronous: this runs from the logger invoked for a real
	// Chromium native stream failure callback on E865. It previously called
	// Engine.Shutdown on the network thread and hit Chromium's check-result
	// breakpoint (Exception 0x80000003). Callback-owned logging is now
	// dispatched off that thread before this user code runs.
	l.closeReturned <- l.client.Close()
}

// This is a real E865 native-callback regression, not the deterministic fake
// handler in naive_lifecycle_round9_test.go. DialEarly is sent to a closed
// loopback port so Chromium invokes OnFailed on its native network thread. The
// logger then synchronously calls NaiveClient.Close; Close must complete, leave
// the client Closed, and reject the next dial rather than crashing or hanging.
func TestRound10NativeCallbackLoggerMaySynchronouslyClose(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate closed loopback port: %v", err)
	}
	closedPort := uint16(listener.Addr().(*net.TCPAddr).Port)
	_ = listener.Close()

	l := &round10CallbackCloseLogger{
		ContextLogger: logger.NOP(),
		entered:       make(chan struct{}),
		closeReturned: make(chan error, 1),
	}
	client, err := NewNaiveClient(NaiveClientOptions{
		Context:       context.Background(),
		ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", closedPort),
		ServerName:    "example.test",
		Logger:        l,
		DNSResolver:   func(context.Context, *mDNS.Msg) *mDNS.Msg { return nil },
	})
	if err != nil {
		t.Fatalf("NewNaiveClient: %v", err)
	}
	l.client = client
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	l.armed.Store(true)
	dialConn, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("example.com", 443))
	if err != nil {
		t.Fatalf("DialEarly queued before native failure: %v", err)
	}
	select {
	case <-l.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no real Chromium network-thread logger callback after connection failure")
	}
	select {
	case closeErr := <-l.closeReturned:
		if closeErr != nil {
			t.Fatalf("synchronous Close from real native callback logger: %v", closeErr)
		}
	case <-time.After(5 * time.Second):
		_ = dialConn.Close()
		t.Fatal("synchronous Close from real native callback logger did not return")
	}
	if got := clientState(client.state.Load()); got != clientStateClosed {
		t.Fatalf("state after logger-initiated Close = %v, want Closed", got)
	}
	for i := 0; i < 3; i++ {
		if repeatedErr := client.Close(); repeatedErr != nil && !errors.Is(repeatedErr, net.ErrClosed) {
			t.Fatalf("repeated Close %d after logger-initiated Close = %v", i+2, repeatedErr)
		}
	}
	if _, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("example.com", 443)); err == nil {
		t.Fatal("next DialEarly unexpectedly succeeded after logger-initiated Close")
	}
}
