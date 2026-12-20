//go:build with_purego

package cronet

import (
	"unsafe"

	"github.com/sagernet/cronet-go/internal/cronet"
)

func NewURLRequest() URLRequest {
	ptr := cronet.UrlRequestCreate()
	registerURLRequest(ptr)
	return URLRequest{ptr}
}

func (r URLRequest) Destroy() {
	unregisterURLRequest(r.ptr)
	cronet.UrlRequestDestroy(r.ptr)
}

func (r URLRequest) SetClientContext(context unsafe.Pointer) {
	cronet.UrlRequestSetClientContext(r.ptr, uintptr(context))
}

func (r URLRequest) ClientContext() unsafe.Pointer {
	return unsafe.Pointer(cronet.UrlRequestGetClientContext(r.ptr))
}

func (r URLRequest) InitWithParams(engine Engine, url string, params URLRequestParams, callback URLRequestCallback, executor Executor) Result {
	if urlRequestWasUsed(r.ptr) {
		return ResultIllegalStateRequestAlreadyInitialized
	}
	result := Result(cronet.UrlRequestInitWithParams(r.ptr, engine.ptr, url, params.ptr, callback.ptr, executor.ptr))
	if result == ResultSuccess {
		markURLRequestUsed(r.ptr)
	}
	return result
}

func (r URLRequest) Start() Result {
	// Cronet_UrlRequestImpl::Start dereferences engine_ before checking
	// request_, so an uninitialized request crashes the native library even
	// when enableCheckResult is false. Mirror the documented result here.
	if !urlRequestWasUsed(r.ptr) {
		return ResultIllegalStateRequestNotInitialized
	}
	result := Result(cronet.UrlRequestStart(r.ptr))
	if result == ResultSuccess {
		markURLRequestUsed(r.ptr)
	}
	return result
}

func (r URLRequest) FollowRedirect() Result {
	if !urlRequestWasUsed(r.ptr) {
		return ResultIllegalStateUnexpectedRedirect
	}
	return Result(cronet.UrlRequestFollowRedirect(r.ptr))
}

func (r URLRequest) Read(buffer Buffer) Result {
	if !urlRequestWasUsed(r.ptr) {
		return ResultIllegalStateUnexpectedRead
	}
	return Result(cronet.UrlRequestRead(r.ptr, buffer.ptr))
}

func (r URLRequest) Cancel() {
	cronet.UrlRequestCancel(r.ptr)
}

func (r URLRequest) IsDone() bool {
	return cronet.UrlRequestIsDone(r.ptr)
}

func (r URLRequest) GetStatus(listener URLRequestStatusListener) {
	// There is no executor to deliver a callback to before a successful
	// InitWithParams; calling native here dereferences executor_ (nil).
	if !urlRequestWasUsed(r.ptr) {
		return
	}
	cronet.UrlRequestGetStatus(r.ptr, listener.ptr)
}
