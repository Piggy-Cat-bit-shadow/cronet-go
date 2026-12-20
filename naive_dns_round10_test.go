package cronet

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
)

func writeRound10StreamQuery(t *testing.T, conn net.Conn) {
	t.Helper()
	query := new(mDNS.Msg)
	query.SetQuestion("example.com.", mDNS.TypeA)
	packed, err := query.Pack()
	if err != nil {
		t.Fatalf("pack query: %v", err)
	}
	frame := make([]byte, 2+len(packed))
	frame[0] = byte(len(packed) >> 8)
	frame[1] = byte(len(packed))
	copy(frame[2:], packed)
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("write query: %v", err)
	}
}

// The UDP DNS path gets a per-socket dnsCancel via onClose. The TCP stream path
// used to pass only the NaiveClient's proxyContext to the resolver, so Chromium
// closing an abandoned DNS TCP connection did not cancel a blocked resolver:
// one leaked goroutine and in-flight query stayed alive until the whole client
// closed. This deterministic net.Pipe probe fails on the old loop (resolver ctx
// stays live until its own 750ms fallback) and passes only when peer EOF cancels
// the per-connection context promptly.
func TestStreamBridgeCancelsResolverWhenPeerCloses(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resolverStarted := make(chan struct{})
	resolverExit := make(chan error, 1)
	resolver := func(resolveCtx context.Context, request *mDNS.Msg) *mDNS.Msg {
		close(resolverStarted)
		select {
		case <-resolveCtx.Done():
			resolverExit <- resolveCtx.Err()
		case <-time.After(2 * time.Second):
			resolverExit <- errors.New("resolver ctx stayed live after peer close")
		}
		return nil
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- serveDNSStreamConn(ctx, server, resolver) }()
	writeRound10StreamQuery(t, client)
	waitForLifecycleSignal(t, resolverStarted, "resolver entered")
	if err := client.Close(); err != nil {
		t.Fatalf("close DNS peer: %v", err)
	}

	select {
	case err := <-resolverExit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("resolver context after peer close = %v, want context.Canceled", err)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("peer close did not cancel the blocked TCP DNS resolver within 750ms")
	}
	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("serveDNSStreamConn returned nil after peer close")
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("serveDNSStreamConn did not exit after peer close canceled its resolver")
	}
}

func TestStreamBridgeCancelsResolverOnParentContext(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())

	resolverStarted := make(chan struct{})
	resolverExit := make(chan error, 1)
	resolver := func(resolveCtx context.Context, request *mDNS.Msg) *mDNS.Msg {
		close(resolverStarted)
		select {
		case <-resolveCtx.Done():
			resolverExit <- resolveCtx.Err()
		case <-time.After(2 * time.Second):
			resolverExit <- errors.New("resolver ctx stayed live after parent cancel")
		}
		return nil
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- serveDNSStreamConn(ctx, server, resolver) }()
	writeRound10StreamQuery(t, client)
	waitForLifecycleSignal(t, resolverStarted, "resolver entered")
	cancel()

	select {
	case err := <-resolverExit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("resolver context after parent cancel = %v, want context.Canceled", err)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("parent cancel did not cancel TCP DNS resolver")
	}
	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("serveDNSStreamConn returned nil after parent cancel")
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("serveDNSStreamConn did not exit after parent cancel")
	}
}

// A TCP client may pipeline a second DNS query before Chromium closes an
// abandoned connection. The reader must put that second frame into bounded
// read-ahead storage and keep reading; blocking on an unbuffered handoff would
// hide the following peer EOF while the first resolver is still blocked.
func TestStreamBridgeCancelsResolverWhenPeerClosesAfterSecondQueuedFrame(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resolverStarted := make(chan struct{}, 1)
	resolverExit := make(chan error, 1)
	resolver := func(resolveCtx context.Context, request *mDNS.Msg) *mDNS.Msg {
		resolverStarted <- struct{}{}
		select {
		case <-resolveCtx.Done():
			resolverExit <- resolveCtx.Err()
		case <-time.After(2 * time.Second):
			resolverExit <- errors.New("resolver ctx stayed live after peer closed with a second queued frame")
		}
		return nil
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- serveDNSStreamConn(ctx, server, resolver) }()
	writeRound10StreamQuery(t, client)
	waitForLifecycleSignal(t, resolverStarted, "first resolver entered")
	// net.Pipe.Write completes only after the reader consumed this complete
	// second frame. At this point the first resolver is still deliberately
	// blocked waiting for its context to be cancelled.
	writeRound10StreamQuery(t, client)
	_ = client.Close()

	select {
	case err := <-resolverExit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("resolver context with second queued frame = %v, want context.Canceled", err)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("peer close with a second queued frame did not cancel the blocked resolver within 750ms")
	}
	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("serveDNSStreamConn returned nil after peer closed with a second queued frame")
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("serveDNSStreamConn did not exit after second-frame peer close")
	}
}

// Multiple length-prefixed queries on one TCP DNS connection still work after
// the reader/worker split; this is the common Chromium TCP retry + reuse path.
func TestStreamBridgeReaderSplitAnswersSequentialQueries(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolver := func(_ context.Context, request *mDNS.Msg) *mDNS.Msg {
		response := new(mDNS.Msg)
		response.SetReply(request)
		record, err := mDNS.NewRR("example.com. 300 IN A 93.184.216.34")
		if err == nil {
			response.Answer = append(response.Answer, record)
		}
		return response
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- serveDNSStreamConn(ctx, server, resolver) }()
	for i := 0; i < 2; i++ {
		writeRound10StreamQuery(t, client)
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
		var length uint16
		if err := binary.Read(client, binary.BigEndian, &length); err != nil {
			t.Fatalf("query %d response length: %v", i, err)
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(client, body); err != nil {
			t.Fatalf("query %d response body: %v", i, err)
		}
		var response mDNS.Msg
		if err := response.Unpack(body); err != nil {
			t.Fatalf("query %d response unpack: %v", i, err)
		}
		if len(response.Answer) != 1 {
			t.Fatalf("query %d answer count = %d, want 1", i, len(response.Answer))
		}
	}
	_ = client.Close()
	select {
	case <-serveDone:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("stream bridge did not exit after final peer close")
	}
}
