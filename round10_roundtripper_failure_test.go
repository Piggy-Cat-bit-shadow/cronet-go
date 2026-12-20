package cronet

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type round10Executor struct {
	Executor
	stop func()
}

func round10NewEngine(t *testing.T) Engine {
	t.Helper()
	params := NewEngineParams()
	params.SetEnableCheckResult(false)
	engine := NewEngine()
	if got := engine.StartWithParams(params); got != ResultSuccess {
		params.Destroy()
		engine.Destroy()
		t.Fatalf("start Round10 engine: %v", got)
	}
	params.Destroy()
	t.Cleanup(func() {
		engine.Shutdown()
		engine.Destroy()
	})
	return engine
}

func round10SerialExecutor(t *testing.T) *round10Executor {
	t.Helper()
	tasks := make(chan Runnable, 64)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for command := range tasks {
			command.Run()
			command.Destroy()
		}
	}()
	executor := NewExecutor(func(_ Executor, command Runnable) { tasks <- command })
	var stopOnce atomic.Bool
	stop := func() {
		if stopOnce.CompareAndSwap(false, true) {
			executor.Destroy()
			close(tasks)
			<-stopped
		}
	}
	t.Cleanup(stop)
	return &round10Executor{Executor: executor, stop: stop}
}

func round10RegistryCounts() (requests int, callbacks int) {
	urlRequestLifecycleAccess.Lock()
	requests = len(urlRequestUsed)
	urlRequestLifecycleAccess.Unlock()
	urlRequestCallbackAccess.RLock()
	callbacks = len(urlRequestCallbackMap)
	urlRequestCallbackAccess.RUnlock()
	return
}

func round10UploadProviderCount() int {
	uploadDataAccess.RLock()
	defer uploadDataAccess.RUnlock()
	return len(uploadDataProviderMap)
}

func round10WaitRegistries(t *testing.T, baselineRequests, baselineCallbacks int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		requests, callbacks := round10RegistryCounts()
		if requests == baselineRequests && callbacks == baselineCallbacks {
			return
		}
		time.Sleep(time.Millisecond)
	}
	requests, callbacks := round10RegistryCounts()
	t.Fatalf("RoundTripper failure leaked registries: requests=%d (want %d), callbacks=%d (want %d)",
		requests, baselineRequests, callbacks, baselineCallbacks)
}

func round10QueueIdle(queue *roundTripperExecutorQueue) bool {
	if queue == nil {
		return true
	}
	queue.access.Lock()
	defer queue.access.Unlock()
	return len(queue.queue) == 0 && !queue.running
}

func round10WaitQueueIdle(t *testing.T, queue *roundTripperExecutorQueue) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if round10QueueIdle(queue) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("RoundTripper executor queue did not drain after failure")
}

type round10RoundTripResult struct {
	response *http.Response
	err      error
}

func round10DoRoundTrip(t *testing.T, transport *RoundTripper, request *http.Request) round10RoundTripResult {
	t.Helper()
	result := make(chan round10RoundTripResult, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		result <- round10RoundTripResult{response: response, err: err}
	}()
	select {
	case value := <-result:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("RoundTripper.RoundTrip did not return after a synchronous result failure")
		return round10RoundTripResult{}
	}
}

func round10AssertSecondRequestWorks(t *testing.T, transport *RoundTripper, baselineRequests, baselineCallbacks int) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "round10-next-request")
	}))
	defer server.Close()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/next", nil)
	if err != nil {
		t.Fatalf("make follow-up request: %v", err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("second RoundTrip after failure: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read second response: %v", err)
	}
	if string(body) != "round10-next-request" {
		t.Fatalf("second response body = %q", string(body))
	}
	_ = response.Body.Close()
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10WaitQueueIdle(t, transport.executorQueue)
}

func TestRound10RoundTripperInitFailureReturnsErrorAndSecondRequestWorks(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	// Empty URL reaches native InitWithParams with a real -305 Result; the
	// engine has CheckResult disabled so this is an error return, not CHECK.
	invalid := &http.Request{Method: http.MethodGet, URL: &url.URL{}, Header: make(http.Header)}
	result := round10DoRoundTrip(t, transport, invalid)
	if result.err == nil || result.response != nil {
		t.Fatalf("Init failure RoundTrip = (%v, %v), want non-nil error and nil response", result.response, result.err)
	}
	if !strings.Contains(result.err.Error(), "InitWithParams") || !strings.Contains(result.err.Error(), "-305") {
		t.Fatalf("Init failure error = %v, want operation and -305 result", result.err)
	}
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10AssertSecondRequestWorks(t, transport, baselineRequests, baselineCallbacks)
}

func TestRound10RoundTripperStartFailureReturnsErrorAndSecondRequestWorks(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()
	transport.testHooks = &roundTripperTestHooks{startRequest: func(URLRequest) Result {
		return ResultIllegalStateRequestNotStarted
	}}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "must not be reached")
	}))
	defer server.Close()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/start-fail", nil)
	if err != nil {
		t.Fatalf("make request: %v", err)
	}
	result := round10DoRoundTrip(t, transport, request)
	if result.err == nil || result.response != nil {
		t.Fatalf("Start failure RoundTrip = (%v, %v), want non-nil error and nil response", result.response, result.err)
	}
	if !strings.Contains(result.err.Error(), "Start") || !strings.Contains(result.err.Error(), "-207") {
		t.Fatalf("Start failure error = %v, want operation and -207 result", result.err)
	}
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	transport.testHooks = nil
	round10AssertSecondRequestWorks(t, transport, baselineRequests, baselineCallbacks)
}

func TestRound10RoundTripperReadFailureReleasesBufferAndNextRequestWorks(t *testing.T) {
	engine := round10NewEngine(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "body")
	}))
	defer server.Close()
	transport := &RoundTripper{Engine: engine} // default queued executor
	defer transport.close()
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	var readBuffer Buffer
	var readBufferCallback BufferCallback
	var destroyed atomic.Int32
	transport.testHooks = &roundTripperTestHooks{
		newBuffer: func(data []byte) Buffer {
			buffer := NewBuffer()
			callback := NewBufferCallback(func(BufferCallback, Buffer) { destroyed.Add(1) })
			buffer.InitWithDataAndCallback(data, callback)
			readBuffer = buffer
			readBufferCallback = callback
			return buffer
		},
		readRequest: func(URLRequest, Buffer) Result {
			return ResultIllegalStateUnexpectedRead
		},
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/read-fail", nil)
	if err != nil {
		t.Fatalf("make request: %v", err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("RoundTrip before read failure: %v", err)
	}
	buffer := make([]byte, 64)
	n, readErr := response.Body.Read(buffer)
	if n != 0 || readErr == nil {
		t.Fatalf("Read after result failure = (%d, %v), want (0, non-nil)", n, readErr)
	}
	if !strings.Contains(readErr.Error(), "Read") || !strings.Contains(readErr.Error(), "-209") {
		t.Fatalf("Read failure error = %v, want operation and -209 result", readErr)
	}
	if readBuffer.ptr == 0 {
		t.Fatal("test hook did not capture the read Buffer")
	}
	if got := destroyed.Load(); got != 1 {
		t.Fatalf("failed Read destroyed Buffer callback %d times, want 1", got)
	}
	// The failed buffer is destroyed by RoundTripper. Also destroy the test's
	// callback stub, which the callback wrapper removed from its live map.
	if readBufferCallback.ptr != 0 {
		readBufferCallback.Destroy()
	}
	_ = response.Body.Close()
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10WaitQueueIdle(t, transport.executorQueue)

	transport.testHooks = nil
	round10AssertSecondRequestWorks(t, transport, baselineRequests, baselineCallbacks)
}

type round10CountingBody struct {
	reader strings.Reader
	closed atomic.Bool
}

func (b *round10CountingBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *round10CountingBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestRound10RoundTripperInitAndStartFailureReleaseRequestBody(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()
	baselineUploads := round10UploadProviderCount()

	initBody := &round10CountingBody{reader: *strings.NewReader("init-failure-body")}
	initRequest := &http.Request{Method: http.MethodPost, URL: &url.URL{}, Header: make(http.Header), Body: initBody, ContentLength: int64(initBody.reader.Len())}
	initResult := round10DoRoundTrip(t, transport, initRequest)
	if initResult.err == nil || !strings.Contains(initResult.err.Error(), "InitWithParams") {
		t.Fatalf("Init failure with body = %v", initResult.err)
	}
	if !initBody.closed.Load() {
		t.Fatal("Init failure did not close the request Body")
	}
	if got := round10UploadProviderCount(); got != baselineUploads {
		t.Fatalf("Init failure left upload provider registry count %d, want %d", got, baselineUploads)
	}
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "must not be reached")
	}))
	defer server.Close()
	transport.testHooks = &roundTripperTestHooks{startRequest: func(URLRequest) Result {
		return ResultIllegalStateRequestNotStarted
	}}
	startBody := &round10CountingBody{reader: *strings.NewReader("start-failure-body")}
	startRequest, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/start-fail-body", startBody)
	if err != nil {
		t.Fatalf("make body request: %v", err)
	}
	startResult := round10DoRoundTrip(t, transport, startRequest)
	if startResult.err == nil || !strings.Contains(startResult.err.Error(), "Start") {
		t.Fatalf("Start failure with body = %v", startResult.err)
	}
	if !startBody.closed.Load() {
		t.Fatal("Start failure did not close the request Body")
	}
	if got := round10UploadProviderCount(); got != baselineUploads {
		t.Fatalf("Start failure left upload provider registry count %d, want %d", got, baselineUploads)
	}
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
}

// Same E865 engine and normal RoundTripper path without failure hooks: cancel
// an in-flight request, then send a second request over the same transport.
func TestRound10RoundTripperCancelThenSecondRequest(t *testing.T) {
	engine := round10NewEngine(t)
	executor := round10SerialExecutor(t)
	transport := &RoundTripper{Engine: engine, Executor: executor.Executor}
	baselineRequests, baselineCallbacks := round10RegistryCounts()

	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(writer, "late")
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/cancel", nil)
	if err != nil {
		t.Fatalf("make cancellable request: %v", err)
	}
	resultCh := make(chan round10RoundTripResult, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		resultCh <- round10RoundTripResult{response: response, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellable request did not reach server")
	}
	cancel()
	select {
	case value := <-resultCh:
		if value.err == nil {
			t.Fatalf("canceled RoundTrip unexpectedly succeeded: %v", value.response)
		}
		if value.response != nil && value.response.Body != nil {
			_ = value.response.Body.Close()
		}
	case <-time.After(4 * time.Second):
		t.Fatal("RoundTripper.RoundTrip waited past context cancellation")
	}
	close(release)
	round10WaitRegistries(t, baselineRequests, baselineCallbacks)
	round10AssertSecondRequestWorks(t, transport, baselineRequests, baselineCallbacks)
}
