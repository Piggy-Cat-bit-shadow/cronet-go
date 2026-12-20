package cronet

import (
	"context"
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

func (t *RoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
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
		runtime.SetFinalizer(t, (*RoundTripper).close)
	}
	var emptyExecutor Executor
	if t.Executor == emptyExecutor {
		queue := &roundTripperExecutorQueue{}
		t.Executor = NewExecutor(queue.execute)
		t.closeExecutor = true
		if !t.closeEngine {
			runtime.SetFinalizer(t, (*RoundTripper).close)
		}
	}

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
	if request.Body != nil {
		uploadProvider := NewUploadDataProvider(&bodyUploadProvider{request.Body, request.GetBody, request.ContentLength})
		requestParams.SetUploadDataProvider(uploadProvider)
		requestParams.SetUploadDataExecutor(t.Executor)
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
	go responseHandler.monitorContext(request.Context())

	callback := NewURLRequestCallback(&responseHandler)
	urlRequest := NewURLRequest()
	responseHandler.request = urlRequest
	urlRequest.InitWithParams(t.Engine, request.URL.String(), requestParams, callback, t.Executor)
	requestParams.Destroy()
	urlRequest.Start()
	responseHandler.wg.Wait()
	responseHandler.access.Lock()
	resultErr := responseHandler.err
	responseHandler.access.Unlock()
	return &responseHandler.response, resultErr
}

type urlResponse struct {
	checkRedirect func(newLocationUrl string) bool

	wg           sync.WaitGroup
	wgDone       sync.Once
	request      URLRequest
	response     http.Response
	err          error
	roundTripper *RoundTripper // prevent GC from finalizing RoundTripper while request is in progress

	access     sync.Mutex
	read       chan int
	readBuffer Buffer
	cancel     chan struct{}
	done       chan struct{}
	// redirectRejected marks a synthetic response returned because
	// CheckRedirect declined a redirect. Canceling the native request for
	// teardown must not turn that already-decided response into an error.
	redirectRejected bool
}

func (r *urlResponse) monitorContext(ctx context.Context) {
	if ctx.Done() == nil {
		return
	}
	select {
	case <-r.cancel:
	case <-r.done:
	case <-ctx.Done():
		r.access.Lock()
		if r.err == nil {
			r.err = ctx.Err()
		}
		r.access.Unlock()
		r.Close()
	}
}

func (r *urlResponse) OnRedirectReceived(self URLRequestCallback, request URLRequest, info URLResponseInfo, newLocationUrl string) {
	if r.checkRedirect != nil && !r.checkRedirect(newLocationUrl) {
		r.access.Lock()
		r.response.Status = info.StatusText()
		r.response.StatusCode = info.StatusCode()
		headerLen := info.HeaderSize()
		for i := 0; i < headerLen; i++ {
			header := info.HeaderAt(i)
			r.response.Header.Set(header.Name(), header.Value())
		}
		r.response.Body = io.NopCloser(io.MultiReader())
		r.redirectRejected = true
		r.access.Unlock()
		request.Cancel()
		r.wgDone.Do(r.wg.Done)
		return
	}
	request.FollowRedirect()
}

func (r *urlResponse) OnResponseStarted(self URLRequestCallback, request URLRequest, info URLResponseInfo) {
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

	r.readBuffer = NewBuffer()
	// No data callback is needed for a read Buffer: its backing storage is
	// caller-owned. Passing a zero callback avoids creating an app-owned
	// native callback stub for every Read (and never destroying it).
	r.readBuffer.InitWithDataAndCallback(p, BufferCallback{})
	r.request.Read(r.readBuffer)
	r.access.Unlock()

	select {
	case bytesRead := <-r.read:
		return bytesRead, nil
	case <-r.cancel:
		return 0, net.ErrClosed
	case <-r.done:
		return 0, r.errorValue()
	}
}

func (r *urlResponse) errorValue() error {
	r.access.Lock()
	defer r.access.Unlock()
	return r.err
}

func (r *urlResponse) Close() error {
	r.access.Lock()
	select {
	case <-r.cancel:
		r.access.Unlock()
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
	defer r.access.Unlock()

	if bytesRead == 0 {
		r.releaseReadBuffer(buffer)
		r.close(request, io.EOF)
		return
	}

	select {
	case <-r.cancel:
		r.releaseReadBuffer(buffer)
	case <-r.done:
		r.releaseReadBuffer(buffer)
	case r.read <- int(bytesRead):
		r.releaseReadBuffer(buffer)
	}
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
	defer r.access.Unlock()

	select {
	case <-r.done:
		return
	default:
	}

	if r.err == nil && !r.redirectRejected {
		r.err = err
	}

	r.wgDone.Do(r.wg.Done)
	close(r.done)
	request.Destroy()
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
