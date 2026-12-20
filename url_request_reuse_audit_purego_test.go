//go:build with_purego

package cronet

import (
	"testing"
	"time"
)

type requestAuditCancelCapture struct {
	done chan struct{}
}

func (*requestAuditCancelCapture) OnRedirectReceived(URLRequestCallback, URLRequest, URLResponseInfo, string) {
}
func (*requestAuditCancelCapture) OnResponseStarted(URLRequestCallback, URLRequest, URLResponseInfo) {
}
func (*requestAuditCancelCapture) OnReadCompleted(URLRequestCallback, URLRequest, URLResponseInfo, Buffer, int64) {
}
func (*requestAuditCancelCapture) OnSucceeded(URLRequestCallback, URLRequest, URLResponseInfo) {}
func (*requestAuditCancelCapture) OnFailed(URLRequestCallback, URLRequest, URLResponseInfo, Error) {
}
func (h *requestAuditCancelCapture) OnCanceled(URLRequestCallback, URLRequest, URLResponseInfo) {
	close(h.done)
}

func TestRequestExecutorAuditRequestReuseAfterTerminalIsRejected(t *testing.T) {
	engine := requestAuditNewEngine(t)
	defer engine.Destroy()

	executor, stopExecutor := requestAuditSerialExecutor(t)
	defer stopExecutor()
	capture := &requestAuditCancelCapture{done: make(chan struct{})}
	callback := NewURLRequestCallback(capture)
	defer callback.Destroy()
	params := NewURLRequestParams()
	defer params.Destroy()

	request := NewURLRequest()
	if got := request.InitWithParams(engine, "http://127.0.0.1:1/", params, callback, executor); got != ResultSuccess {
		t.Fatalf("initial InitWithParams: %v", got)
	}
	if got := request.Start(); got != ResultSuccess {
		t.Fatalf("initial Start: %v", got)
	}
	request.Cancel()
	select {
	case <-capture.done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive terminal callback")
	}
	if !request.IsDone() {
		t.Fatal("request not done after terminal callback")
	}
	reuseResult := request.InitWithParams(engine, "http://127.0.0.1:1/", params, callback, executor)
	if reuseResult != ResultIllegalStateRequestAlreadyInitialized {
		// Native E865 returns SUCCESS here, flips IsDone back to false, then
		// rejects Start with ALREADY_STARTED and leaves Destroy unsafe. Do not
		// Destroy on this expected-broken path; the wrapper guard prevents it.
		if reuseResult == ResultSuccess {
			t.Fatalf("InitWithParams after terminal = %v (IsDone=%v, Start=%v); want %v", reuseResult, request.IsDone(), request.Start(), ResultIllegalStateRequestAlreadyInitialized)
		}
		t.Fatalf("InitWithParams after terminal = %v, want %v", reuseResult, ResultIllegalStateRequestAlreadyInitialized)
	}
	if !request.IsDone() {
		t.Fatal("rejected re-init changed IsDone")
	}
	if got := request.Start(); got != ResultIllegalStateRequestAlreadyStarted {
		t.Fatalf("Start after rejected re-init = %v, want %v", got, ResultIllegalStateRequestAlreadyStarted)
	}
	request.Destroy()
	if got := engine.Shutdown(); got != ResultSuccess {
		t.Fatalf("engine.Shutdown: %v", got)
	}
}
