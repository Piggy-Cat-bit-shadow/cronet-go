package cronet

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

func waitForLifecycleSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// The active-connection count is what keeps an engine alive. Closing the Go
// wrapper returns after Cancel, before the native terminal callback. Dropping
// the count in Close therefore lets NaiveClient.Close shut down and destroy the
// engine while Read/Write still await (or are inside) native callbacks.
func TestTrackedCloseHoldsActiveCountUntilTerminal(t *testing.T) {
	client := newTestClient(t, nil)
	client.state.Store(uint32(clientStateRunning))
	conn, handler, stream := newCallbackTestConn(t)
	tracked := &trackedNaiveConn{
		NaiveConn: NewNaiveConn(context.Background(), conn, logger.NOP()),
		client:    client,
	}
	client.activeConnections.Add(1)
	conn.setOnTerminate(tracked.release)

	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(make([]byte, 128))
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "read")
	writeResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Write([]byte("pending write"))
		writeResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.writeStarted, "write")

	waitReturned := make(chan struct{})
	go func() {
		client.activeConnections.Wait()
		close(waitReturned)
	}()

	if err := tracked.Close(); err != nil {
		t.Fatalf("tracked Close: %v", err)
	}
	if got := stream.cancels.Load(); got != 1 {
		t.Fatalf("Cancel calls after tracked Close = %d, want 1", got)
	}
	select {
	case <-conn.done:
		t.Fatal("the Go Close must not invent a terminal native callback")
	default:
	}
	if !pinnedBufferActive(&conn.readPinned) || !pinnedBufferActive(&conn.writePinned) {
		t.Fatal("Close released a buffer before its callback")
	}
	select {
	case <-waitReturned:
		t.Fatal("activeConnections was released before the native terminal callback")
	case <-time.After(100 * time.Millisecond):
	}

	handler.OnCanceled(BidirectionalStream{})
	select {
	case <-waitReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("activeConnections was not released by the terminal callback")
	}
	for _, result := range []callbackResult{
		awaitCallbackResult(t, readResult, "pending read"),
		awaitCallbackResult(t, writeResult, "pending write"),
	} {
		if result.n != 0 {
			t.Fatalf("pending operation returned n=%d after cancel, want 0", result.n)
		}
		if result.err == nil {
			t.Fatal("pending operation returned nil error after cancel")
		}
	}
	if pinnedBufferActive(&conn.readPinned) || pinnedBufferActive(&conn.writePinned) {
		t.Fatal("terminal callback left a buffer pinned")
	}
	if got := stream.destroys.Load(); got != 1 {
		t.Fatalf("Destroy calls after terminal callback = %d, want 1", got)
	}
}

// blockingStreamConnector pauses DialEarly inside CreateConn, which is after
// its Running-state check and before activeConnections.Add(1).
type blockingStreamConnector struct {
	entered chan struct{}
	release chan struct{}
	conn    *BidirectionalConn
}

func (c *blockingStreamConnector) CreateConn(context.Context, logger.ContextLogger, bool, bool) *BidirectionalConn {
	close(c.entered)
	<-c.release
	return c.conn
}

// A dial which observed Running before Close must stay owned by the client
// until it registers. Close must not finish with activeConnections at zero
// while CreateConn/Start/Add are still pending and the engine is being
// destroyed. Conversely, once the in-flight dial registers, Close must wait
// for its terminal callback rather than returning early.
func TestDialEarlyCloseWaitsForInFlightRegistration(t *testing.T) {
	client := newTestClient(t, nil)
	client.state.Store(uint32(clientStateRunning))
	conn, handler, stream := newCallbackTestConn(t)
	connector := &blockingStreamConnector{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		conn:    conn,
	}
	client.streamEngines = []streamConnector{connector}

	type dialResult struct {
		conn NaiveConn
		err  error
	}
	dialDone := make(chan dialResult, 1)
	go func() {
		dialed, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("example.com", 443))
		dialDone <- dialResult{conn: dialed, err: err}
	}()
	waitForLifecycleSignal(t, connector.entered, "DialEarly CreateConn")

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	// Before the fix Close saw a zero WaitGroup count here and returned while
	// the dial was still paused before registration.
	select {
	case err := <-closeDone:
		close(connector.release)
		result := <-dialDone
		if result.conn != nil {
			handler.OnCanceled(BidirectionalStream{})
			_ = result.conn.Close()
		}
		t.Fatalf("Close returned (%v) while DialEarly was inside CreateConn before activeConnections.Add(1)", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(connector.release)
	var result dialResult
	select {
	case result = <-dialDone:
	case <-time.After(2 * time.Second):
		t.Fatal("DialEarly did not finish after CreateConn was released")
	}
	if result.err != nil {
		t.Fatalf("in-flight DialEarly: %v", result.err)
	}
	if result.conn == nil {
		t.Fatal("in-flight DialEarly returned a nil connection")
	}
	if got := clientState(client.state.Load()); got != clientStateClosing {
		t.Fatalf("state after in-flight registration = %v, want closing", got)
	}

	// Registration happened while Close was waiting for the lifecycle gate.
	// Close must now wait for the terminal callback, not just for Add(1).
	select {
	case err := <-closeDone:
		handler.OnCanceled(BidirectionalStream{})
		t.Fatalf("Close returned (%v) before the registered connection terminal callback", err)
	case <-time.After(100 * time.Millisecond):
	}

	handler.OnCanceled(BidirectionalStream{})
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close after terminal callback: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after terminal callback")
	}
	if got := clientState(client.state.Load()); got != clientStateClosed {
		t.Fatalf("state after Close = %v, want closed", got)
	}
	if got := stream.destroys.Load(); got != 1 {
		t.Fatalf("Destroy calls after terminal callback = %d, want 1", got)
	}
	activeDrained := make(chan struct{})
	go func() {
		client.activeConnections.Wait()
		close(activeDrained)
	}()
	waitForLifecycleSignal(t, activeDrained, "activeConnections drain after Close")
	if _, err := result.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection from the completed Close still accepted a read")
	}
}
