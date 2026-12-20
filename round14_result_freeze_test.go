//go:build windows && amd64

package cronet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestRound14RejectedRedirectLateCancelKeeps302Nil(t *testing.T) {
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
		http.Redirect(writer, request, "/must-not-follow", http.StatusFound)
	}))
	defer server.Close()
	transport := &RoundTripper{
		Engine:   engine,
		Executor: scheduler.Executor,
		CheckRedirect: func(string) bool {
			return false
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/redirect-late-cancel", nil)
	if err != nil {
		t.Fatal(err)
	}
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
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("rejected redirect never reached paused callback-stub cleanup")
	}
	// Response is already chosen as 302/nil and cleanup is paused on the native
	// callback stub. A late context cancellation must not rewrite that result.
	cancel()
	select {
	case value := <-resultCh:
		t.Fatalf("RoundTrip returned before paused stub cleanup: response=%v err=%v", value.response, value.err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseStub()
	var resultValue result
	select {
	case resultValue = <-resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("RoundTrip did not return after stub cleanup release")
	}
	if resultValue.err != nil {
		t.Fatalf("late context cancel changed rejected redirect result: err=%v", resultValue.err)
	}
	if resultValue.response == nil || resultValue.response.StatusCode != http.StatusFound {
		t.Fatalf("rejected redirect response = %v, want 302", resultValue.response)
	}
	_ = resultValue.response.Body.Close()
	round11WaitDestroyCount(t, recorder, 1)
}

func TestRound14CancelBeforeRedirectDecisionRemainsError(t *testing.T) {
	engine := round10NewEngine(t)
	scheduler := round10SerialExecutor(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, "/must-not-follow", http.StatusFound)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	contextSeen := make(chan error, 1)
	var seenInRedirect error
	transport := &RoundTripper{
		Engine:   engine,
		Executor: scheduler.Executor,
		testHooks: &roundTripperTestHooks{contextCancelSeen: func(err error) {
			select {
			case contextSeen <- err:
			default:
			}
		}},
		CheckRedirect: func(string) bool {
			// Cancel before deciding the redirect and wait until monitorContext
			// has actually frozen the error result. Returning false afterwards
			// must not clear or replace it with a 302 result.
			cancel()
			select {
			case seenInRedirect = <-contextSeen:
			case <-time.After(5 * time.Second):
				t.Error("context cancellation was not processed before redirect decision")
			}
			return false
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/redirect-early-cancel", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel-first RoundTrip error = %v, want context.Canceled", err)
	}
	if !errors.Is(seenInRedirect, context.Canceled) {
		t.Fatalf("contextCancelSeen error = %v, want context.Canceled", seenInRedirect)
	}
}
