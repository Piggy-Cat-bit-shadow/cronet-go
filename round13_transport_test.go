//go:build windows && amd64

package cronet

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type round13ExecuteGateExecutor struct {
	Executor Executor
	tasks    chan Runnable
	stop     chan struct{}
	done     chan struct{}

	gateNext atomic.Bool
	paused   chan struct{}
	release  chan struct{}

	pauseOnce sync.Once
	stopOnce  sync.Once
}

func newRound13ExecuteGateExecutor(t *testing.T) *round13ExecuteGateExecutor {
	t.Helper()
	value := &round13ExecuteGateExecutor{
		tasks:   make(chan Runnable, 16),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		paused:  make(chan struct{}),
		release: make(chan struct{}),
	}
	go func() {
		defer close(value.done)
		for {
			select {
			case command := <-value.tasks:
				command.Run()
				command.Destroy()
			case <-value.stop:
				return
			}
		}
	}()
	value.Executor = NewExecutor(func(_ Executor, command Runnable) {
		value.tasks <- command
		if value.gateNext.CompareAndSwap(true, false) {
			value.pauseOnce.Do(func() { close(value.paused) })
			<-value.release
		}
	})
	t.Cleanup(func() {
		value.stopOnce.Do(func() {
			value.Executor.Destroy()
			close(value.stop)
			<-value.done
		})
	})
	return value
}

// The cleanup task may become runnable before the goroutine that called
// Executor.Execute has returned from that native call. done must mean not only
// "worker executed cleanup" but also "the submitter has exited Execute".
// The custom executor enqueues cleanup and then pauses inside Execute; done and
// Body.Read must remain blocked. Only after Execute returns can callback.Destroy
// and finishTerminal run.
func TestRound13DoneWaitsForExecutorExecuteReturn(t *testing.T) {
	engine := round10NewEngine(t)
	gate := newRound13ExecuteGateExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: gate.Executor}
	recorder := round11InstallDestroyRecorder(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "round13-execute-return")
	}))
	defer server.Close()
	transport.testHooks = &roundTripperTestHooks{beforeCleanupSubmit: func() {
		gate.gateNext.Store(true)
	}}
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/execute-return", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	state, ok := response.Body.(*urlResponse)
	if !ok {
		t.Fatalf("response body type = %T, want *urlResponse", response.Body)
	}
	type readResult struct {
		body []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		body, readErr := io.ReadAll(response.Body)
		readDone <- readResult{body: body, err: readErr}
	}()
	select {
	case <-gate.paused:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup submission did not reach paused Execute call")
	}
	if got := recorder.count.Load(); got != 0 {
		t.Fatalf("native callback stub destroyed %d times while submitter was still inside Execute", got)
	}
	select {
	case <-state.done:
		t.Fatal("done closed while submitter was still inside Execute")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case value := <-readDone:
		t.Fatalf("Body.Read returned while submitter was still inside Execute: body=%q err=%v", string(value.body), value.err)
	default:
	}
	close(gate.release)
	select {
	case value := <-readDone:
		if value.err != nil || string(value.body) != "round13-execute-return" {
			t.Fatalf("body after Execute returned = %q err=%v", string(value.body), value.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Body.Read did not complete after Execute returned")
	}
	select {
	case <-state.done:
	default:
		t.Fatal("done is not closed after Execute returned and cleanup completed")
	}
	round11WaitDestroyCount(t, recorder, 1)
	_ = response.Body.Close()

	transport.testHooks = nil
	nextServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "next-after-execute-return")
	}))
	defer nextServer.Close()
	next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, nextServer.URL+"/next", nil)
	nextResponse, err := transport.RoundTrip(next)
	if err != nil {
		t.Fatalf("next RoundTrip after Execute-return barrier: %v", err)
	}
	body, err := io.ReadAll(nextResponse.Body)
	_ = nextResponse.Body.Close()
	if err != nil || string(body) != "next-after-execute-return" {
		t.Fatalf("next request body=%q err=%v", string(body), err)
	}
	round11WaitDestroyCount(t, recorder, 2)
}

// Rejecting a redirect used to call wgDone immediately after Cancel, so
// RoundTrip returned a 3xx while terminal cleanup and the native callback stub
// were still alive, and the NopCloser body gave callers no way to wait. Now the
// terminal callback's finishTerminal is the only wgDone owner; RoundTrip
// returns the 3xx only after executor cleanup (including callback.Destroy).
func TestRound13RejectedRedirectWaitsForStubCleanup(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := round10SerialExecutor(t)
	entered := make(chan uintptr, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseStub := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStub()
	var recorder *round11DestroyRecorder
	recorder = round11InstallDestroyRecorder(t, func(ptr uintptr) {
		recorder.record(ptr)
		entered <- ptr
		<-release
	})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/redirect" {
			http.Redirect(writer, request, "/should-not-follow", http.StatusFound)
			return
		}
		_, _ = io.WriteString(writer, "next-after-rejected-redirect")
	}))
	defer server.Close()
	transport := &RoundTripper{
		Engine:   engine,
		Executor: scheduler.Executor,
		CheckRedirect: func(string) bool {
			return false
		},
	}
	baselineCallbacks := round11CallbackRegistryLen()
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/redirect", nil)
	type result struct {
		response *http.Response
		err      error
	}
	resultCh := make(chan result, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		resultCh <- result{response: response, err: err}
	}()
	var callbackPtr uintptr
	select {
	case callbackPtr = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("native callback stub cleanup never reached paused observer")
	}
	if callbackPtr == 0 || recorder.count.Load() != 1 {
		t.Fatalf("callback stub observer ptr=%#x count=%d, want one nonzero destroy", callbackPtr, recorder.count.Load())
	}
	select {
	case value := <-resultCh:
		t.Fatalf("rejected redirect RoundTrip returned before callback stub cleanup: response=%v err=%v", value.response, value.err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseStub()
	var value result
	select {
	case value = <-resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("rejected redirect RoundTrip did not return after stub cleanup released")
	}
	if value.err != nil {
		t.Fatalf("rejected redirect RoundTrip error: %v", value.err)
	}
	if value.response == nil || value.response.StatusCode != http.StatusFound {
		t.Fatalf("rejected redirect response = %v, want 302", value.response)
	}
	_ = value.response.Body.Close()
	if got := round11CallbackRegistryLen(); got != baselineCallbacks {
		t.Fatalf("callback registry after rejected redirect = %d, want baseline %d", got, baselineCallbacks)
	}
	round11WaitDestroyCount(t, recorder, 1)

	next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/next", nil)
	nextResponse, err := transport.RoundTrip(next)
	if err != nil {
		t.Fatalf("next request after rejected redirect: %v", err)
	}
	body, err := io.ReadAll(nextResponse.Body)
	_ = nextResponse.Body.Close()
	if err != nil || string(body) != "next-after-rejected-redirect" {
		t.Fatalf("next after rejected redirect body=%q err=%v", string(body), err)
	}
	round11WaitDestroyCount(t, recorder, 2)
}

// Empty Read slices must not submit a zero-sized Buffer (native would complete
// it as a successful empty read and silently truncate the body).
func TestRound13EmptyReadPreservesBody(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "round13-empty-slice-body")
	}))
	defer server.Close()
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/empty-read", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	for _, empty := range [][]byte{nil, make([]byte, 0)} {
		n, readErr := response.Body.Read(empty)
		if n != 0 || readErr != nil {
			t.Fatalf("empty Read = (%d,%v), want (0,nil)", n, readErr)
		}
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != "round13-empty-slice-body" {
		t.Fatalf("body after empty Read = %q err=%v", string(body), err)
	}
}

// InitWithAlloc returns void. A zero-size result for a non-empty p must not be
// submitted to URLRequest.Read; fail with a clear error, destroy the local
// Buffer once and let terminal Cancel destroy the request once.
func TestRound13ReadAllocationFailureExplicitAndCleanupOnce(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: scheduler.Executor}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "round13-read-allocation-body")
	}))
	defer server.Close()
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	var readCalls atomic.Int32
	var destroyedRequests atomic.Int32
	var bufferCallbacks atomic.Int32
	var localBufferCallback BufferCallback
	transport.testHooks = &roundTripperTestHooks{
		newBuffer: func([]byte) Buffer {
			buffer := NewBuffer()
			callback := NewBufferCallback(func(BufferCallback, Buffer) { bufferCallbacks.Add(1) })
			// Zero-size initialized Buffer models the failed InitWithAlloc:
			// pointer valid, Size()==0, callback exists to observe exactly one
			// local Destroy.
			buffer.InitWithDataAndCallback([]byte{}, callback)
			localBufferCallback = callback
			return buffer
		},
		readRequest: func(request URLRequest, buffer Buffer) Result {
			readCalls.Add(1)
			return request.Read(buffer)
		},
		destroyRequest: func(request URLRequest) {
			destroyedRequests.Add(1)
			request.Destroy()
		},
	}
	request, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/allocation-failure", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	n, readErr := response.Body.Read(make([]byte, 128))
	if n != 0 || readErr == nil {
		t.Fatalf("Read with failed buffer allocation = (%d,%v), want (0, explicit error)", n, readErr)
	}
	for _, want := range []string{"RoundTripper read buffer allocation failed", "want 128 bytes", "got 0"} {
		if !strings.Contains(readErr.Error(), want) {
			t.Fatalf("allocation failure error %q does not contain %q", readErr.Error(), want)
		}
	}
	if got := readCalls.Load(); got != 0 {
		t.Fatalf("URLRequest.Read was called %d times for failed local allocation, want 0", got)
	}
	if got := bufferCallbacks.Load(); got != 1 {
		t.Fatalf("local Buffer Destroy callback count = %d, want exactly 1", got)
	}
	if got := destroyedRequests.Load(); got != 1 {
		t.Fatalf("URLRequest.Destroy count = %d, want exactly 1", got)
	}
	if localBufferCallback.ptr != 0 {
		localBufferCallback.Destroy()
	}
	_ = response.Body.Close()
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10WaitQueueIdle(t, transport.executorQueue)

	transport.testHooks = nil
	next, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/next", nil)
	nextResponse, err := transport.RoundTrip(next)
	if err != nil {
		t.Fatalf("next request after allocation failure: %v", err)
	}
	body, err := io.ReadAll(nextResponse.Body)
	_ = nextResponse.Body.Close()
	if err != nil || string(body) != "round13-read-allocation-body" {
		t.Fatalf("next after allocation failure body=%q err=%v", string(body), err)
	}
}
