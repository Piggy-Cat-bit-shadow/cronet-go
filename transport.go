package cronet

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync"
)

// RoundTripper is a wrapper from URLRequest to http.RoundTripper
type RoundTripper struct {
	CheckRedirect func(newLocationUrl string) bool
	Engine        Engine
	Executor      Executor

	closeEngine   bool
	closeExecutor bool
	executorQueue *roundTripperExecutorQueue
	testHooks     *roundTripperTestHooks
	initMu        sync.Mutex
	defaultsReady bool
}

// roundTripperTestHooks are unexported deterministic failure seams. Production
// RoundTripper leaves testHooks nil and calls the native methods directly.
type roundTripperTestHooks struct {
	initRequest         func(URLRequest, Engine, string, URLRequestParams, URLRequestCallback, Executor) Result
	startRequest        func(URLRequest) Result
	readRequest         func(URLRequest, Buffer) Result
	newBuffer           func([]byte) Buffer
	afterDefaultInit    func()
	destroyRequest      func(URLRequest)
	beforeCleanupSubmit func()
	contextCancelSeen   func(error)
}

// roundTripperExecutorQueue serializes callbacks for the executor owned by a
// RoundTripper when the caller did not provide one. Cronet posts request and
// upload callbacks in order; starting a fresh goroutine for each task can run
// upload Read and Close concurrently and invalidate the provider mid-callback.
type roundTripperExecutorQueue struct {
	access  sync.Mutex
	queue   []Runnable
	running bool
}

func (q *roundTripperExecutorQueue) execute(_ Executor, command Runnable) {
	q.access.Lock()
	q.queue = append(q.queue, command)
	if !q.running {
		q.running = true
		go q.drain()
	}
	q.access.Unlock()
}

func (q *roundTripperExecutorQueue) drain() {
	for {
		q.access.Lock()
		if len(q.queue) == 0 {
			q.running = false
			q.access.Unlock()
			return
		}
		command := q.queue[0]
		q.queue[0] = Runnable{}
		q.queue = q.queue[1:]
		q.access.Unlock()

		command.Run()
		command.Destroy()
	}
}

func (t *RoundTripper) close() {
	if t.closeEngine {
		t.closeEngine = false
		t.Engine.Shutdown()
		t.Engine.Destroy()
	}
	if t.closeExecutor {
		t.closeExecutor = false
		t.Executor.Destroy()
	}
}

func (t *RoundTripper) initRequest(request URLRequest, engine Engine, url string, params URLRequestParams, callback URLRequestCallback, executor Executor) Result {
	if t.testHooks != nil && t.testHooks.initRequest != nil {
		return t.testHooks.initRequest(request, engine, url, params, callback, executor)
	}
	return request.InitWithParams(engine, url, params, callback, executor)
}

func (t *RoundTripper) startRequest(request URLRequest) Result {
	if t.testHooks != nil && t.testHooks.startRequest != nil {
		return t.testHooks.startRequest(request)
	}
	return request.Start()
}

func (t *RoundTripper) readRequest(request URLRequest, buffer Buffer) Result {
	if t.testHooks != nil && t.testHooks.readRequest != nil {
		return t.testHooks.readRequest(request, buffer)
	}
	return request.Read(buffer)
}

func (t *RoundTripper) newReadBuffer(data []byte) Buffer {
	if t.testHooks != nil && t.testHooks.newBuffer != nil {
		return t.testHooks.newBuffer(data)
	}
	buffer := NewBuffer()
	// Native owns the read storage for the whole in-flight operation. Caller p
	// is only written by our OnReadCompleted copy after native has returned the
	// buffer; native never retains or writes the caller's address (and no cgo
	// pointer crosses the asynchronous call boundary).
	buffer.InitWithAlloc(int64(len(data)))
	return buffer
}

func (t *RoundTripper) destroyRequest(request URLRequest) {
	if t.testHooks != nil && t.testHooks.destroyRequest != nil {
		t.testHooks.destroyRequest(request)
		return
	}
	request.Destroy()
}

func roundTripperResultError(operation string, result Result) error {
	return fmt.Errorf("cronet: URLRequest.%s returned result %d", operation, int(result))
}

// ensureDefaults initializes the lazily-owned Engine/Executor once, even when
// several goroutines call RoundTrip concurrently for the first time. Public
// Engine/Executor fields are read only under this lock during initialization;
// callers must configure them (and CheckRedirect/test hooks) before sharing the
// RoundTripper between requests.
func (t *RoundTripper) ensureDefaults() (Engine, Executor) {
	t.initMu.Lock()
	defer t.initMu.Unlock()
	if t.defaultsReady {
		return t.Engine, t.Executor
	}
	var emptyEngine Engine
	if t.Engine == emptyEngine {
		engineParams := NewEngineParams()
		engineParams.SetEnableHTTP2(true)
		engineParams.SetEnableQuic(true)
		engineParams.SetEnableBrotli(true)
		engineParams.SetUserAgent("Go-http-client/1.1")
		t.Engine = NewEngine()
		t.Engine.StartWithParams(engineParams)
		engineParams.Destroy()
		t.closeEngine = true
	}
	var emptyExecutor Executor
	if t.Executor == emptyExecutor {
		queue := &roundTripperExecutorQueue{}
		t.Executor = NewExecutor(queue.execute)
		t.executorQueue = queue
		t.closeExecutor = true
	}
	if t.closeEngine || t.closeExecutor {
		runtime.SetFinalizer(t, (*RoundTripper).close)
	}
	t.defaultsReady = true
	if t.testHooks != nil && t.testHooks.afterDefaultInit != nil {
		t.testHooks.afterDefaultInit()
	}
	return t.Engine, t.Executor
}

func (t *RoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	engine, executor := t.ensureDefaults()
	requestParams := NewURLRequestParams()
	if request.Method == "" {
		requestParams.SetMethod("GET")
	} else {
		requestParams.SetMethod(request.Method)
	}
	for key, values := range request.Header {
		for _, value := range values {
			header := NewHTTPHeader()
			header.SetName(key)
			header.SetValue(value)
			requestParams.AddHeader(header)
			header.Destroy()
		}
	}
	var uploadProvider UploadDataProvider
	if request.Body != nil {
		uploadProvider = NewUploadDataProvider(&bodyUploadProvider{request.Body, request.GetBody, request.ContentLength})
		requestParams.SetUploadDataProvider(uploadProvider)
		requestParams.SetUploadDataExecutor(executor)
	}
	responseHandler := urlResponse{
		checkRedirect: t.CheckRedirect,
		roundTripper:  t,
		response: http.Response{
			Request:    request,
			Proto:      request.Proto,
			ProtoMajor: request.ProtoMajor,
			ProtoMinor: request.ProtoMinor,
			Header:     make(http.Header),
		},
		read:   make(chan int),
		cancel: make(chan struct{}),
		done:   make(chan struct{}),
	}
	responseHandler.response.Body = &responseHandler
	responseHandler.wg.Add(1)

	callback := NewURLRequestCallback(&responseHandler)
	responseHandler.callback = callback
	responseHandler.executor = executor
	urlRequest := NewURLRequest()
	responseHandler.request = urlRequest
	cleanupBeforeStart := func(resultErr error) (*http.Response, error) {
		urlRequest.Destroy()
		callback.Destroy()
		if uploadProvider.ptr != 0 {
			// Native request destruction of a never-started request does not
			// invoke UploadDataProvider.Close; release both the provider stub
			// and the HTTP body reader explicitly on the synchronous failure.
			uploadProvider.Destroy()
			_ = request.Body.Close()
		}
		responseHandler.finishBeforeStart(resultErr)
		return nil, resultErr
	}
	initResult := t.initRequest(urlRequest, engine, request.URL.String(), requestParams, callback, executor)
	requestParams.Destroy()
	if initResult != ResultSuccess {
		resultErr := roundTripperResultError("InitWithParams", initResult)
		return cleanupBeforeStart(resultErr)
	}
	// Callbacks may be posted to the executor before Start returns on this
	// goroutine. Hold the same ownership lock as terminal/destroy so a fast
	// terminal callback cannot destroy the request under the Start call.
	responseHandler.access.Lock()
	startResult := t.startRequest(urlRequest)
	responseHandler.access.Unlock()
	if startResult != ResultSuccess {
		resultErr := roundTripperResultError("Start", startResult)
		return cleanupBeforeStart(resultErr)
	}
	// Monitor the request context only after Start succeeded. Before that,
	// Close/Cancel would act on an unstarted (or already destroyed) request.
	go responseHandler.monitorContext(request.Context())
	responseHandler.wg.Wait()
	responseHandler.access.Lock()
	resultErr := responseHandler.resultErr
	responseHandler.access.Unlock()
	return &responseHandler.response, resultErr
}

type urlResponse struct {
	checkRedirect func(newLocationUrl string) bool

	wg           sync.WaitGroup
	wgDone       sync.Once
	request      URLRequest
	callback     URLRequestCallback
	executor     Executor
	response     http.Response
	err          error
	roundTripper *RoundTripper // prevent GC from finalizing RoundTripper while request is in progress

	access     sync.Mutex
	readMu     sync.Mutex
	read       chan int
	readTarget []byte
	readBuffer Buffer
	cancel     chan struct{}
	done       chan struct{}
	// terminal is set once by the first terminal owner under access. done may
	// remain open after terminal while the executor runs the final cleanup
	// task (callback stub release, then finishTerminal). All native Cancel/
	// Destroy calls must check terminal under access so they never touch the
	// already-destroyed request.
	terminal bool
	// redirectRejected marks a synthetic response returned because
	// CheckRedirect declined a redirect. Canceling the native request for
	// teardown must not turn that already-decided response into an error.
	redirectRejected bool
	// resultDecided freezes RoundTrip's outcome. The first of response headers,
	// rejected redirect, terminal failure, or context cancellation decides it.
	// Context cancellation after a successful/rejected response still cancels
	// body reads, but it must not rewrite the result RoundTrip will return.
	resultDecided bool
	resultErr     error
}

// finishBeforeStart records a synchronous Init/Start failure before any
// callback can exist. It wakes RoundTrip's wait and prevents a later waiter
// from hanging forever; the caller has already destroyed the request/callback.
func (r *urlResponse) finishBeforeStart(err error) {
	r.access.Lock()
	if r.err == nil {
		r.err = err
	}
	r.resultDecided = true
	r.resultErr = r.err
	r.terminal = true
	r.wgDone.Do(r.wg.Done)
	select {
	case <-r.done:
	default:
		close(r.done)
	}
	r.access.Unlock()
}

// finishTerminal is the final release barrier for normal native terminals.
// close() first marks terminal and destroys the URLRequest, then invokes this
// method. Callers wait on done (and RoundTrip on wgDone) only after the
// request is destroyed. Round11's callback-stub ownership wraps this step in
// a Runnable on the same executor, destroys the native callback stub after
// the terminal callback returns, and only then closes done.
func (r *urlResponse) finishTerminal() {
	r.wgDone.Do(r.wg.Done)
	close(r.done)
}

func (r *urlResponse) monitorContext(ctx context.Context) {
	if ctx.Done() == nil {
		return
	}
	select {
	case <-r.cancel:
	case <-r.done:
	case <-ctx.Done():
		var contextCancelSeen func(error)
		if hooks := r.roundTripper.testHooks; hooks != nil {
			contextCancelSeen = hooks.contextCancelSeen
		}
		cancelErr := ctx.Err()
		r.access.Lock()
		if r.terminal {
			r.access.Unlock()
			if contextCancelSeen != nil {
				contextCancelSeen(cancelErr)
			}
			return
		}
		if !r.resultDecided {
			if r.err == nil {
				r.err = cancelErr
			}
			r.resultDecided = true
			r.resultErr = r.err
			r.access.Unlock()
			if contextCancelSeen != nil {
				contextCancelSeen(cancelErr)
			}
			r.Close()
			return
		}
		if r.redirectRejected {
			// The synthetic redirect response is already the decided result.
			// Cancel() was requested by OnRedirectReceived; teardown is in
			// progress and must finish with a nil RoundTrip error.
			r.access.Unlock()
			if contextCancelSeen != nil {
				contextCancelSeen(cancelErr)
			}
			return
		}
		// Response headers were already delivered to RoundTrip. Cancellation
		// now belongs to body reads only; do not alter the frozen result.
		if r.err == nil {
			r.err = cancelErr
		}
		r.access.Unlock()
		if contextCancelSeen != nil {
			contextCancelSeen(cancelErr)
		}
		r.Close()
	}
}

func (r *urlResponse) OnRedirectReceived(self URLRequestCallback, request URLRequest, info URLResponseInfo, newLocationUrl string) {
	if r.checkRedirect != nil && !r.checkRedirect(newLocationUrl) {
		r.access.Lock()
		if r.terminal {
			r.access.Unlock()
			return
		}
		r.response.Status = info.StatusText()
		r.response.StatusCode = info.StatusCode()
		headerLen := info.HeaderSize()
		for i := 0; i < headerLen; i++ {
			header := info.HeaderAt(i)
			r.response.Header.Set(header.Name(), header.Value())
		}
		r.response.Body = io.NopCloser(io.MultiReader())
		r.redirectRejected = true
		if !r.resultDecided {
			r.resultDecided = true
			r.resultErr = nil
		}
		request.Cancel()
		r.access.Unlock()
		// Do not release RoundTrip here. Cancel posts the native terminal
		// callback; finishTerminal (after callback-stub cleanup and after the
		// executor Execute call returned) performs the single wgDone+close(done).
		// The returned 3xx response therefore means the request callback and
		// native objects have been fully owned/released; redirectRejected keeps
		// the recorded err nil so RoundTrip returns the response, not an error.
		return
	}
	r.access.Lock()
	if r.terminal {
		r.access.Unlock()
		return
	}
	select {
	case <-r.cancel:
		r.access.Unlock()
		return
	default:
	}
	request.FollowRedirect()
	r.access.Unlock()
}

func (r *urlResponse) OnResponseStarted(self URLRequestCallback, request URLRequest, info URLResponseInfo) {
	r.access.Lock()
	defer r.access.Unlock()
	if r.terminal || r.redirectRejected {
		return
	}
	if r.resultDecided && r.resultErr != nil {
		// Context cancellation won before response headers; the terminal
		// finishTerminal path will wake RoundTrip with that error.
		return
	}
	if !r.resultDecided {
		r.resultDecided = true
		r.resultErr = nil
	}
	r.response.Status = info.StatusText()
	r.response.StatusCode = info.StatusCode()
	headerLen := info.HeaderSize()

	for i := 0; i < headerLen; i++ {
		header := info.HeaderAt(i)
		r.response.Header.Set(header.Name(), header.Value())
	}
	contentLength, _ := strconv.Atoi(r.response.Header.Get("Content-Length"))
	r.response.ContentLength = int64(contentLength)
	r.response.TransferEncoding = r.response.Header.Values("Content-Transfer-Encoding")
	r.wgDone.Do(r.wg.Done)
}

func (r *urlResponse) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		// Zero-length Read must not submit a zero-size Buffer to native: that
		// would satisfy the request with an empty terminal and silently
		// truncate the response body. Go's io.Reader permits (0,nil) here.
		return 0, nil
	}
	r.readMu.Lock()
	defer r.readMu.Unlock()

	select {
	case <-r.done:
		return 0, r.errorValue()
	default:
	}

	r.access.Lock()

	select {
	case <-r.done:
		err = r.err
		r.access.Unlock()
		return 0, err
	default:
	}
	if r.terminal {
		err = r.err
		r.access.Unlock()
		<-r.done
		return 0, err
	}
	select {
	case <-r.cancel:
		r.access.Unlock()
		<-r.done
		return 0, net.ErrClosed
	default:
	}

	buffer := r.roundTripper.newReadBuffer(p)
	allocationOK := buffer.ptr != 0
	var bufferSize int64
	if allocationOK {
		bufferSize = buffer.Size()
	}
	if !allocationOK || bufferSize != int64(len(p)) {
		// InitWithAlloc returns void. A failed allocation leaves a live Buffer
		// with Size()==0; submitting it would be accepted by native Read and
		// end the body with an empty success. Reject before request.Read and
		// tear down both objects explicitly: local Buffer here, request via
		// Cancel -> real terminal -> closeLocked destroys it once.
		r.readTarget = nil
		r.readBuffer = Buffer{}
		allocationErr := fmt.Errorf("cronet: RoundTripper read buffer allocation failed: want %d bytes, got %d", len(p), bufferSize)
		if r.err == nil {
			r.err = allocationErr
		}
		resultErr := r.err
		if !r.terminal {
			r.request.Cancel()
		}
		r.access.Unlock()
		if buffer.ptr != 0 {
			buffer.Destroy()
		}
		<-r.done
		return 0, resultErr
	}
	r.readBuffer = buffer
	r.readTarget = p
	readResult := r.roundTripper.readRequest(r.request, buffer)
	if readResult != ResultSuccess {
		// A failed URLRequest.Read does not take ownership of the Buffer. The
		// callback cannot arrive to return it, so destroy it here and record the
		// failure before cancelling the still-live request.
		if r.readBuffer.ptr == buffer.ptr {
			r.readBuffer = Buffer{}
		}
		r.readTarget = nil
		if r.err == nil {
			r.err = roundTripperResultError("Read", readResult)
		}
		resultErr := r.err
		if !r.terminal {
			// Keep access held across Cancel. A concurrent terminal owner needs
			// the same lock before Destroy; thus this cannot race with Destroy
			// and cannot use a released request. (RoundTripper executors must
			// dispatch Execute asynchronously, not inline inside Cancel.)
			r.request.Cancel()
		}
		r.access.Unlock()
		if buffer.ptr != 0 {
			buffer.Destroy()
		}
		// close() keeps the specific Read error, owns request.Destroy, and
		// closes done only after the final resource barrier (including the
		// callback stub once the Common terminal cleanup is attached).
		<-r.done
		return 0, resultErr
	}
	r.access.Unlock()

	select {
	case bytesRead := <-r.read:
		return bytesRead, nil
	case <-r.done:
		err = r.errorValue()
		r.access.Lock()
		r.readTarget = nil
		// Native Read(done) destroys an accepted Buffer itself and never sends
		// OnReadCompleted. Drop our stale reference without a second Destroy.
		if r.readBuffer.ptr == buffer.ptr {
			r.readBuffer = Buffer{}
		}
		r.access.Unlock()
		return 0, err
	}
}

func (r *urlResponse) errorValue() error {
	r.access.Lock()
	defer r.access.Unlock()
	return r.err
}

func (r *urlResponse) Close() error {
	r.access.Lock()
	if r.terminal {
		r.access.Unlock()
		<-r.done
		return os.ErrClosed
	}
	select {
	case <-r.cancel:
		r.access.Unlock()
		<-r.done
		return os.ErrClosed
	case <-r.done:
		r.access.Unlock()
		return os.ErrClosed
	default:
		close(r.cancel)
		r.request.Cancel()
	}
	r.access.Unlock()

	// Wait for the cancel callback to complete before returning.
	// This ensures that the request is fully destroyed before the caller
	// can destroy the engine or executor.
	<-r.done
	return nil
}

func (r *urlResponse) OnReadCompleted(self URLRequestCallback, request URLRequest, info URLResponseInfo, buffer Buffer, bytesRead int64) {
	r.access.Lock()

	if bytesRead == 0 {
		r.releaseReadBuffer(buffer)
		r.readTarget = nil
		r.closeLocked(request, io.EOF)
		return
	}

	terminatedOrCanceled := r.terminal
	if !terminatedOrCanceled {
		select {
		case <-r.cancel:
			terminatedOrCanceled = true
		case <-r.done:
			terminatedOrCanceled = true
		default:
		}
	}
	if terminatedOrCanceled {
		r.releaseReadBuffer(buffer)
		r.readTarget = nil
		r.access.Unlock()
		return
	}
	if r.readTarget == nil {
		// A low-level caller called URLRequest.Read directly without going
		// through urlResponse.Read; no caller-owned slice needs a copy here.
		r.releaseReadBuffer(buffer)
		r.access.Unlock()
		return
	}
	data := buffer.DataSlice()
	if int64(len(data)) < bytesRead {
		bytesRead = int64(len(data))
	}
	n := copy(r.readTarget, data[:bytesRead])
	r.readTarget = nil
	// Release native buffer before waking Read. On return Read's caller slice
	// already owns its copied bytes and native no longer references it.
	r.releaseReadBuffer(buffer)
	r.read <- n
	r.access.Unlock()
}

// releaseReadBuffer returns the Buffer ownership handed back by
// URLRequestCallbackHandler.OnReadCompleted(). The underlying native request
// releases or destroys a Buffer that it never delivers; once it invokes
// OnReadCompleted, the application owns the Buffer even when cancellation won
// the select below.
func (r *urlResponse) releaseReadBuffer(buffer Buffer) {
	if buffer.ptr != 0 {
		buffer.Destroy()
	}
	if r.readBuffer.ptr == buffer.ptr {
		r.readBuffer = Buffer{}
	}
}

func (r *urlResponse) OnSucceeded(self URLRequestCallback, request URLRequest, info URLResponseInfo) {
	r.close(request, io.EOF)
}

func (r *urlResponse) OnFailed(self URLRequestCallback, request URLRequest, info URLResponseInfo, error Error) {
	r.close(request, ErrorFromError(error))
}

func (r *urlResponse) OnCanceled(self URLRequestCallback, request URLRequest, info URLResponseInfo) {
	r.close(request, context.Canceled)
}

func (r *urlResponse) close(request URLRequest, err error) {
	r.access.Lock()
	r.closeLocked(request, err)
}

// closeLocked performs the one terminal transition with r.access held and
// releases that lock before returning. The native request is destroyed first;
// the native callback stub is destroyed and the final wg/done signals are
// published by a subsequent task on the same serial executor, after this
// callback has returned to native code.
func (r *urlResponse) closeLocked(request URLRequest, err error) {
	if r.terminal {
		r.access.Unlock()
		return
	}
	r.terminal = true

	if r.err == nil && !r.redirectRejected {
		r.err = err
	}
	if !r.resultDecided {
		r.resultDecided = true
		r.resultErr = r.err
	}

	r.roundTripper.destroyRequest(request)
	callback := r.callback
	executor := r.executor
	submitReturned := make(chan struct{})
	var beforeCleanupSubmit func()
	if hooks := r.roundTripper.testHooks; hooks != nil {
		beforeCleanupSubmit = hooks.beforeCleanupSubmit
	}
	r.access.Unlock()

	// The terminal callback is still on the native URLRequestCallbackStub's
	// stack. Destroy that stub only from a following task on the same serial
	// executor. finishTerminal (including closing done) runs after the native
	// callback stub has been released, so <-done means all request resources
	// have been returned. Executor.Execute must queue asynchronously; running
	// the task inline would violate Cronet's Executor contract and recurse.
	cleanup := NewRunnable(func(Runnable) {
		// The submission goroutine may still be inside the native
		// Executor.Execute call after the task became runnable. Do not publish
		// the final release signal (or destroy callback) until that call has
		// actually returned. Submitting from a goroutine remains necessary so
		// an unbuffered/full serial executor cannot deadlock its own worker.
		<-submitReturned
		callback.Destroy()
		r.finishTerminal()
	})
	// closeLocked is normally entered from the terminal callback itself, which
	// is running on the single worker of this serial executor. Calling
	// Execute synchronously there blocks on an unbuffered/full task queue while
	// the only worker is this callback: a self-deadlock. Submit from a separate
	// goroutine. For a serial executor (Execute only queues; the worker runs
	// one Runnable.Run to completion before taking the next task), this task
	// cannot run until the terminal callback has returned to native and its
	// Runnable has finished; the FIFO executor is the callback-return gate.
	go func() {
		if beforeCleanupSubmit != nil {
			beforeCleanupSubmit()
		}
		executor.Execute(cleanup)
		close(submitReturned)
	}()
}

type bodyUploadProvider struct {
	body          io.ReadCloser
	getBody       func() (io.ReadCloser, error)
	contentLength int64
}

func (p *bodyUploadProvider) Length(self UploadDataProvider) int64 {
	return p.contentLength
}

func (p *bodyUploadProvider) Read(self UploadDataProvider, sink UploadDataSink, buffer Buffer) {
	n, err := p.body.Read(buffer.DataSlice())
	if err != nil {
		if p.contentLength == -1 && err == io.EOF {
			sink.OnReadSucceeded(0, true)
			return
		}
		sink.OnReadError(err.Error())
	} else {
		sink.OnReadSucceeded(int64(n), false)
	}
}

func (p *bodyUploadProvider) Rewind(self UploadDataProvider, sink UploadDataSink) {
	if p.getBody == nil {
		sink.OnRewindError("unsupported")
		return
	}
	p.body.Close()
	newBody, err := p.getBody()
	if err != nil {
		sink.OnRewindError(err.Error())
		return
	}
	p.body = newBody
	sink.OnRewindSucceeded()
}

func (p *bodyUploadProvider) Close(self UploadDataProvider) {
	self.Destroy()
	p.body.Close()
}
