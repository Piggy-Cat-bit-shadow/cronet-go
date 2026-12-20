//go:build with_purego

package cronet

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func requestAuditMapHasCallback(ptr uintptr) bool {
	urlRequestCallbackAccess.RLock()
	_, ok := urlRequestCallbackMap[ptr]
	urlRequestCallbackAccess.RUnlock()
	return ok
}

func requestAuditMapHasRunnable(ptr uintptr) bool {
	runnableAccess.RLock()
	_, ok := runnableMap[ptr]
	runnableAccess.RUnlock()
	return ok
}

func requestAuditMapHasUploadProvider(ptr uintptr) bool {
	uploadDataAccess.RLock()
	_, ok := uploadDataProviderMap[ptr]
	uploadDataAccess.RUnlock()
	return ok
}

func requestAuditSerialExecutor(t *testing.T) (Executor, func()) {
	t.Helper()
	tasks := make(chan Runnable, 64)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for command := range tasks {
			command.Run()
			command.Destroy()
		}
	}()
	executor := NewExecutor(func(_ Executor, command Runnable) {
		tasks <- command
	})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			executor.Destroy()
			close(tasks)
			<-workerDone
		})
	}
	return executor, stop
}

type requestAuditCallback struct{}

func (*requestAuditCallback) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}
func (*requestAuditCallback) OnResponseStarted(URLRequestCallback, URLRequest, URLResponseInfo) {}
func (*requestAuditCallback) OnReadCompleted(URLRequestCallback, URLRequest, URLResponseInfo, Buffer, int64) {
}
func (*requestAuditCallback) OnSucceeded(URLRequestCallback, URLRequest, URLResponseInfo) {}
func (*requestAuditCallback) OnFailed(URLRequestCallback, URLRequest, URLResponseInfo, Error) {
}
func (*requestAuditCallback) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {}

type requestAuditUploadProvider struct{}

func (*requestAuditUploadProvider) Length(UploadDataProvider) int64 { return 0 }
func (*requestAuditUploadProvider) Read(UploadDataProvider, UploadDataSink, Buffer) {
}
func (*requestAuditUploadProvider) Rewind(UploadDataProvider, UploadDataSink) {}
func (*requestAuditUploadProvider) Close(UploadDataProvider)                  {}

func TestRequestExecutorAuditDestroyReleasesRegistryEntries(t *testing.T) {
	t.Run("Runnable.Destroy_without_Run", func(t *testing.T) {
		r := NewRunnable(func(Runnable) {})
		ptr := r.ptr
		r.Destroy()
		if requestAuditMapHasRunnable(ptr) {
			t.Fatalf("Runnable.Destroy left %#x in runnableMap", ptr)
		}
		// Remove the entry even when the assertion above fails, so later runs
		// measure this allocation rather than an earlier failure.
		runnableAccess.Lock()
		delete(runnableMap, ptr)
		runnableAccess.Unlock()
	})

	t.Run("URLRequestCallback.Destroy_without_terminal", func(t *testing.T) {
		c := NewURLRequestCallback(&requestAuditCallback{})
		ptr := c.ptr
		c.Destroy()
		if requestAuditMapHasCallback(ptr) {
			t.Fatalf("URLRequestCallback.Destroy left %#x in urlRequestCallbackMap", ptr)
		}
		urlRequestCallbackAccess.Lock()
		delete(urlRequestCallbackMap, ptr)
		urlRequestCallbackAccess.Unlock()
	})

	t.Run("UploadDataProvider.Destroy_without_Close", func(t *testing.T) {
		p := NewUploadDataProvider(&requestAuditUploadProvider{})
		ptr := p.ptr
		p.Destroy()
		if requestAuditMapHasUploadProvider(ptr) {
			t.Fatalf("UploadDataProvider.Destroy left %#x in uploadDataProviderMap", ptr)
		}
		uploadDataAccess.Lock()
		delete(uploadDataProviderMap, ptr)
		uploadDataAccess.Unlock()
	})

	t.Run("BufferCallback.Destroy_without_OnDestroy", func(t *testing.T) {
		c := NewBufferCallback(func(BufferCallback, Buffer) {})
		ptr := c.ptr
		c.Destroy()
		bufferCallbackAccess.RLock()
		_, exists := bufferCallbackMap[ptr]
		bufferCallbackAccess.RUnlock()
		if exists {
			bufferCallbackAccess.Lock()
			delete(bufferCallbackMap, ptr)
			bufferCallbackAccess.Unlock()
			t.Fatalf("BufferCallback.Destroy left %#x in bufferCallbackMap", ptr)
		}
	})
}

func TestRequestExecutorAuditStatusListenerReuse(t *testing.T) {
	engineParams := NewEngineParams()
	engineParams.SetEnableCheckResult(false)
	engine := NewEngine()
	if got := engine.StartWithParams(engineParams); got != ResultSuccess {
		engineParams.Destroy()
		engine.Destroy()
		t.Fatalf("start engine: %v", got)
	}
	engineParams.Destroy()
	defer engine.Destroy()
	defer engine.Shutdown()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()
	callback := NewURLRequestCallback(&requestAuditCallback{})
	params := NewURLRequestParams()
	request := NewURLRequest()
	result := request.InitWithParams(engine, "http://127.0.0.1:1/", params, callback, executor)
	if result != ResultSuccess {
		params.Destroy()
		request.Destroy()
		callback.Destroy()
		t.Fatalf("init request: %v", result)
	}
	defer request.Destroy()
	defer params.Destroy()
	defer callback.Destroy()

	var statusCalls atomic.Int32
	listener := NewURLRequestStatusListener(func(_ URLRequestStatusListener, status URLRequestStatusListenerStatus) {
		if status != URLRequestStatusListenerStatusInvalid {
			t.Errorf("unstarted GetStatus status = %v, want Invalid", status)
		}
		statusCalls.Add(1)
	})
	defer listener.Destroy()

	// GetStatus before Start posts a single INVALID reply. Reusing the same
	// listener is valid: the native library keeps one reply per GetStatus
	// call (status_listeners_ is an unordered_multiset).
	request.GetStatus(listener)
	request.GetStatus(listener)
	waitDeadline := time.After(5 * time.Second)
	for statusCalls.Load() != 2 {
		select {
		case <-waitDeadline:
			t.Fatalf("two GetStatus calls with one listener produced %d callbacks, want 2", statusCalls.Load())
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func requestAuditNewEngine(t *testing.T) Engine {
	t.Helper()
	engineParams := NewEngineParams()
	engineParams.SetEnableCheckResult(false)
	engine := NewEngine()
	if got := engine.StartWithParams(engineParams); got != ResultSuccess {
		engineParams.Destroy()
		engine.Destroy()
		t.Fatalf("start engine: %v", got)
	}
	engineParams.Destroy()
	return engine
}

func TestRequestExecutorAuditRejectedRedirectFinishesRequest(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "unexpected final request")
	}))
	defer server.Close()

	urlRequestCallbackAccess.RLock()
	before := make(map[uintptr]struct{}, len(urlRequestCallbackMap))
	for ptr := range urlRequestCallbackMap {
		before[ptr] = struct{}{}
	}
	urlRequestCallbackAccess.RUnlock()

	var handler *urlResponse
	var callbackPtr uintptr
	transport := &RoundTripper{
		Engine:   engine,
		Executor: executor,
		CheckRedirect: func(string) bool {
			// The rejected redirect now waits for the single terminal cleanup
			// before RoundTrip returns, so the callback has already left the Go
			// registry by then. Capture the handler while the redirect callback
			// is still live to inspect that same handler afterwards.
			urlRequestCallbackAccess.RLock()
			for ptr, entry := range urlRequestCallbackMap {
				if _, existed := before[ptr]; !existed {
					handler, _ = entry.handler.(*urlResponse)
					callbackPtr = ptr
				}
			}
			urlRequestCallbackAccess.RUnlock()
			return false
		},
	}
	req, err := http.NewRequest(http.MethodGet, server.URL+"/redirect", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusFound)
	}

	if handler == nil {
		t.Fatal("could not locate the request callback handler")
	}
	cleanup := func() {
		_ = resp.Body.Close()
		select {
		case <-handler.done:
		case <-time.After(5 * time.Second):
			t.Logf("cleanup: handler.done did not close; forcing Cancel")
			// The buggy rejection path already called wg.Done directly. Mark
			// wgDone as consumed for this cleanup so close() cannot call
			// wg.Done a second time and mask the original failure with a
			// WaitGroup panic.
			handler.wgDone.Do(func() {})
			handler.request.Cancel()
			select {
			case <-handler.done:
			case <-time.After(5 * time.Second):
				t.Logf("cleanup: handler.done still not closed")
			}
		}
	}
	defer cleanup()

	select {
	case <-handler.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("rejected redirect returned a response but request/OnCanceled never completed; callback %#x remains registered=%v", callbackPtr, requestAuditMapHasCallback(callbackPtr))
	}
	deadline := time.After(2 * time.Second)
	for requestAuditMapHasCallback(callbackPtr) {
		select {
		case <-deadline:
			t.Fatalf("terminal callback did not release registry entry %#x", callbackPtr)
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func TestRequestExecutorAuditDestroyedAddressReuseEvidence(t *testing.T) {
	var firstPtr uintptr
	reused := 0
	for i := 0; i < 16; i++ {
		c := NewURLRequestCallback(&requestAuditCallback{})
		if i == 0 {
			firstPtr = c.ptr
		} else if c.ptr == firstPtr {
			reused++
		}
		c.Destroy()
	}
	t.Logf("callback pointer %#x reused %d/15 times", firstPtr, reused)

	firstPtr = 0
	reused = 0
	for i := 0; i < 16; i++ {
		r := NewRunnable(func(Runnable) {})
		if i == 0 {
			firstPtr = r.ptr
		} else if r.ptr == firstPtr {
			reused++
		}
		r.Destroy()
	}
	t.Logf("runnable pointer %#x reused %d/15 times", firstPtr, reused)
}

type requestAuditReentrantCallback struct {
	self       URLRequestCallback
	onTerminal func()
}

func (*requestAuditReentrantCallback) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}
func (*requestAuditReentrantCallback) OnResponseStarted(URLRequestCallback, URLRequest, URLResponseInfo) {
}
func (*requestAuditReentrantCallback) OnReadCompleted(URLRequestCallback, URLRequest, URLResponseInfo, Buffer, int64) {
}
func (h *requestAuditReentrantCallback) OnSucceeded(URLRequestCallback, URLRequest, URLResponseInfo) {
	h.onTerminal()
}
func (*requestAuditReentrantCallback) OnFailed(URLRequestCallback, URLRequest, URLResponseInfo, Error) {
}
func (*requestAuditReentrantCallback) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {
}

func TestRequestExecutorAuditTerminalCleanupDoesNotDeleteReplacementCallback(t *testing.T) {
	var c1, c2 URLRequestCallback
	var replacement *requestAuditReentrantCallback
	c1Handler := &requestAuditReentrantCallback{}
	c1Handler.self = URLRequestCallback{}
	c1Handler.onTerminal = func() {
		c1.Destroy()
		replacement = &requestAuditReentrantCallback{onTerminal: func() {}}
		c2 = NewURLRequestCallback(replacement)
	}
	c1 = NewURLRequestCallback(c1Handler)
	c1Handler.self = c1

	onSucceededCallback(c1.ptr, 0, 0)
	if c2.ptr != c1.ptr {
		c2.Destroy()
		t.Fatalf("allocator did not reuse callback address: c1=%#x c2=%#x", c1.ptr, c2.ptr)
	}
	if got := instanceOfURLRequestCallback(c2.ptr); got == nil {
		c2.Destroy()
		t.Fatalf("terminal cleanup deleted replacement callback at reused address %#x", c2.ptr)
	}
	var secondCalls atomic.Int32
	replacement.onTerminal = func() { secondCalls.Add(1) }
	onSucceededCallback(c2.ptr, 0, 0)
	c2.Destroy()
	if got := secondCalls.Load(); got != 1 {
		t.Fatalf("replacement callback received %d callbacks, want 1", got)
	}
}

type requestAuditABAProvider struct {
	self    UploadDataProvider
	onClose func()
}

func (*requestAuditABAProvider) Length(UploadDataProvider) int64 { return 0 }
func (*requestAuditABAProvider) Read(UploadDataProvider, UploadDataSink, Buffer) {
}
func (*requestAuditABAProvider) Rewind(UploadDataProvider, UploadDataSink) {}
func (h *requestAuditABAProvider) Close(UploadDataProvider)                { h.onClose() }

type requestAuditFixedLengthProvider struct {
	length int64
}

func (h *requestAuditFixedLengthProvider) Length(UploadDataProvider) int64 { return h.length }
func (*requestAuditFixedLengthProvider) Read(UploadDataProvider, UploadDataSink, Buffer) {
}
func (*requestAuditFixedLengthProvider) Rewind(UploadDataProvider, UploadDataSink) {}
func (*requestAuditFixedLengthProvider) Close(UploadDataProvider)                  {}

func TestRequestExecutorAuditCloseDoesNotDeleteReplacementUploadProvider(t *testing.T) {
	replaced := make(chan struct{})
	proceed := make(chan struct{})
	var replacement UploadDataProvider
	var replacementPtr uintptr
	first := &requestAuditABAProvider{}
	first.onClose = func() {
		first.self.Destroy()
		close(replaced)
		<-proceed
	}
	provider := NewUploadDataProvider(first)
	first.self = provider

	go func() {
		<-replaced
		replacement = NewUploadDataProvider(&requestAuditFixedLengthProvider{length: 77})
		replacementPtr = replacement.ptr
		close(proceed)
	}()

	onCloseCallback(provider.ptr)
	if replacementPtr != provider.ptr {
		replacement.Destroy()
		t.Fatalf("allocator did not reuse upload-provider address: first=%#x replacement=%#x", provider.ptr, replacementPtr)
	}
	if got := onGetLengthCallback(replacementPtr); got != 77 {
		replacement.Destroy()
		t.Fatalf("replacement upload provider lost its registry entry: Length callback returned %d, want 77", got)
	}
	replacement.Destroy()
}

func TestRequestExecutorAuditBufferDestroyDoesNotDeleteReplacementCallback(t *testing.T) {
	var first, replacement BufferCallback
	var replacementCalls atomic.Int32
	first = NewBufferCallback(func(self BufferCallback, _ Buffer) {
		self.Destroy()
		replacement = NewBufferCallback(func(BufferCallback, Buffer) {
			replacementCalls.Add(1)
		})
	})

	onBufferDestroyCallback(first.ptr, 0)
	if replacement.ptr != first.ptr {
		replacement.Destroy()
		t.Fatalf("allocator did not reuse buffer-callback address: first=%#x replacement=%#x", first.ptr, replacement.ptr)
	}
	onBufferDestroyCallback(replacement.ptr, 0)
	replacement.Destroy()
	if got := replacementCalls.Load(); got != 1 {
		t.Fatalf("replacement buffer callback received %d callbacks, want 1", got)
	}
}

func TestRequestExecutorAuditRoundTripperGET(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "audit-body")
	}))
	defer server.Close()

	transport := &RoundTripper{Engine: engine, Executor: executor}
	req, err := http.NewRequest(http.MethodGet, server.URL+"/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read body: %v", readErr)
	}
	// Close-after-EOF currently reports os.ErrClosed; that separate behavior is
	// recorded in AUDIT.md rather than asserted by this lifecycle smoke test.
	_ = resp.Body.Close()
	if string(body) != "audit-body" {
		t.Fatalf("body = %q, want %q", body, "audit-body")
	}
}

func TestRequestExecutorAuditRoundTripperDefaultExecutorSerializesTasks(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()

	// No caller Executor: RoundTrip creates the internal default executor.
	transport := &RoundTripper{Engine: engine}
	defer transport.close()
	req, err := http.NewRequest(http.MethodGet, server.URL+"/init", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if transport.Executor.ptr == 0 {
		t.Fatal("RoundTripper did not create its default executor")
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	first := NewRunnable(func(Runnable) {
		close(firstStarted)
		<-releaseFirst
	})
	secondRan := make(chan struct{})
	second := NewRunnable(func(Runnable) { close(secondRan) })
	defer release()

	transport.Executor.Execute(first)
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first task did not start")
	}
	transport.Executor.Execute(second)

	secondRanEarly := false
	select {
	case <-secondRan:
		secondRanEarly = true
	case <-time.After(150 * time.Millisecond):
	}
	release()
	if !secondRanEarly {
		select {
		case <-secondRan:
		case <-time.After(5 * time.Second):
			t.Fatal("second task did not run after first task completed")
		}
	}
	waitDeadline := time.After(5 * time.Second)
	for requestAuditMapHasRunnable(first.ptr) || requestAuditMapHasRunnable(second.ptr) {
		select {
		case <-waitDeadline:
			t.Fatalf("queued Runnable cleanup did not finish: first=%v second=%v",
				requestAuditMapHasRunnable(first.ptr), requestAuditMapHasRunnable(second.ptr))
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if secondRanEarly {
		t.Fatal("RoundTripper default executor ran a queued task concurrently instead of serializing it")
	}
}

func TestRequestExecutorAuditCanceledReadReleasesDeliveredBuffer(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	taskCh := make(chan Runnable, 16)
	var queued atomic.Int32
	var completed atomic.Int32
	var pause atomic.Bool
	executor := NewExecutor(func(_ Executor, command Runnable) {
		queued.Add(1)
		taskCh <- command
	})
	defer executor.Destroy()
	stop := make(chan struct{})
	var workerDone sync.WaitGroup
	workerDone.Add(1)
	go func() {
		defer workerDone.Done()
		for {
			select {
			case command := <-taskCh:
				for pause.Load() {
					runtime.Gosched()
				}
				command.Run()
				completed.Add(1)
				command.Destroy()
			case <-stop:
				return
			}
		}
	}()
	defer func() {
		close(stop)
		workerDone.Wait()
	}()

	serve := make(chan struct{})
	var serveOnce sync.Once
	releaseServer := func() { serveOnce.Do(func() { close(serve) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "x")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-serve
		_, _ = io.WriteString(w, "body-after-cancel")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer server.Close()
	defer releaseServer()

	urlRequestCallbackAccess.RLock()
	before := make(map[uintptr]struct{}, len(urlRequestCallbackMap))
	for ptr := range urlRequestCallbackMap {
		before[ptr] = struct{}{}
	}
	urlRequestCallbackAccess.RUnlock()

	transport := &RoundTripper{Engine: engine, Executor: executor}
	req, err := http.NewRequest(http.MethodGet, server.URL+"/slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	var handler *urlResponse
	urlRequestCallbackAccess.RLock()
	for ptr, entry := range urlRequestCallbackMap {
		if _, existed := before[ptr]; !existed {
			handler, _ = entry.handler.(*urlResponse)
		}
	}
	urlRequestCallbackAccess.RUnlock()
	if handler == nil {
		t.Fatal("could not locate the request callback handler")
	}
	// Pause callback delivery after OnResponseStarted. Then issue Read without
	// a goroutine waiting on r.read, let the server make OnReadCompleted
	// runnable, and reproduce the Close() prefix (cancel is closed while the
	// callback has not yet been admitted). This is the interleaving where
	// native already released the Buffer to OnReadCompleted but the Go handler
	// takes the cancel branch instead of delivering bytes.
	pause.Store(true)
	for completed.Load() < 1 {
		runtime.Gosched()
	}
	data := make([]byte, 32)
	var destroyed atomic.Int32
	bufferCallback := NewBufferCallback(func(BufferCallback, Buffer) {
		destroyed.Add(1)
	})
	buffer := NewBuffer()
	buffer.InitWithDataAndCallback(data, bufferCallback)
	handler.access.Lock()
	handler.readBuffer = buffer
	handler.access.Unlock()
	if result := handler.request.Read(buffer); result != ResultSuccess {
		buffer.Destroy()
		bufferCallback.Destroy()
		t.Fatalf("Read: %v", result)
	}
	releaseServer()

	deadline := time.After(5 * time.Second)
	for queued.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("OnReadCompleted was not queued; queued=%d", queued.Load())
		default:
			runtime.Gosched()
		}
	}

	// Close begins here. If OnReadCompleted passed its native IsDone check
	// before Cancel() ran, its Go handler will observe this closed channel.
	handler.access.Lock()
	close(handler.cancel)
	handler.access.Unlock()
	pause.Store(false)

	for completed.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("OnReadCompleted did not finish; completed=%d queued=%d", completed.Load(), queued.Load())
		default:
			runtime.Gosched()
		}
	}

	// Complete the Close prefix now that the callback has returned.
	handler.request.Cancel()
	select {
	case <-handler.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("injected canceled read did not reach terminal callback")
	}
	dropped := handler.readBuffer.ptr != 0
	dropPtr := handler.readBuffer.ptr
	destroyedBeforeCleanup := destroyed.Load()
	if destroyed.Load() == 0 {
		buffer.Destroy()
	}
	bufferCallback.Destroy()
	if dropped || destroyedBeforeCleanup != 1 {
		t.Fatalf("OnReadCompleted after cancel closed dropped an app-owned Buffer: readBuffer=%#x destroyed=%d", dropPtr, destroyedBeforeCleanup)
	}
}

func TestRequestExecutorAuditFinishedInfoListenerDestroyOnce(t *testing.T) {
	listener := NewURLRequestFinishedInfoListener(func(URLRequestFinishedInfoListener, RequestFinishedInfo, URLResponseInfo, Error) {})
	// This is a lifecycle smoke test: the pre-fix purego Destroy called
	// RequestFinishedInfoListenerDestroy twice (once in destroy(), once in
	// Destroy), which crashes or corrupts the native heap.
	listener.Destroy()
}

func TestRequestExecutorAuditRoundTripperPOSTUpload(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()

	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- string(body)
		_, _ = io.WriteString(w, "upload-ok")
	}))
	defer server.Close()

	transport := &RoundTripper{Engine: engine, Executor: executor}
	req, err := http.NewRequest(http.MethodPost, server.URL+"/upload", strings.NewReader("upload-body"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}
	if string(body) != "upload-ok" {
		t.Fatalf("response body = %q, want upload-ok", body)
	}
	select {
	case got := <-received:
		if got != "upload-body" {
			t.Fatalf("upload body = %q, want upload-body", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not observe upload body")
	}
}

func TestRequestExecutorAuditReadReleasesMutexWhenDoneClosesBeforeLock(t *testing.T) {
	r := &urlResponse{
		read:   make(chan int, 1),
		cancel: make(chan struct{}),
		done:   make(chan struct{}),
	}
	r.access.Lock()
	readDone := make(chan struct{})
	go func() {
		_, _ = r.Read(make([]byte, 1))
		close(readDone)
	}()

	// Wait until Read has passed its lock-free done check and is blocked on
	// access.Lock(). Inspecting goroutine stacks avoids a timing assumption.
	stackDeadline := time.Now().Add(2 * time.Second)
	for {
		buf := make([]byte, 1<<18)
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), "(*urlResponse).Read") &&
			strings.Contains(string(buf[:n]), "sync.(*Mutex).Lock") {
			break
		}
		if time.Now().After(stackDeadline) {
			r.access.Unlock()
			t.Fatal("Read never reached the access mutex")
		}
		runtime.Gosched()
	}
	close(r.done)
	r.access.Unlock()

	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return after done closed")
	}

	lockDone := make(chan struct{})
	go func() {
		r.access.Lock()
		r.access.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
	case <-time.After(200 * time.Millisecond):
		// The broken path returned from Read without unlocking access. Go
		// permits Unlock from another goroutine, so release it for cleanup.
		r.access.Unlock()
		t.Fatal("Read returned after done closed without releasing access")
	}
}

func TestRequestExecutorAuditResponseAndFinishedInfoPuregoSetters(t *testing.T) {
	info := NewURLResponseInfo()
	defer info.Destroy()
	info.SetURL("https://example.test/final")
	info.AddURLChain("https://example.test/start")
	info.AddURLChain("https://example.test/final")
	info.SetStatusCode(201)
	info.SetStatusText("Audit Status")
	header := NewHTTPHeader()
	header.SetName("X-Audit")
	header.SetValue("one")
	info.AddHeader(header)
	header.Destroy()
	info.SetCached(true)
	info.SetNegotiatedProtocol("h2")
	info.SetProxyServer("proxy.example:8080")
	info.SetReceivedByteCount(1234)

	if got := info.URL(); got != "https://example.test/final" {
		t.Fatalf("URL=%q", got)
	}
	if got := info.URLChainSize(); got != 2 {
		t.Fatalf("URLChainSize=%d", got)
	}
	if got := info.URLChainAt(0); got != "https://example.test/start" {
		t.Fatalf("URLChainAt(0)=%q", got)
	}
	if got := info.StatusCode(); got != 201 {
		t.Fatalf("StatusCode=%d", got)
	}
	if got := info.StatusText(); got != "Audit Status" {
		t.Fatalf("StatusText=%q", got)
	}
	if got := info.HeaderSize(); got != 1 {
		t.Fatalf("HeaderSize=%d", got)
	}
	gotHeader := info.HeaderAt(0)
	if gotHeader.Name() != "X-Audit" || gotHeader.Value() != "one" {
		t.Fatalf("HeaderAt(0)=(%q,%q)", gotHeader.Name(), gotHeader.Value())
	}
	if !info.Cached() || info.NegotiatedProtocol() != "h2" ||
		info.ProxyServer() != "proxy.example:8080" || info.ReceivedByteCount() != 1234 {
		t.Fatalf("header-independent getters did not reflect setters")
	}
	info.ClearHeaders()
	info.ClearURLChain()
	if info.HeaderSize() != 0 || info.URLChainSize() != 0 {
		t.Fatalf("clear methods left headers=%d chain=%d", info.HeaderSize(), info.URLChainSize())
	}

	finished := NewURLRequestFinishedInfo()
	defer finished.Destroy()
	metrics := NewMetrics()
	metrics.SetSentByteCount(42)
	finished.SetMetrics(metrics)
	metrics.Destroy()
	if got := finished.Metrics().SentByteCount(); got != 42 {
		t.Fatalf("Metrics().SentByteCount()=%d", got)
	}
	annotationBuffer := NewBuffer()
	annotationBuffer.InitWithAlloc(1)
	annotationPtr := annotationBuffer.Data()
	finished.AddAnnotation(annotationPtr)
	if finished.AnnotationSize() != 1 || finished.AnnotationAt(0) != annotationPtr {
		t.Fatalf("annotation add failed: size=%d", finished.AnnotationSize())
	}
	finished.ClearAnnotations()
	annotationBuffer.Destroy()
	if finished.AnnotationSize() != 0 {
		t.Fatalf("ClearAnnotations left size=%d", finished.AnnotationSize())
	}
	finished.SetFinishedReason(URLRequestFinishedInfoFinishedReasonCanceled)
	if got := finished.FinishedReason(); got != URLRequestFinishedInfoFinishedReasonCanceled {
		t.Fatalf("FinishedReason=%v", got)
	}
}

func TestRequestExecutorAuditRequestStateMachine(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()
	defer engine.Shutdown()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()
	capture := &requestAuditCancelCapture{done: make(chan struct{})}
	callback := NewURLRequestCallback(capture)
	defer callback.Destroy()
	params := NewURLRequestParams()
	defer params.Destroy()
	request := NewURLRequest()
	defer request.Destroy()

	if request.IsDone() {
		t.Fatal("fresh request reports IsDone")
	}
	var preInitStatusCalls atomic.Int32
	preInitListener := NewURLRequestStatusListener(func(URLRequestStatusListener, URLRequestStatusListenerStatus) {
		preInitStatusCalls.Add(1)
	})
	request.GetStatus(preInitListener) // No executor exists yet; wrapper must not call native.
	preInitListener.Destroy()
	if preInitStatusCalls.Load() != 0 {
		t.Fatalf("GetStatus before InitWithParams delivered %d callbacks", preInitStatusCalls.Load())
	}
	request.Cancel() // Not started: native defines this as a no-op.
	if got := request.Start(); got != ResultIllegalStateRequestNotInitialized {
		t.Fatalf("Start before InitWithParams = %v", got)
	}
	if got := request.FollowRedirect(); got != ResultIllegalStateUnexpectedRedirect {
		t.Fatalf("FollowRedirect before InitWithParams = %v", got)
	}
	buffer := NewBuffer()
	if got := request.Read(buffer); got != ResultIllegalStateUnexpectedRead {
		buffer.Destroy()
		t.Fatalf("Read before InitWithParams = %v", got)
	}
	buffer.Destroy() // Failed Read does not take ownership.

	if got := request.InitWithParams(engine, "http://127.0.0.1:1/", params, callback, executor); got != ResultSuccess {
		t.Fatalf("InitWithParams = %v", got)
	}
	if got := request.InitWithParams(engine, "http://127.0.0.1:1/", params, callback, executor); got != ResultIllegalStateRequestAlreadyInitialized {
		t.Fatalf("second InitWithParams = %v", got)
	}
	if request.IsDone() {
		t.Fatal("initialized but unstarted request reports IsDone")
	}
	if got := request.FollowRedirect(); got != ResultIllegalStateUnexpectedRedirect {
		t.Fatalf("FollowRedirect before Start = %v", got)
	}
	buffer = NewBuffer()
	if got := request.Read(buffer); got != ResultIllegalStateUnexpectedRead {
		buffer.Destroy()
		t.Fatalf("Read before Start = %v", got)
	}
	buffer.Destroy()

	if got := request.Start(); got != ResultSuccess {
		t.Fatalf("Start = %v", got)
	}
	if got := request.Start(); got != ResultIllegalStateRequestAlreadyStarted {
		t.Fatalf("second Start = %v", got)
	}
	request.Cancel()
	select {
	case <-capture.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Cancel did not reach OnCanceled")
	}
	if !request.IsDone() {
		t.Fatal("canceled request does not report IsDone")
	}
	if got := request.FollowRedirect(); got != ResultIllegalStateUnexpectedRedirect {
		t.Fatalf("FollowRedirect after terminal = %v", got)
	}
	buffer = NewBuffer()
	if got := request.Read(buffer); got != ResultIllegalStateUnexpectedRead {
		buffer.Destroy()
		t.Fatalf("Read after terminal = %v", got)
	}
	buffer.Destroy()
	if got := request.Start(); got != ResultIllegalStateRequestAlreadyStarted {
		t.Fatalf("Start after terminal = %v", got)
	}
}
