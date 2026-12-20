//go:build windows && amd64

package cronet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type round12UnbufferedExecutor struct {
	Executor Executor
	tasks    chan Runnable
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newRound12UnbufferedExecutor(t *testing.T) *round12UnbufferedExecutor {
	t.Helper()
	tasks := make(chan Runnable) // intentionally unbuffered: worker-only self-send deadlocks
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case command := <-tasks:
				command.Run()
				command.Destroy()
			case <-stop:
				return
			}
		}
	}()
	executor := NewExecutor(func(_ Executor, command Runnable) { tasks <- command })
	value := &round12UnbufferedExecutor{Executor: executor, tasks: tasks, stop: stop, done: done}
	t.Cleanup(func() {
		value.stopOnce.Do(func() {
			executor.Destroy()
			close(stop)
			<-done
		})
	})
	return value
}

// closeLocked is entered on the serial executor's only worker. Before Round12
// it called executor.Execute(cleanup) synchronously; on this unbuffered queue no
// receiver exists while the worker is running the terminal callback, so the
// worker blocked forever on its own cleanup task. Submitting Execute from a
// separate goroutine keeps the worker free and leaves FIFO serialization as the
// "after native callback returned" gate.
func TestRound12UnbufferedSerialExecutorTerminalCleanupAndNextRequest(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		engine := round10NewEngine(t)
		scheduler := newRound12UnbufferedExecutor(t)
		transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
		recorder := round11InstallDestroyRecorder(t, nil)
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			_, _ = io.WriteString(writer, "round12-unbuffered-success")
		}))
		defer server.Close()
		for requestIndex := 1; requestIndex <= 2; requestIndex++ {
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s/%d", server.URL, requestIndex), nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatalf("request %d RoundTrip: %v", requestIndex, err)
			}
			body, readErr := io.ReadAll(response.Body)
			if readErr != nil {
				t.Fatalf("request %d ReadAll: %v", requestIndex, readErr)
			}
			if string(body) != "round12-unbuffered-success" {
				t.Fatalf("request %d body = %q", requestIndex, body)
			}
			_ = response.Body.Close()
			round11WaitDestroyCount(t, recorder, requestIndex)
		}
	})

	t.Run("failed", func(t *testing.T) {
		engine := round10NewEngine(t)
		scheduler := newRound12UnbufferedExecutor(t)
		transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
		recorder := round11InstallDestroyRecorder(t, nil)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		failedURL := "http://" + listener.Addr().String() + "/round12-must-fail"
		_ = listener.Close()
		request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, failedURL, nil)
		if _, err := transport.RoundTrip(request); err == nil {
			t.Fatal("closed localhost listener unexpectedly succeeded")
		}
		round11WaitDestroyCount(t, recorder, 1)

		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			_, _ = io.WriteString(writer, "next-after-failure")
		}))
		defer server.Close()
		next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/next", nil)
		response, err := transport.RoundTrip(next)
		if err != nil {
			t.Fatalf("next request after failed cleanup: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != "next-after-failure" {
			t.Fatalf("next after failure body=%q err=%v", string(body), err)
		}
		round11WaitDestroyCount(t, recorder, 2)
	})

	t.Run("canceled", func(t *testing.T) {
		engine := round10NewEngine(t)
		scheduler := newRound12UnbufferedExecutor(t)
		transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
		recorder := round11InstallDestroyRecorder(t, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var startedOnce sync.Once
		var releaseOnce sync.Once
		releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			startedOnce.Do(func() { close(started) })
			<-release
		}))
		defer server.Close()
		defer releaseServer()
		ctx, cancel := context.WithCancel(context.Background())
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/cancel", nil)
		type result struct {
			response *http.Response
			err      error
		}
		resultCh := make(chan result, 1)
		go func() {
			response, err := transport.RoundTrip(request)
			resultCh <- result{response, err}
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("server did not receive cancelable request")
		}
		cancel()
		select {
		case value := <-resultCh:
			if value.err == nil {
				t.Fatal("canceled RoundTrip unexpectedly succeeded")
			}
			if value.response != nil && value.response.Body != nil {
				_ = value.response.Body.Close()
			}
		case <-time.After(5 * time.Second):
			t.Fatal("canceled RoundTrip did not return with unbuffered executor")
		}
		releaseServer()
		round11WaitDestroyCount(t, recorder, 1)

		nextServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			_, _ = io.WriteString(writer, "next-after-cancel")
		}))
		defer nextServer.Close()
		next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, nextServer.URL+"/next", nil)
		response, err := transport.RoundTrip(next)
		if err != nil {
			t.Fatalf("next request after cancel cleanup: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != "next-after-cancel" {
			t.Fatalf("next after cancel body=%q err=%v", string(body), err)
		}
		round11WaitDestroyCount(t, recorder, 2)
	})
}

type round12PausableExecutor struct {
	Executor          Executor
	tasks             chan Runnable
	stop              chan struct{}
	done              chan struct{}
	pause             atomic.Bool
	pausedTaskEntered chan struct{}
	pausedOnce        sync.Once
	stopOnce          sync.Once
}

func newRound12PausableExecutor(t *testing.T) *round12PausableExecutor {
	t.Helper()
	value := &round12PausableExecutor{
		tasks:             make(chan Runnable, 16),
		stop:              make(chan struct{}),
		done:              make(chan struct{}),
		pausedTaskEntered: make(chan struct{}),
	}
	go func() {
		defer close(value.done)
		for {
			select {
			case command := <-value.tasks:
				if value.pause.Load() {
					value.pausedOnce.Do(func() { close(value.pausedTaskEntered) })
					for value.pause.Load() {
						runtime.Gosched()
					}
				}
				command.Run()
				command.Destroy()
			case <-value.stop:
				return
			}
		}
	}()
	value.Executor = NewExecutor(func(_ Executor, command Runnable) { value.tasks <- command })
	t.Cleanup(func() {
		value.stopOnce.Do(func() {
			value.Executor.Destroy()
			close(value.stop)
			<-value.done
		})
	})
	return value
}

// The first Close closes r.cancel and waits; a concurrent second Close used to
// take the `<-r.cancel` branch and return os.ErrClosed immediately, before the
// same request terminal had run. With the terminal task deliberately paused on
// the serial worker, both Close calls must stay blocked. After releasing the
// worker both return (nil / ErrClosed), the callback stub is destroyed once and
// the same RoundTripper still serves the next request.
func TestRound12ConcurrentBodyCloseWaitsForSameTerminal(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := newRound12PausableExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
	recorder := round11InstallDestroyRecorder(t, nil)
	handlerRelease := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-request.Context().Done():
		case <-handlerRelease:
		}
	}))
	defer server.Close()
	defer close(handlerRelease)
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/close-barrier", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if _, ok := response.Body.(*urlResponse); !ok {
		t.Fatalf("response body type = %T, want internal *urlResponse", response.Body)
	}
	scheduler.pause.Store(true)
	firstClose := make(chan error, 1)
	go func() { firstClose <- response.Body.Close() }()
	select {
	case <-scheduler.pausedTaskEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("round12 terminal callback task did not reach paused serial worker")
	}
	secondClose := make(chan error, 1)
	go func() { secondClose <- response.Body.Close() }()
	for name, channel := range map[string]<-chan error{"first": firstClose, "second": secondClose} {
		select {
		case err := <-channel:
			scheduler.pause.Store(false)
			t.Fatalf("%s Close returned %v while terminal cleanup was paused on the worker", name, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	scheduler.pause.Store(false)
	gotNil := 0
	for _, channel := range []<-chan error{firstClose, secondClose} {
		select {
		case err := <-channel:
			if err == nil {
				gotNil++
			} else if !errors.Is(err, os.ErrClosed) {
				t.Fatalf("concurrent Body.Close returned unexpected error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Body.Close did not return after terminal cleanup was released")
		}
	}
	if gotNil != 1 {
		t.Fatalf("concurrent Body.Close nil results = %d, want exactly 1", gotNil)
	}
	round11WaitDestroyCount(t, recorder, 1)

	successServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "next-after-close")
	}))
	defer successServer.Close()
	next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, successServer.URL+"/next", nil)
	nextResponse, err := transport.RoundTrip(next)
	if err != nil {
		t.Fatalf("next request after concurrent Close: %v", err)
	}
	body, err := io.ReadAll(nextResponse.Body)
	_ = nextResponse.Body.Close()
	if err != nil || string(body) != "next-after-close" {
		t.Fatalf("next after Close body=%q err=%v", string(body), err)
	}
	round11WaitDestroyCount(t, recorder, 2)
}

// p is never handed to native. Read must remain blocked (not return via cancel)
// until terminal cleanup has fully closed done. While the worker is deliberately
// holding terminal request.Destroy open, the test overwrites the caller slice;
// after both Read and Close return, none of those bytes changed because native
// owned its own read Buffer and the only copy into p happened before Read could
// return (or was skipped after cancellation).
func TestRound12ReadCancelKeepsCallerSliceOwnedAndWaitsTerminal(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
	handlerRelease := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-request.Context().Done():
		case <-handlerRelease:
		}
	}))
	defer server.Close()
	defer close(handlerRelease)
	destroyEntered := make(chan struct{})
	releaseDestroy := make(chan struct{})
	var releaseOnce sync.Once
	var enteredOnce sync.Once
	readAccepted := make(chan struct{})
	transport.testHooks = &roundTripperTestHooks{
		readRequest: func(request URLRequest, buffer Buffer) Result {
			result := request.Read(buffer)
			if result == ResultSuccess {
				enteredOnce.Do(func() { close(readAccepted) })
			}
			return result
		},
		destroyRequest: func(request URLRequest) {
			close(destroyEntered)
			<-releaseDestroy
			request.Destroy()
		},
	}
	defer releaseOnce.Do(func() { close(releaseDestroy) })
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/read-cancel", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	callerSlice := make([]byte, 4096)
	for i := range callerSlice {
		callerSlice[i] = 0x11
	}
	readDone := make(chan error, 1)
	go func() {
		n, readErr := response.Body.Read(callerSlice)
		if n != 0 {
			readErr = fmt.Errorf("canceled Read returned n=%d err=%v", n, readErr)
		}
		readDone <- readErr
	}()
	select {
	case <-readAccepted:
	case <-time.After(3 * time.Second):
		t.Fatal("native URLRequest.Read was not accepted")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- response.Body.Close() }()
	select {
	case <-destroyEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("terminal request.Destroy did not start")
	}
	select {
	case err := <-readDone:
		t.Fatalf("Read returned %v while terminal request.Destroy was still blocked; p may have been handed back early", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Reuse the caller slice while the accepted native read is still being torn
	// down. Native owns a separate Buffer, so nothing may overwrite this fill.
	for i := range callerSlice {
		callerSlice[i] = 0xA5
	}
	releaseOnce.Do(func() { close(releaseDestroy) })
	select {
	case readErr := <-readDone:
		if readErr == nil {
			t.Fatal("canceled Read returned nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not return after terminal request.Destroy was released")
	}
	select {
	case closeErr := <-closeDone:
		if closeErr != nil {
			t.Fatalf("Body.Close: %v", closeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Body.Close did not return after terminal request.Destroy was released")
	}
	time.Sleep(50 * time.Millisecond)
	for i, value := range callerSlice {
		if value != 0xA5 {
			t.Fatalf("caller slice byte %d changed to %#x after Read returned", i, value)
		}
	}
	transport.testHooks = nil
	nextServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "next-after-read-cancel")
	}))
	defer nextServer.Close()
	next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, nextServer.URL+"/next", nil)
	nextResponse, err := transport.RoundTrip(next)
	if err != nil {
		t.Fatalf("next request after Read cancel: %v", err)
	}
	body, err := io.ReadAll(nextResponse.Body)
	_ = nextResponse.Body.Close()
	if err != nil || string(body) != "next-after-read-cancel" {
		t.Fatalf("next after Read cancel body=%q err=%v", string(body), err)
	}
	round10WaitRegistries(t, 0, 0)
	round10WaitQueueIdle(t, transport.executorQueue)
}
