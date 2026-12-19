package cronet

import (
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// A remote FIN only closes the read half. If the write is still pending, a
// later terminal callback must release its backing slice and wake the writer
// with the terminal error, not with io.EOF from the read side.
func TestBidirectionalConnTerminalReleasesPendingWriteAfterRemoteFIN(t *testing.T) {
	conn, handler, stream := newCallbackTestConn(t)
	writeBuffer := make([]byte, 4096)
	writeResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Write(writeBuffer)
		writeResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.writeStarted, "write")

	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(make([]byte, 128))
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "read")
	handler.OnReadCompleted(BidirectionalStream{}, 0)
	if result := awaitCallbackResult(t, readResult, "read after remote FIN"); result.err != io.EOF {
		t.Fatalf("read after remote FIN = (%d, %v), want io.EOF", result.n, result.err)
	}
	select {
	case <-conn.done:
		t.Fatal("remote FIN alone closed the connection")
	default:
	}
	if !pinnedBufferActive(&conn.writePinned) {
		t.Fatal("remote FIN released the pending write buffer")
	}

	terminalErr := NetErrorConnectionRefused
	handler.OnFailed(BidirectionalStream{}, int(terminalErr))
	result := awaitCallbackResult(t, writeResult, "write after terminal failure")
	if result.err != terminalErr {
		t.Fatalf("pending write error = %v, want %v", result.err, terminalErr)
	}
	if pinnedBufferActive(&conn.writePinned) {
		t.Fatal("terminal failure did not release the pending write buffer")
	}
	if got := stream.destroys.Load(); got != 1 {
		t.Fatalf("terminal failure Destroy calls = %d, want 1", got)
	}
}

// Close after a remote half-close must still cancel the stream, release a
// still-pending write pin, and reject new operations.
func TestBidirectionalConnCloseAfterRemoteFINRejectsPendingWrite(t *testing.T) {
	conn, handler, stream := newCallbackTestConn(t)
	writeResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Write(make([]byte, 4096))
		writeResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.writeStarted, "write")

	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(make([]byte, 128))
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "read")
	handler.OnReadCompleted(BidirectionalStream{}, 0)
	if result := awaitCallbackResult(t, readResult, "read after remote FIN"); result.err != io.EOF {
		t.Fatalf("read after remote FIN = (%d, %v), want io.EOF", result.n, result.err)
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("Close after remote FIN: %v", err)
	}
	if got := stream.cancels.Load(); got != 1 {
		t.Fatalf("Close after remote FIN Cancel calls = %d, want 1", got)
	}
	handler.OnCanceled(BidirectionalStream{})
	result := awaitCallbackResult(t, writeResult, "pending write after Close")
	if result.err != net.ErrClosed && result.err != context.Canceled {
		t.Fatalf("pending write after Close error = %v, want net.ErrClosed or context.Canceled", result.err)
	}
	if pinnedBufferActive(&conn.writePinned) {
		t.Fatal("OnCanceled after Close did not release the pending write buffer")
	}
	if got := stream.destroys.Load(); got != 1 {
		t.Fatalf("OnCanceled Destroy calls = %d, want 1", got)
	}
	if n, err := conn.Read(make([]byte, 16)); n != 0 || err != net.ErrClosed && err != context.Canceled {
		t.Fatalf("Read after Close = (%d, %v), want (0, net.ErrClosed or context.Canceled)", n, err)
	}
	if n, err := conn.Write([]byte("late")); n != 0 || err != net.ErrClosed && err != context.Canceled {
		t.Fatalf("Write after Close = (%d, %v), want (0, net.ErrClosed or context.Canceled)", n, err)
	}
	if got := stream.reads.Load(); got != 1 {
		t.Fatalf("Read after Close reached native code: reads=%d", got)
	}
	if got := stream.writes.Load(); got != 1 {
		t.Fatalf("Write after Close reached native code: writes=%d", got)
	}
}

// A deadline expires while a read is native-owned. Cancel and return only
// after the terminal callback, with the pin released by that callback.
func TestBidirectionalConnReadDeadlineWaitsForTerminalCallback(t *testing.T) {
	conn, handler, stream := newCallbackTestConn(t)
	if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	readResult := make(chan callbackResult, 1)
	go func() {
		n, err := conn.Read(make([]byte, 128))
		readResult <- callbackResult{n, err}
	}()
	awaitSignal(t, stream.readStarted, "read")

	deadline := time.Now().Add(2 * time.Second)
	for stream.cancels.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := stream.cancels.Load(); got != 1 {
		t.Fatalf("Cancel calls after read deadline = %d, want 1", got)
	}
	if !pinnedBufferActive(&conn.readPinned) {
		t.Fatal("read deadline released the buffer before the native callback")
	}
	select {
	case result := <-readResult:
		t.Fatalf("Read returned before native cancellation completed: (%d, %v)", result.n, result.err)
	default:
	}

	handler.OnCanceled(BidirectionalStream{})
	result := awaitCallbackResult(t, readResult, "read after deadline cancellation")
	if result.err != os.ErrDeadlineExceeded {
		t.Fatalf("read deadline error = %v, want %v", result.err, os.ErrDeadlineExceeded)
	}
	if pinnedBufferActive(&conn.readPinned) {
		t.Fatal("OnCanceled did not release the read buffer")
	}
	if stream.destroys.Load() != 1 {
		t.Fatalf("OnCanceled Destroy calls = %d, want 1", stream.destroys.Load())
	}
}
