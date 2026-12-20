//go:build with_purego && windows && amd64

// These tests are opt-in because they load a real Cronet DLL:
//
//	CRONET_AUDIT_DLL=<path to libcronet.dll> go test -tags with_purego -run TestAudit -v .
//
// They exercise the package-level callback registries with the real purego
// bindings (the production Windows configuration). The long-running memory
// sampling test lives in native_memory_soak_test.go and additionally requires
// CRONET_AUDIT_SOAK=1.

package cronet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	M "github.com/sagernet/sing/common/metadata"
)

func auditRequireDLL(t *testing.T) {
	t.Helper()
	path := os.Getenv("CRONET_AUDIT_DLL")
	if path == "" {
		t.Skip("CRONET_AUDIT_DLL is not set")
	}
	if err := LoadLibrary(path); err != nil {
		t.Fatalf("LoadLibrary(%q): %v", path, err)
	}
}

func auditMapLen[V any](mu *sync.RWMutex, m map[uintptr]V) int {
	mu.RLock()
	n := len(m)
	mu.RUnlock()
	return n
}

type auditRegistryCounts struct {
	Dialer, UDPDialer, SocketClose       int
	RequestCallback, BidirectionalStream int
	Runnable, Executor, BufferCallback   int
	UploadDataProvider, StatusListener   int
	RequestFinishedInfoListener          int
}

func (c auditRegistryCounts) String() string {
	return "dialer=" + strconv.Itoa(c.Dialer) + " udp=" + strconv.Itoa(c.UDPDialer) +
		" socketClose=" + strconv.Itoa(c.SocketClose) +
		" requestCallback=" + strconv.Itoa(c.RequestCallback) +
		" bidirectionalStream=" + strconv.Itoa(c.BidirectionalStream) +
		" runnable=" + strconv.Itoa(c.Runnable) + " executor=" + strconv.Itoa(c.Executor) +
		" bufferCallback=" + strconv.Itoa(c.BufferCallback) +
		" uploadDataProvider=" + strconv.Itoa(c.UploadDataProvider) +
		" statusListener=" + strconv.Itoa(c.StatusListener) +
		" finishedListener=" + strconv.Itoa(c.RequestFinishedInfoListener)
}

func auditRegistryCountsNow() auditRegistryCounts {
	var counts auditRegistryCounts
	counts.Dialer = auditMapLen(&dialerAccess, dialerMap)
	counts.UDPDialer = auditMapLen(&udpDialerAccess, udpDialerMap)
	socketCloseCallbacks.Range(func(_, _ any) bool {
		counts.SocketClose++
		return true
	})
	counts.RequestCallback = auditMapLen(&urlRequestCallbackAccess, urlRequestCallbackMap)
	counts.BidirectionalStream = auditMapLen(&bidirectionalStreamAccess, bidirectionalStreamMap)
	counts.Runnable = auditMapLen(&runnableAccess, runnableMap)
	counts.Executor = auditMapLen(&executorAccess, executors)
	counts.BufferCallback = auditMapLen(&bufferCallbackAccess, bufferCallbackMap)
	counts.UploadDataProvider = auditMapLen(&uploadDataAccess, uploadDataProviderMap)
	counts.StatusListener = auditMapLen(&urlRequestStatusListenerAccess, urlRequestStatusListenerMap)
	counts.RequestFinishedInfoListener = auditMapLen(&urlRequestFinishedInfoListenerAccess, urlRequestFinishedInfoListenerMap)
	return counts
}

func auditAssertRegistryCounts(t *testing.T, got, want auditRegistryCounts, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: registry counts = %s, want %s", what, got, want)
	}
}

func auditStartEngine(t *testing.T) Engine {
	t.Helper()
	params := NewEngineParams()
	params.SetUserAgent("cronet-go callback registry audit")
	params.SetEnableQuic(false)
	params.SetEnableHTTP2(true)
	engine := NewEngine()
	if got := engine.StartWithParams(params); got != ResultSuccess {
		params.Destroy()
		t.Fatalf("Engine.StartWithParams: %v", got)
	}
	params.Destroy()
	return engine
}

func auditStopEngine(engine Engine) {
	engine.Shutdown()
	engine.Destroy()
}

type auditNoopRequestCallback struct{}

func (*auditNoopRequestCallback) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}
func (*auditNoopRequestCallback) OnResponseStarted(URLRequestCallback, URLRequest, URLResponseInfo) {
}
func (*auditNoopRequestCallback) OnReadCompleted(URLRequestCallback, URLRequest, URLResponseInfo, Buffer, int64) {
}
func (*auditNoopRequestCallback) OnSucceeded(URLRequestCallback, URLRequest, URLResponseInfo) {}
func (*auditNoopRequestCallback) OnFailed(URLRequestCallback, URLRequest, URLResponseInfo, Error) {
}
func (*auditNoopRequestCallback) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {
}

// auditHookRequestCallback delegates the terminal success callback to hook so
// tests can model application code that destroys the callback from inside its
// own terminal callback.
type auditHookRequestCallback struct {
	auditNoopRequestCallback
	onSucceeded func(self URLRequestCallback)
}

func (c *auditHookRequestCallback) OnSucceeded(self URLRequestCallback, _ URLRequest, _ URLResponseInfo) {
	if c.onSucceeded != nil {
		c.onSucceeded(self)
	}
}

type auditNoopBidirectionalStreamCallback struct{}

func (*auditNoopBidirectionalStreamCallback) OnStreamReady(BidirectionalStream) {}
func (*auditNoopBidirectionalStreamCallback) OnResponseHeadersReceived(BidirectionalStream, map[string]string, string) {
}
func (*auditNoopBidirectionalStreamCallback) OnReadCompleted(BidirectionalStream, int) {}
func (*auditNoopBidirectionalStreamCallback) OnWriteCompleted(BidirectionalStream)     {}
func (*auditNoopBidirectionalStreamCallback) OnResponseTrailersReceived(BidirectionalStream, map[string]string) {
}
func (*auditNoopBidirectionalStreamCallback) OnSucceeded(BidirectionalStream)   {}
func (*auditNoopBidirectionalStreamCallback) OnFailed(BidirectionalStream, int) {}
func (*auditNoopBidirectionalStreamCallback) OnCanceled(BidirectionalStream)    {}

// TestAuditRegistryExplicitDestroyReleasesEntries covers the registries whose
// explicit Destroy used to only flip a flag. A handler closure kept by one of
// those entries stays reachable (and its native callback stub stays allocated
// by the caller) even after the caller has destroyed the handle.
func TestAuditRegistryExplicitDestroyReleasesEntries(t *testing.T) {
	auditRequireDLL(t)

	t.Run("URLRequestCallback", func(t *testing.T) {
		before := auditRegistryCountsNow().RequestCallback
		callback := NewURLRequestCallback(&auditNoopRequestCallback{})
		if got := auditRegistryCountsNow().RequestCallback; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		callback.Destroy()
		if got := auditRegistryCountsNow().RequestCallback; got != before {
			t.Fatalf("URLRequestCallback.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("Runnable", func(t *testing.T) {
		before := auditRegistryCountsNow().Runnable
		runnable := NewRunnable(func(Runnable) {})
		if got := auditRegistryCountsNow().Runnable; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		runnable.Destroy()
		if got := auditRegistryCountsNow().Runnable; got != before {
			t.Fatalf("Runnable.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("BufferCallback", func(t *testing.T) {
		before := auditRegistryCountsNow().BufferCallback
		callback := NewBufferCallback(func(BufferCallback, Buffer) {})
		if got := auditRegistryCountsNow().BufferCallback; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		callback.Destroy()
		if got := auditRegistryCountsNow().BufferCallback; got != before {
			t.Fatalf("BufferCallback.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("UploadDataProvider", func(t *testing.T) {
		before := auditRegistryCountsNow().UploadDataProvider
		provider := NewUploadDataProvider(&auditNoopUploadProvider{})
		if got := auditRegistryCountsNow().UploadDataProvider; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		provider.Destroy()
		if got := auditRegistryCountsNow().UploadDataProvider; got != before {
			t.Fatalf("UploadDataProvider.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("BidirectionalStream", func(t *testing.T) {
		before := auditRegistryCountsNow().BidirectionalStream
		engine := auditStartEngine(t)
		defer auditStopEngine(engine)
		stream := engine.StreamEngine().CreateStream(&auditNoopBidirectionalStreamCallback{})
		if got := auditRegistryCountsNow().BidirectionalStream; got != before+1 {
			t.Fatalf("after CreateStream: count=%d, want %d", got, before+1)
		}
		stream.Destroy()
		if got := auditRegistryCountsNow().BidirectionalStream; got != before {
			t.Fatalf("BidirectionalStream.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("Executor", func(t *testing.T) {
		before := auditRegistryCountsNow().Executor
		executor := NewExecutor(func(Executor, Runnable) {})
		if got := auditRegistryCountsNow().Executor; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		executor.Destroy()
		if got := auditRegistryCountsNow().Executor; got != before {
			t.Fatalf("Executor.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("StatusListener", func(t *testing.T) {
		before := auditRegistryCountsNow().StatusListener
		listener := NewURLRequestStatusListener(func(URLRequestStatusListener, URLRequestStatusListenerStatus) {})
		if got := auditRegistryCountsNow().StatusListener; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		listener.Destroy()
		if got := auditRegistryCountsNow().StatusListener; got != before {
			t.Fatalf("URLRequestStatusListener.Destroy left %d entries, baseline %d", got, before)
		}
	})

	// Before the fix this path called Cronet_RequestFinishedInfoListener_Destroy
	// twice on the purego build (once inside destroy(), once in Destroy()).
	t.Run("FinishedInfoListener", func(t *testing.T) {
		before := auditRegistryCountsNow().RequestFinishedInfoListener
		listener := NewURLRequestFinishedInfoListener(func(URLRequestFinishedInfoListener, RequestFinishedInfo, URLResponseInfo, Error) {
		})
		if got := auditRegistryCountsNow().RequestFinishedInfoListener; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		listener.Destroy()
		if got := auditRegistryCountsNow().RequestFinishedInfoListener; got != before {
			t.Fatalf("URLRequestFinishedInfoListener.Destroy left %d entries, baseline %d", got, before)
		}
	})

	t.Run("Dialers", func(t *testing.T) {
		before := auditRegistryCountsNow()
		engine := NewEngine()
		engine.SetDialer(func(string, uint16) int { return -104 })
		engine.SetUDPDialer(func(string, uint16) (int, string, uint16, func()) { return -104, "", 0, nil })
		got := auditRegistryCountsNow()
		if got.Dialer != before.Dialer+1 || got.UDPDialer != before.UDPDialer+1 {
			t.Fatalf("after SetDialer/SetUDPDialer: %s, want one more of each from %s", got, before)
		}
		engine.Destroy()
		auditAssertRegistryCounts(t, auditRegistryCountsNow(), before, "Engine.Destroy did not release dialer registrations")
	})

	t.Run("SocketClose", func(t *testing.T) {
		before := auditRegistryCountsNow().SocketClose
		closed := make(chan struct{})
		id := registerSocketClose(func() { close(closed) })
		if id == 0 {
			t.Fatal("registerSocketClose returned zero for a non-nil callback")
		}
		if got := auditRegistryCountsNow().SocketClose; got != before+1 {
			t.Fatalf("after registerSocketClose: count=%d, want %d", got, before+1)
		}
		notifySocketClose(id)
		select {
		case <-closed:
		default:
			t.Fatal("notifySocketClose did not invoke the callback")
		}
		if got := auditRegistryCountsNow().SocketClose; got != before {
			t.Fatalf("notifySocketClose left %d entries, baseline %d", got, before)
		}
		notifySocketClose(id) // double notification must be a no-op
		if got := auditRegistryCountsNow().SocketClose; got != before {
			t.Fatalf("duplicate notifySocketClose changed registry: count=%d, baseline %d", got, before)
		}
	})
}

// TestAuditExecutorReleaseDestroysDroppedCommand covers the ownership rule in
// cronet.idl: an Executor takes ownership of the command and must destroy it
// after execution "or if executor is shutting down". A post-destroy callback
// used to be dropped without destroying the native Runnable.
func TestAuditExecutorReleaseDestroysDroppedCommand(t *testing.T) {
	auditRequireDLL(t)
	before := auditRegistryCountsNow().Runnable
	executor := NewExecutor(func(Executor, Runnable) {})
	ran := false
	command := NewRunnable(func(Runnable) { ran = true })
	if got := auditRegistryCountsNow().Runnable; got != before+1 {
		t.Fatalf("after NewRunnable: count=%d, want %d", got, before+1)
	}
	executor.Destroy()
	// This is the export the native binding invokes when a command was already
	// handed to the executor as its shutdown/destroy began.
	executorExecuteCallback(executor.ptr, command.ptr)
	if ran {
		t.Fatal("a command delivered after executor destruction must not run")
	}
	if got := auditRegistryCountsNow().Runnable; got != before {
		t.Fatalf("executor dropped a command without destroying it: runnable count=%d, want %d", got, before)
	}
}

type auditNoopUploadProvider struct{}

func (*auditNoopUploadProvider) Length(UploadDataProvider) int64 { return 0 }
func (*auditNoopUploadProvider) Read(UploadDataProvider, UploadDataSink, Buffer) {
}
func (*auditNoopUploadProvider) Rewind(UploadDataProvider, UploadDataSink) {}
func (*auditNoopUploadProvider) Close(UploadDataProvider)                  {}

// TestAuditTerminalCallbackSurvivesHandleAddressReuse reproduces the
// use-after-free-shaped registry bug without any guesswork: E865's allocator
// hands the very same address back for a new URLRequestCallback after the
// handler destroys the old one from inside OnSucceeded. The terminal cleanup
// that runs after the handler must not delete the new callback's registration.
func TestAuditTerminalCallbackSurvivesHandleAddressReuse(t *testing.T) {
	auditRequireDLL(t)
	before := auditRegistryCountsNow().RequestCallback

	for attempt := 0; attempt < 16; attempt++ {
		var a, b URLRequestCallback
		handlerB := &auditNoopRequestCallback{}
		handlerA := &auditHookRequestCallback{}
		handlerA.onSucceeded = func(self URLRequestCallback) {
			self.Destroy()
			b = NewURLRequestCallback(handlerB)
		}
		a = NewURLRequestCallback(handlerA)
		if got := auditRegistryCountsNow().RequestCallback; got != before+1 {
			t.Fatalf("after New: count=%d, want %d", got, before+1)
		}
		// This is the exact export called by the native binding on success.
		onSucceededCallback(a.ptr, 0, 0)
		if b.ptr == 0 {
			t.Fatal("OnSucceeded did not allocate the replacement callback")
		}
		if b.ptr != a.ptr {
			// Not the reuse case this test needs; clean up and try again. The
			// old registration was removed by the terminal cleanup.
			b.Destroy()
			continue
		}
		if got := instanceOfURLRequestCallback(b.ptr); got != handlerB {
			t.Fatalf("terminal cleanup removed the replacement callback registration (address %#x, count=%d)", b.ptr, auditRegistryCountsNow().RequestCallback)
		}
		b.Destroy()
		if got := auditRegistryCountsNow().RequestCallback; got != before {
			t.Fatalf("after destroying replacement: count=%d, want %d", got, before)
		}
		t.Logf("native allocator reused callback address %#x on attempt %d", a.ptr, attempt)
		return
	}
	t.Fatal("native allocator never reused the callback address in 16 attempts")
}

// auditHTTPTracker drives one real GET request against a loopback HTTP server.
// It re-arms Read on every OnReadCompleted exactly like the native Cronet
// sample does; a Buffer passed to Read is owned by Cronet until the next
// callback, so the test never destroys that buffer itself.
type auditHTTPTracker struct {
	mu          sync.Mutex
	done        chan struct{}
	once        sync.Once
	status      int
	body        []byte
	errCode     ErrorCode
	errMessage  string
	succeeded   bool
	onSucceeded func(self URLRequestCallback)
	reads       int
}

func (h *auditHTTPTracker) finish() {
	h.once.Do(func() { close(h.done) })
}

func (h *auditHTTPTracker) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}

func (h *auditHTTPTracker) OnResponseStarted(_ URLRequestCallback, request URLRequest, info URLResponseInfo) {
	h.mu.Lock()
	h.status = info.StatusCode()
	h.mu.Unlock()
	buffer := NewBuffer()
	buffer.InitWithAlloc(16 * 1024)
	if got := request.Read(buffer); got != ResultSuccess {
		h.mu.Lock()
		h.errCode = ErrorCode(got)
		h.mu.Unlock()
		h.finish()
	}
}

func (h *auditHTTPTracker) OnReadCompleted(_ URLRequestCallback, request URLRequest, _ URLResponseInfo, buffer Buffer, bytesRead int64) {
	h.mu.Lock()
	h.reads++
	if bytesRead > 0 {
		h.body = append(h.body, buffer.DataSlice()[:bytesRead]...)
	}
	h.mu.Unlock()
	if got := request.Read(buffer); got != ResultSuccess {
		h.mu.Lock()
		h.errCode = ErrorCode(got)
		h.mu.Unlock()
		h.finish()
	}
}

func (h *auditHTTPTracker) OnSucceeded(self URLRequestCallback, _ URLRequest, _ URLResponseInfo) {
	h.mu.Lock()
	h.succeeded = true
	hook := h.onSucceeded
	h.mu.Unlock()
	if hook != nil {
		hook(self)
	}
	h.finish()
}

func (h *auditHTTPTracker) OnFailed(_ URLRequestCallback, _ URLRequest, _ URLResponseInfo, err Error) {
	h.mu.Lock()
	h.errCode = err.ErrorCode()
	h.errMessage = err.Message()
	h.mu.Unlock()
	h.finish()
}

func (h *auditHTTPTracker) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {
	h.finish()
}

func auditNewGoExecutor() Executor {
	return NewExecutor(func(_ Executor, command Runnable) {
		go func() {
			command.Run()
			command.Destroy()
		}()
	})
}

// auditStartGET starts a GET request for url using callback and executor.
func auditStartGET(t *testing.T, engine Engine, url string, callback URLRequestCallback, executor Executor) URLRequest {
	t.Helper()
	params := NewURLRequestParams()
	params.SetMethod("GET")
	request := NewURLRequest()
	if got := request.InitWithParams(engine, url, params, callback, executor); got != ResultSuccess {
		params.Destroy()
		t.Fatalf("URLRequest.InitWithParams: %v", got)
	}
	params.Destroy()
	if got := request.Start(); got != ResultSuccess {
		t.Fatalf("URLRequest.Start: %v", got)
	}
	return request
}

func auditWaitTracker(t *testing.T, tracker *auditHTTPTracker, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-tracker.done:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestAuditURLRequestCallbackEndToEndReuse is the real-request version of the
// address-reuse regression: the first request's OnSucceeded destroys its own
// callback and creates the callback for a second request. The second request
// can only complete if the terminal cleanup kept the new registration.
func TestAuditURLRequestCallbackEndToEndReuse(t *testing.T) {
	auditRequireDLL(t)
	before := auditRegistryCountsNow().RequestCallback

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello registry audit"))
	}))
	defer server.Close()

	engine := auditStartEngine(t)
	executor := auditNewGoExecutor()

	first := &auditHTTPTracker{done: make(chan struct{})}
	second := &auditHTTPTracker{done: make(chan struct{})}
	var replacement URLRequestCallback
	first.onSucceeded = func(self URLRequestCallback) {
		self.Destroy()
		replacement = NewURLRequestCallback(second)
	}

	firstCallback := NewURLRequestCallback(first)
	firstRequest := auditStartGET(t, engine, server.URL+"/first", firstCallback, executor)
	auditWaitTracker(t, first, 15*time.Second, "first request")
	firstRequest.Destroy()
	first.mu.Lock()
	firstStatus, firstBody, firstOK := first.status, string(first.body), first.succeeded
	first.mu.Unlock()
	if !firstOK || firstStatus != 200 || firstBody != "hello registry audit" {
		t.Fatalf("first request: succeeded=%v status=%d body=%q", firstOK, firstStatus, firstBody)
	}
	if replacement.ptr == 0 {
		t.Fatal("first OnSucceeded did not create the replacement callback")
	}
	t.Logf("first callback=%#x replacement callback=%#x reused=%v", firstCallback.ptr, replacement.ptr, firstCallback.ptr == replacement.ptr)

	secondRequest := auditStartGET(t, engine, server.URL+"/second", replacement, executor)
	auditWaitTracker(t, second, 15*time.Second, "second request using callback allocated from OnSucceeded")
	secondRequest.Destroy()
	replacement.Destroy()
	second.mu.Lock()
	secondStatus, secondBody, secondOK := second.status, string(second.body), second.succeeded
	second.mu.Unlock()
	if !secondOK || secondStatus != 200 || secondBody != "hello registry audit" {
		t.Fatalf("second request: succeeded=%v status=%d body=%q", secondOK, secondStatus, secondBody)
	}

	executor.Destroy()
	auditStopEngine(engine)
	if got := auditRegistryCountsNow().RequestCallback; got != before {
		t.Fatalf("request callback registry after E2E reuse: count=%d, want %d", got, before)
	}
}

// TestAuditMultiEngineIsolation starts two engines at once, checks that Go
// registrations are keyed per engine, destroys one engine while the other
// keeps serving requests, and checks that every Go registry returns to its
// baseline once all engines are gone.
func TestAuditMultiEngineIsolation(t *testing.T) {
	auditRequireDLL(t)
	baseline := auditRegistryCountsNow()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))
	defer server.Close()

	engineA := auditStartEngine(t)
	engineB := auditStartEngine(t)
	if engineA.ptr == engineB.ptr {
		t.Fatal("two live engines have the same handle")
	}
	executorA := auditNewGoExecutor()
	executorB := auditNewGoExecutor()
	alive := auditRegistryCountsNow()
	if alive.Executor != baseline.Executor+2 {
		t.Fatalf("expected two executor entries, got %s (baseline %s)", alive, baseline)
	}

	trackerA := &auditHTTPTracker{done: make(chan struct{})}
	callbackA := NewURLRequestCallback(trackerA)
	requestA := auditStartGET(t, engineA, server.URL+"/a", callbackA, executorA)
	trackerB := &auditHTTPTracker{done: make(chan struct{})}
	callbackB := NewURLRequestCallback(trackerB)
	requestB := auditStartGET(t, engineB, server.URL+"/b", callbackB, executorB)
	auditWaitTracker(t, trackerA, 15*time.Second, "engine A request")
	auditWaitTracker(t, trackerB, 15*time.Second, "engine B request")
	trackerA.mu.Lock()
	bodyA := string(trackerA.body)
	trackerA.mu.Unlock()
	trackerB.mu.Lock()
	bodyB := string(trackerB.body)
	trackerB.mu.Unlock()
	if bodyA != "ok:/a" || bodyB != "ok:/b" {
		t.Fatalf("parallel request cross-talk: A=%q B=%q", bodyA, bodyB)
	}
	requestA.Destroy()
	callbackA.Destroy()
	requestB.Destroy()
	callbackB.Destroy()

	// Destroy A only. B's executor and engine must keep working.
	executorA.Destroy()
	auditStopEngine(engineA)
	trackerAfter := &auditHTTPTracker{done: make(chan struct{})}
	callbackAfter := NewURLRequestCallback(trackerAfter)
	requestAfter := auditStartGET(t, engineB, server.URL+"/still-b", callbackAfter, executorB)
	auditWaitTracker(t, trackerAfter, 15*time.Second, "engine B request after engine A was destroyed")
	requestAfter.Destroy()
	callbackAfter.Destroy()
	trackerAfter.mu.Lock()
	bodyAfter := string(trackerAfter.body)
	trackerAfter.mu.Unlock()
	if bodyAfter != "ok:/still-b" {
		t.Fatalf("engine B request after engine A destroy: body=%q", bodyAfter)
	}

	executorB.Destroy()
	auditStopEngine(engineB)
	if got := auditRegistryCountsNow(); got != baseline {
		t.Fatalf("registries after two engines: %s, want %s", got, baseline)
	}
}

// TestAuditDialerCallbacksArePerEngine gives A and B custom dialers that fail
// after recording a call. A request on B must reach B's dialer only and must
// not reach A's, despite the registries being package-global. Destroying A
// must remove A's keys without disturbing B's.
func TestAuditDialerCallbacksArePerEngine(t *testing.T) {
	auditRequireDLL(t)
	baseline := auditRegistryCountsNow()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("dialer server"))
	}))
	defer server.Close()

	var callsA, callsB atomic.Int64
	engineA := NewEngine()
	engineA.SetDialer(func(string, uint16) int {
		callsA.Add(1)
		return -104 // ERR_CONNECTION_FAILED
	})
	engineB := NewEngine()
	engineB.SetDialer(func(string, uint16) int {
		callsB.Add(1)
		return -104
	})
	if got := auditRegistryCountsNow().Dialer; got != baseline.Dialer+2 {
		t.Fatalf("dialer registry after two SetDialer: got %d, want %d", got, baseline.Dialer+2)
	}
	paramsA := NewEngineParams()
	paramsA.SetUserAgent("dialer-a")
	paramsA.SetEnableQuic(false)
	paramsA.SetEnableHTTP2(true)
	paramsA.SetEnableCheckResult(false)
	paramsB := NewEngineParams()
	paramsB.SetUserAgent("dialer-b")
	paramsB.SetEnableQuic(false)
	paramsB.SetEnableHTTP2(true)
	paramsB.SetEnableCheckResult(false)
	if got := engineA.StartWithParams(paramsA); got != ResultSuccess {
		t.Fatalf("engine A start: %v", got)
	}
	if got := engineB.StartWithParams(paramsB); got != ResultSuccess {
		t.Fatalf("engine B start: %v", got)
	}
	paramsA.Destroy()
	paramsB.Destroy()

	executorA := auditNewGoExecutor()
	executorB := auditNewGoExecutor()
	trackerA := &auditHTTPTracker{done: make(chan struct{})}
	callbackA := NewURLRequestCallback(trackerA)
	requestA := auditStartGET(t, engineA, server.URL+"/dialer-a", callbackA, executorA)
	auditWaitTracker(t, trackerA, 15*time.Second, "dialer A failure")
	if callsA.Load() == 0 {
		trackerA.mu.Lock()
		status, errCode, errMessage := trackerA.status, trackerA.errCode, trackerA.errMessage
		trackerA.mu.Unlock()
		t.Fatalf("engine A request never reached A's dialer (status=%d err=%d %q)", status, errCode, errMessage)
	}
	if callsB.Load() != 0 {
		t.Fatalf("engine A request reached engine B's dialer %d times", callsB.Load())
	}
	requestA.Destroy()
	callbackA.Destroy()
	executorA.Destroy()
	aCalls := callsA.Load()

	trackerB := &auditHTTPTracker{done: make(chan struct{})}
	callbackB := NewURLRequestCallback(trackerB)
	requestB := auditStartGET(t, engineB, server.URL+"/dialer-b", callbackB, executorB)
	auditWaitTracker(t, trackerB, 15*time.Second, "dialer B failure")
	if callsB.Load() == 0 || callsA.Load() != aCalls {
		t.Fatalf("dialer cross-talk: callsA=%d (before B=%d) callsB=%d", callsA.Load(), aCalls, callsB.Load())
	}
	requestB.Destroy()
	callbackB.Destroy()
	executorB.Destroy()

	if got, want := auditRegistryCountsNow().Dialer, baseline.Dialer+2; got != want {
		t.Fatalf("dialer registry before destroy: got %d, want %d", got, want)
	}
	auditStopEngine(engineA)
	if got := auditRegistryCountsNow().Dialer; got != baseline.Dialer+1 {
		t.Fatalf("after engine A destroy: dialer count=%d, want %d", got, baseline.Dialer+1)
	}
	auditStopEngine(engineB)
	if got := auditRegistryCountsNow(); got != baseline {
		t.Fatalf("registries after both engines: %s, want %s", got, baseline)
	}
}

// TestAuditStoragePathSharedState checks the one mutable process-wide native
// singleton exposed by the native reference: SharedEngineState's set of
// storage paths currently in use. Its entry must disappear on Shutdown, not
// only on Destroy, or a restarted engine could not reuse the cache directory.
func TestAuditStoragePathSharedState(t *testing.T) {
	auditRequireDLL(t)
	dir := t.TempDir()

	newDiskParams := func() EngineParams {
		params := NewEngineParams()
		params.SetUserAgent("cronet-go storage-path audit")
		params.SetEnableQuic(false)
		params.SetEnableHTTP2(true)
		params.SetEnableCheckResult(false)
		params.SetStoragePath(dir)
		params.SetHTTPCacheMode(HTTPCacheModeDisk)
		return params
	}

	firstParams := newDiskParams()
	first := NewEngine()
	if got := first.StartWithParams(firstParams); got != ResultSuccess {
		firstParams.Destroy()
		t.Fatalf("first engine with storage path: %v", got)
	}
	firstParams.Destroy()

	secondParams := newDiskParams()
	second := NewEngine()
	if got := second.StartWithParams(secondParams); got != ResultIllegalStateStoragePathInUse {
		secondParams.Destroy()
		second.Destroy()
		auditStopEngine(first)
		t.Fatalf("second engine with the same storage path: got %v, want %v", got, ResultIllegalStateStoragePathInUse)
	}
	secondParams.Destroy()
	second.Destroy() // never started; must release the failed engine object

	first.Shutdown() // Shutdown is what clears SharedEngineState's in-use entry.
	thirdParams := newDiskParams()
	third := NewEngine()
	if got := third.StartWithParams(thirdParams); got != ResultSuccess {
		thirdParams.Destroy()
		t.Fatalf("engine after Shutdown with the same storage path: %v", got)
	}
	thirdParams.Destroy()
	auditStopEngine(third)
	first.Destroy()
	if got := auditRegistryCountsNow(); got != (auditRegistryCounts{}) {
		t.Fatalf("registries after storage path test: %s, want all zero", got)
	}
}

// TestAuditNaiveClientLifecycleRegistries starts and stops the higher-level
// client once. Its two dialer callbacks are registered for the engine and must
// both disappear with it, with no socket close callbacks left behind.
func TestAuditNaiveClientLifecycleRegistries(t *testing.T) {
	auditRequireDLL(t)
	baseline := auditRegistryCountsNow()

	client, err := NewNaiveClient(NaiveClientOptions{
		ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", 1),
		ServerName:    "localhost",
		DNSResolver: func(context.Context, *mDNS.Msg) *mDNS.Msg {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewNaiveClient: %v", err)
	}
	if err := client.Start(); err != nil {
		t.Fatalf("NaiveClient.Start: %v", err)
	}
	running := auditRegistryCountsNow()
	if running.Dialer != baseline.Dialer+1 || running.UDPDialer != baseline.UDPDialer+1 {
		t.Fatalf("running client: %s (baseline %s), want one dialer and one UDP dialer", running, baseline)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("NaiveClient.Close: %v", err)
	}
	auditAssertRegistryCounts(t, auditRegistryCountsNow(), baseline, "NaiveClient Start/Close left registry entries")
}
