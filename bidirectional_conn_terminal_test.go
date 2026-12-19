package cronet

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing/common/logger"
	"github.com/sagernet/sing/common/pipe"
)

// callbackTestStream is a native-stream stand-in that records which operation
// was actually requested. The callbacks are driven explicitly by the test so
// the ordering (zero read while a write is still native-owned) is deterministic.
type callbackTestStream struct {
	reads          atomic.Int32
	writes         atomic.Int32
	cancels        atomic.Int32
	destroys       atomic.Int32
	readStarted    chan struct{}
	writeStarted   chan struct{}
	readStartOnce  sync.Once
	writeStartOnce sync.Once
}

func newCallbackTestStream() *callbackTestStream {
	return &callbackTestStream{
		readStarted:  make(chan struct{}),
		writeStarted: make(chan struct{}),
	}
}

func (s *callbackTestStream) Start(string, string, map[string]string, int, bool) bool { return true }
func (s *callbackTestStream) Read([]byte) int {
	s.reads.Add(1)
	s.readStartOnce.Do(func() { close(s.readStarted) })
	return 0
}
func (s *callbackTestStream) Write([]byte, bool) int {
	s.writes.Add(1)
	s.writeStartOnce.Do(func() { close(s.writeStarted) })
	return 0
}
func (s *callbackTestStream) Cancel()       { s.cancels.Add(1) }
func (s *callbackTestStream) Destroy() bool { s.destroys.Add(1); return true }

type callbackResult struct {
	n   int
	err error
}

func newCallbackTestConn(t *testing.T) (*BidirectionalConn, *bidirectionalHandler, *callbackTestStream) {
	t.Helper()
	stream := newCallbackTestStream()
	conn := &BidirectionalConn{
		ctx:            context.Background(),
		abortContext:   context.Background(),
		stream:         stream,
		logger:         logger.NOP(),
		close:          make(chan struct{}),
		done:           make(chan struct{}),
		ready:          make(chan struct{}),
		handshake:      make(chan struct{}),
		read:           make(chan int),
		write:          make(chan struct{}),
		readSemaphore:  make(chan struct{}, 1),
		writeSemaphore: make(chan struct{}, 1),
		readDone:       make(chan struct{}),
		writeDone:      make(chan struct{}),
		readEOF:        make(chan struct{}),
		readDeadline:   pipe.MakeDeadline(),
		writeDeadline:  pipe.MakeDeadline(),
		destroyStream:  func() { _ = stream.Destroy() },
	}
	conn.readSemaphore <- struct{}{}
	conn.writeSemaphore <- struct{}{}
	close(conn.ready)
	close(conn.handshake)
	return conn, &bidirectionalHandler{BidirectionalConn: conn}, stream
}

func awaitCallbackResult(t *testing.T, ch <-chan callbackResult, what string) callbackResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not complete", what)
		return callbackResult{}
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s was not invoked", what)
	}
}

func pinnedBufferActive(p *pinnedBuffer) bool {
	p.access.Lock()
	defer p.access.Unlock()
	return p.active
}

// The C header makes OnReadCompleted(0) a remote half-close. Native
// OnDataRead(0) only sets READING_DONE and waits for WRITING_DONE before it
// calls OnSucceeded. The Go bridge used to terminate io.EOF here, which closed
// done and unpinned writePinned while native code still owned the write slice.
func TestBidirectionalConnRemoteHalfCloseKeepsPendingWritePinned(t *testing.T) {
	conn, handler, stream := newCallbackTestConn(t)
	writeBuffer := make([]byte, 4096)
	readBuffer := make([]byte, 256)

	writeResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Write(writeBuffer)
		writeResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.writeStarted, "write")
	if !pinnedBufferActive(&conn.writePinned) {
		t.Fatal("a pending native write must leave writePinned active")
	}

	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(readBuffer)
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "read")

	handler.OnReadCompleted(BidirectionalStream{}, 0)
	result := awaitCallbackResult(t, readResult, "read after remote FIN")
	if result.n != 0 || result.err != io.EOF {
		t.Fatalf("read after remote FIN = (%d, %v), want (0, EOF)", result.n, result.err)
	}

	// The remote said "no more data"; that is not a terminal state for the
	// local write half and must not release its native buffer.
	select {
	case <-conn.done:
		t.Fatal("remote half-close terminated the whole connection")
	default:
	}
	select {
	case result := <-writeResult:
		t.Fatalf("pending write returned after remote half-close: (%d, %v)", result.n, result.err)
	default:
	}
	if !pinnedBufferActive(&conn.writePinned) {
		t.Fatal("remote half-close released the pending write buffer")
	}
	if pinnedBufferActive(&conn.readPinned) {
		t.Fatal("the completed read buffer was not released")
	}
	if got := stream.destroys.Load(); got != 0 {
		t.Fatalf("remote half-close destroyed the native stream %d times", got)
	}
	if got := stream.cancels.Load(); got != 0 {
		t.Fatalf("remote half-close canceled the native stream %d times", got)
	}

	// A later Read observes the same FIN without calling native Read again.
	if n, err := conn.Read(make([]byte, 16)); n != 0 || err != io.EOF {
		t.Fatalf("subsequent Read = (%d, %v), want (0, EOF)", n, err)
	}
	if got := stream.reads.Load(); got != 1 {
		t.Fatalf("subsequent Read reached native code: reads=%d", got)
	}

	handler.OnWriteCompleted(BidirectionalStream{})
	result = awaitCallbackResult(t, writeResult, "write completion")
	if result.n != len(writeBuffer) || result.err != nil {
		t.Fatalf("write completion = (%d, %v), want (%d, nil)", result.n, result.err, len(writeBuffer))
	}
	if pinnedBufferActive(&conn.writePinned) {
		t.Fatal("write completion did not release writePinned")
	}

	// Only the native terminal callback closes the whole operation.
	terminated := make(chan struct{}, 1)
	conn.setOnTerminate(func() { terminated <- struct{}{} })
	handler.OnSucceeded(BidirectionalStream{})
	select {
	case <-conn.done:
	case <-time.After(2 * time.Second):
		t.Fatal("OnSucceeded did not terminate the connection")
	}
	select {
	case <-terminated:
	case <-time.After(2 * time.Second):
		t.Fatal("OnSucceeded did not invoke onTerminate")
	}
	if conn.Err() != io.EOF {
		t.Fatalf("terminal error = %v, want EOF", conn.Err())
	}
	if got := stream.destroys.Load(); got != 1 {
		t.Fatalf("native Destroy calls = %d, want 1", got)
	}
}

// A peer may finish its request body before the local side starts writing its
// response body. The half-closed connection must still accept that write.
func TestBidirectionalConnWriteRemainsUsableAfterRemoteHalfClose(t *testing.T) {
	conn, handler, stream := newCallbackTestConn(t)

	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(make([]byte, 128))
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "initial read")
	handler.OnReadCompleted(BidirectionalStream{}, 0)
	if result := awaitCallbackResult(t, readResult, "initial read"); result.err != io.EOF {
		t.Fatalf("initial read error = %v, want EOF", result.err)
	}

	writeResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Write([]byte("body after remote FIN"))
		writeResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.writeStarted, "write after remote half-close")
	handler.OnWriteCompleted(BidirectionalStream{})
	result := awaitCallbackResult(t, writeResult, "write after remote half-close")
	if result.n != len("body after remote FIN") || result.err != nil {
		t.Fatalf("write after remote half-close = (%d, %v)", result.n, result.err)
	}
	if got := stream.destroys.Load(); got != 0 {
		t.Fatalf("half-closed connection was destroyed %d times before a terminal callback", got)
	}
}
