package cronet

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent first use of a zero RoundTripper must create one Engine and one
// queued Executor. Before Round11 both fields were written by every racing
// RoundTrip without a lock, leaking the overwritten resources and racing the
// default-executor pointer. The hook fires once under initMu; all requests then
// share the one initialized pair.
func TestRound11DefaultRoundTripperConcurrentFirstUseInitializesOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "round11-concurrent-ok")
	}))
	defer server.Close()

	var initCalls atomic.Int32
	transport := &RoundTripper{testHooks: &roundTripperTestHooks{
		afterDefaultInit: func() { initCalls.Add(1) },
	}}
	defer transport.close()

	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	var waitGroup sync.WaitGroup
	for i := 0; i < workers; i++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			<-start
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s/%d", server.URL, i), nil)
			if err != nil {
				results <- err
				return
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				results <- err
				return
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				results <- readErr
				return
			}
			if string(body) != "round11-concurrent-ok" {
				results <- fmt.Errorf("body %q", string(body))
				return
			}
			results <- nil
		}()
	}
	close(start)
	waitGroup.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("concurrent first RoundTrip: %v", err)
		}
	}
	if got := initCalls.Load(); got != 1 {
		t.Fatalf("default Engine/Executor initialization count = %d, want 1 under initMu", got)
	}
	if transport.Engine.ptr == 0 || transport.Executor.ptr == 0 {
		t.Fatal("default RoundTripper did not retain its single Engine/Executor")
	}
	round10WaitQueueIdle(t, transport.executorQueue)
}

// done is the release signal for Body.Close/Read and for the terminal wg.
// This hook blocks the actual URLRequest.Destroy and proves callers cannot
// observe completion before Destroy returns. done is closed only by
// finishTerminal AFTER destroyRequest (the callback-stub cleanup will run in an
// executor Runnable before this same finishTerminal).
func TestRound11DoneClosesOnlyAfterRequestDestroy(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	destroyEntered := make(chan struct{})
	releaseDestroy := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseDestroy) })
	transport.testHooks = &roundTripperTestHooks{
		destroyRequest: func(request URLRequest) {
			close(destroyEntered)
			<-releaseDestroy
			request.Destroy()
		},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", closedPort), nil)
	resultCh := make(chan round10RoundTripResult, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		resultCh <- round10RoundTripResult{response: response, err: err}
	}()
	select {
	case <-destroyEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("terminal cleanup never reached URLRequest.Destroy")
	}
	select {
	case result := <-resultCh:
		t.Fatalf("RoundTrip returned before Destroy completed: response=%v err=%v", result.response, result.err)
	case <-time.After(150 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(releaseDestroy) })
	select {
	case result := <-resultCh:
		if result.err == nil {
			t.Fatal("failed connection unexpectedly returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RoundTrip stayed blocked after Destroy returned")
	}
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
}

// The Read failure path must hold the same access owner fence across Cancel;
// otherwise terminal Destroy can win between unlocking and Cancel and done
// cannot prove resource release. The BufferCallback blocks inside Buffer
// destruction until the terminal owner reaches Destroy. If Cancel were issued
// only after unlocking/buffer return, this probe times out before terminal can
// signal; the fixed path queues Cancel under access before unlocking, so the
// terminal task completes and signals destroy before the buffer can return.
func TestRound11ReadFailureCancelOwnedBeforeBufferReleaseAndDone(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "body")
	}))
	defer server.Close()
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	destroyCalled := make(chan struct{})
	var destroyOnce sync.Once
	var destroys atomic.Int32
	var bufferDestroyTimedOut atomic.Bool
	var bufferCallback BufferCallback
	var bufferCallbackDestroyed atomic.Int32
	transport.testHooks = &roundTripperTestHooks{
		destroyRequest: func(request URLRequest) {
			destroyOnce.Do(func() { close(destroyCalled) })
			destroys.Add(1)
			request.Destroy()
		},
		newBuffer: func(data []byte) Buffer {
			buffer := NewBuffer()
			callback := NewBufferCallback(func(BufferCallback, Buffer) {
				bufferCallbackDestroyed.Add(1)
				select {
				case <-destroyCalled:
				case <-time.After(750 * time.Millisecond):
					bufferDestroyTimedOut.Store(true)
				}
			})
			buffer.InitWithDataAndCallback(data, callback)
			bufferCallback = callback
			return buffer
		},
		readRequest: func(URLRequest, Buffer) Result {
			return ResultIllegalStateUnexpectedRead
		},
	}
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/read-fail", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip before Read failure: %v", err)
	}
	n, readErr := response.Body.Read(make([]byte, 32))
	if n != 0 || readErr == nil || !strings.Contains(readErr.Error(), "-209") {
		t.Fatalf("Read after injected failure = (%d, %v), want (0, error containing -209)", n, readErr)
	}
	if bufferDestroyTimedOut.Load() {
		t.Fatal("failed Read released Buffer before terminal owner reached request.Destroy; Cancel was not owned before unlock")
	}
	if bufferCallbackDestroyed.Load() != 1 {
		t.Fatalf("failed Read buffer callback count = %d, want 1", bufferCallbackDestroyed.Load())
	}
	if destroys.Load() != 1 {
		t.Fatalf("request.Destroy count after terminal = %d, want 1", destroys.Load())
	}
	if bufferCallback.ptr != 0 {
		bufferCallback.Destroy()
	}
	_ = response.Body.Close()
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10WaitQueueIdle(t, transport.executorQueue)
}
