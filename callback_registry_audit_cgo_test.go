//go:build !with_purego && windows && amd64

// Run with cgo enabled (MinGW on this host) and the E865 DLL:
//
//	go test -run '^TestAuditCgo' -v .

package cronet

import (
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

type auditCgoCounts struct {
	Dialer, UDPDialer, SocketClose           int
	RequestCallback, BidirectionalStream     int
	Runnable, Executor, BufferCallback       int
	UploadDataProvider, StatusListener       int
	RequestFinishedInfoListener              int
	EngineHandler, BufferHandler             int
	URLRequestHandler, UploadDataSinkHandler int
}

func auditCgoMapLen[V any](mu *sync.RWMutex, m map[uintptr]V) int {
	mu.RLock()
	n := len(m)
	mu.RUnlock()
	return n
}

func auditCgoCountsNow() auditCgoCounts {
	var c auditCgoCounts
	c.Dialer = auditCgoMapLen(&dialerAccess, dialerMap)
	c.UDPDialer = auditCgoMapLen(&udpDialerAccess, udpDialerMap)
	socketCloseCallbacks.Range(func(_, _ any) bool { c.SocketClose++; return true })
	c.RequestCallback = auditCgoMapLen(&urlRequestCallbackAccess, urlRequestCallbackMap)
	c.BidirectionalStream = auditCgoMapLen(&bidirectionalStreamAccess, bidirectionalStreamMap)
	c.Runnable = auditCgoMapLen(&runnableAccess, runnableMap)
	c.Executor = auditCgoMapLen(&executorAccess, executors)
	c.BufferCallback = auditCgoMapLen(&bufferCallbackAccess, bufferCallbackMap)
	c.UploadDataProvider = auditCgoMapLen(&uploadDataAccess, uploadDataProviderMap)
	c.StatusListener = auditCgoMapLen(&urlRequestStatusListenerAccess, urlRequestStatusListenerMap)
	c.RequestFinishedInfoListener = auditCgoMapLen(&urlRequestFinishedInfoListenerAccess, urlRequestFinishedInfoListenerMap)
	c.EngineHandler = auditCgoMapLen(&engineHandlerAccess, engineHandlerMap)
	c.BufferHandler = auditCgoMapLen(&bufferHandlerAccess, bufferHandlerMap)
	c.URLRequestHandler = auditCgoMapLen(&urlRequestHandlerAccess, urlRequestHandlerMap)
	c.UploadDataSinkHandler = auditCgoMapLen(&uploadDataSinkHandlerAccess, uploadDataSinkHandlerMap)
	return c
}

type auditCgoNoopURLRequestCallback struct{}

func (*auditCgoNoopURLRequestCallback) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}
func (*auditCgoNoopURLRequestCallback) OnResponseStarted(URLRequestCallback, URLRequest, URLResponseInfo) {
}
func (*auditCgoNoopURLRequestCallback) OnReadCompleted(URLRequestCallback, URLRequest, URLResponseInfo, Buffer, int64) {
}
func (*auditCgoNoopURLRequestCallback) OnSucceeded(URLRequestCallback, URLRequest, URLResponseInfo) {
}
func (*auditCgoNoopURLRequestCallback) OnFailed(URLRequestCallback, URLRequest, URLResponseInfo, Error) {
}
func (*auditCgoNoopURLRequestCallback) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {
}

type auditCgoNoopStreamCallback struct{}

func (*auditCgoNoopStreamCallback) OnStreamReady(BidirectionalStream) {}
func (*auditCgoNoopStreamCallback) OnResponseHeadersReceived(BidirectionalStream, map[string]string, string) {
}
func (*auditCgoNoopStreamCallback) OnReadCompleted(BidirectionalStream, int) {}
func (*auditCgoNoopStreamCallback) OnWriteCompleted(BidirectionalStream)     {}
func (*auditCgoNoopStreamCallback) OnResponseTrailersReceived(BidirectionalStream, map[string]string) {
}
func (*auditCgoNoopStreamCallback) OnSucceeded(BidirectionalStream)   {}
func (*auditCgoNoopStreamCallback) OnFailed(BidirectionalStream, int) {}
func (*auditCgoNoopStreamCallback) OnCanceled(BidirectionalStream)    {}

type auditCgoNoopUploadProvider struct{}

func (*auditCgoNoopUploadProvider) Length(UploadDataProvider) int64 { return 0 }
func (*auditCgoNoopUploadProvider) Read(UploadDataProvider, UploadDataSink, Buffer) {
}
func (*auditCgoNoopUploadProvider) Rewind(UploadDataProvider, UploadDataSink) {}
func (*auditCgoNoopUploadProvider) Close(UploadDataProvider)                  {}

type auditCgoNoopEngineHandler struct{}

func (*auditCgoNoopEngineHandler) StartWithParams(Engine, EngineParams) Result { return ResultSuccess }
func (*auditCgoNoopEngineHandler) StartNetLogToFile(Engine, string, bool) bool { return false }
func (*auditCgoNoopEngineHandler) StopNetLog(Engine)                           {}
func (*auditCgoNoopEngineHandler) Shutdown(Engine) Result                      { return ResultSuccess }
func (*auditCgoNoopEngineHandler) GetVersionString(Engine) string              { return "audit" }
func (*auditCgoNoopEngineHandler) GetDefaultUserAgent(Engine) string           { return "audit" }
func (*auditCgoNoopEngineHandler) AddRequestFinishedListener(Engine, URLRequestFinishedInfoListener, Executor) {
}
func (*auditCgoNoopEngineHandler) RemoveRequestFinishedListener(Engine, URLRequestFinishedInfoListener) {
}

type auditCgoNoopBufferHandler struct{}

func (*auditCgoNoopBufferHandler) InitWithDataAndCallback(Buffer, unsafe.Pointer, uint64, BufferCallback) {
}
func (*auditCgoNoopBufferHandler) InitWithAlloc(Buffer, uint64) {}
func (*auditCgoNoopBufferHandler) GetSize(Buffer) uint64        { return 0 }
func (*auditCgoNoopBufferHandler) GetData(Buffer) unsafe.Pointer {
	return nil
}

type auditCgoNoopURLRequestHandler struct{}

func (*auditCgoNoopURLRequestHandler) InitWithParams(URLRequest, Engine, string, URLRequestParams, URLRequestCallback, Executor) Result {
	return ResultSuccess
}
func (*auditCgoNoopURLRequestHandler) Start(URLRequest) Result                        { return ResultSuccess }
func (*auditCgoNoopURLRequestHandler) FollowRedirect(URLRequest) Result               { return ResultSuccess }
func (*auditCgoNoopURLRequestHandler) Read(URLRequest, Buffer) Result                 { return ResultSuccess }
func (*auditCgoNoopURLRequestHandler) Cancel(URLRequest)                              {}
func (*auditCgoNoopURLRequestHandler) IsDone(URLRequest) bool                         { return false }
func (*auditCgoNoopURLRequestHandler) GetStatus(URLRequest, URLRequestStatusListener) {}

type auditCgoNoopUploadSinkHandler struct{}

func (*auditCgoNoopUploadSinkHandler) OnReadSucceeded(UploadDataSink, uint64, bool) {}
func (*auditCgoNoopUploadSinkHandler) OnReadError(UploadDataSink, string)           {}
func (*auditCgoNoopUploadSinkHandler) OnRewindSucceeded(UploadDataSink)             {}
func (*auditCgoNoopUploadSinkHandler) OnRewindError(UploadDataSink, string)         {}

// TestAuditCgoRegistryDestroyPaths runs the same explicit-Destroy leak matrix
// as the purego test against the cgo binding (built with MinGW and linked to
// the same E865 DLL). It also covers the four cgo-only mock-handler registries.
func TestAuditCgoRegistryDestroyPaths(t *testing.T) {
	before := auditCgoCountsNow()
	check := func(what string) {
		t.Helper()
		got := auditCgoCountsNow()
		if got != before {
			t.Fatalf("%s: %+v, want %+v", what, got, before)
		}
	}

	callback := NewURLRequestCallback(&auditCgoNoopURLRequestCallback{})
	callback.Destroy()

	runnable := NewRunnable(func(Runnable) {})
	runnable.Destroy()

	bufferCallback := NewBufferCallback(func(BufferCallback, Buffer) {})
	bufferCallback.Destroy()

	provider := NewUploadDataProvider(&auditCgoNoopUploadProvider{})
	provider.Destroy()

	executor := NewExecutor(func(Executor, Runnable) {})
	executor.Destroy()

	statusListener := NewURLRequestStatusListener(func(URLRequestStatusListener, URLRequestStatusListenerStatus) {})
	statusListener.Destroy()

	finishedListener := NewURLRequestFinishedInfoListener(func(URLRequestFinishedInfoListener, RequestFinishedInfo, URLResponseInfo, Error) {
	})
	finishedListener.Destroy()

	params := NewEngineParams()
	params.SetEnableQuic(false)
	params.SetEnableHTTP2(true)
	engine := NewEngine()
	if got := engine.StartWithParams(params); got != ResultSuccess {
		t.Fatalf("Engine.StartWithParams: %v", got)
	}
	params.Destroy()
	stream := engine.StreamEngine().CreateStream(&auditCgoNoopStreamCallback{})
	stream.Destroy()
	engine.Shutdown()
	engine.Destroy()
	check("stream/engine lifecycle")

	engineWith := NewEngineWith(&auditCgoNoopEngineHandler{})
	engineWith.Destroy()
	check("NewEngineWith.Destroy")

	bufferWith := NewBufferWith(&auditCgoNoopBufferHandler{})
	bufferWith.Destroy()
	check("NewBufferWith.Destroy")

	requestWith := NewURLRequestWith(&auditCgoNoopURLRequestHandler{})
	requestWith.Destroy()
	check("NewURLRequestWith.Destroy")

	sinkWith := NewUploadDataSinkWith(&auditCgoNoopUploadSinkHandler{})
	sinkWith.Destroy()
	check("NewUploadDataSinkWith.Destroy")

	engineDialer := NewEngine()
	engineDialer.SetDialer(func(string, uint16) int { return -104 })
	engineDialer.SetUDPDialer(func(string, uint16) (int, string, uint16, func()) { return -104, "", 0, nil })
	engineDialer.Destroy()
	check("dialer Destroy")

	var fired atomic.Bool
	id := registerSocketClose(func() { fired.Store(true) })
	notifySocketClose(id)
	if !fired.Load() {
		t.Fatal("notifySocketClose did not invoke callback")
	}
	check("socket close notify")
}
