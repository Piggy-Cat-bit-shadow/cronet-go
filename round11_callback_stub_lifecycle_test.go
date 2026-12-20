//go:build windows && amd64

package cronet

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type round11DestroyRecorder struct {
	count atomic.Int32
	mu    sync.Mutex
	ptrs  []uintptr
}

func (r *round11DestroyRecorder) record(ptr uintptr) {
	r.count.Add(1)
	r.mu.Lock()
	r.ptrs = append(r.ptrs, ptr)
	r.mu.Unlock()
}

func round11InstallDestroyRecorder(t *testing.T, record func(uintptr)) *round11DestroyRecorder {
	t.Helper()
	recorder := &round11DestroyRecorder{}
	if record == nil {
		record = recorder.record
	}
	hook := record
	urlRequestCallbackDestroyObserver.Store(&hook)
	t.Cleanup(func() {
		urlRequestCallbackDestroyObserver.CompareAndSwap(&hook, nil)
	})
	return recorder
}

func round11WaitDestroyCount(t *testing.T, recorder *round11DestroyRecorder, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if int(recorder.count.Load()) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("native URLRequestCallbackStub destroy calls = %d, want %d", recorder.count.Load(), want)
}

func round11CallbackRegistryLen() int {
	urlRequestCallbackAccess.RLock()
	defer urlRequestCallbackAccess.RUnlock()
	return len(urlRequestCallbackMap)
}

func TestRound11RoundTripperDestroysNativeCallbackStubExactlyOnce(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		baseline := round11CallbackRegistryLen()
		recorder := round11InstallDestroyRecorder(t, nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "callback-stub-success")
		}))
		defer server.Close()
		_, body, err := round10Get(t, transport, server.URL+"/success")
		if err != nil || body != "callback-stub-success" {
			t.Fatalf("success request body=%q err=%v", body, err)
		}
		round11WaitDestroyCount(t, recorder, 1)
		if got := round11CallbackRegistryLen(); got != baseline {
			t.Fatalf("callback registry after success = %d, want baseline %d", got, baseline)
		}
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		if len(recorder.ptrs) != 1 || recorder.ptrs[0] == 0 {
			t.Fatalf("destroyed callback pointers = %#v, want one nonzero pointer", recorder.ptrs)
		}
	})

	t.Run("failed", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		baseline := round11CallbackRegistryLen()
		recorder := round11InstallDestroyRecorder(t, nil)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		url := "http://" + listener.Addr().String() + "/must-fail"
		_ = listener.Close()
		if _, _, err := round10Get(t, transport, url); err == nil {
			t.Fatal("request to closed localhost listener unexpectedly succeeded")
		}
		round11WaitDestroyCount(t, recorder, 1)
		if got := round11CallbackRegistryLen(); got != baseline {
			t.Fatalf("callback registry after failure = %d, want baseline %d", got, baseline)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		baseline := round11CallbackRegistryLen()
		recorder := round11InstallDestroyRecorder(t, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var startedOnce sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedOnce.Do(func() { close(started) })
			<-release
		}))
		defer server.Close()
		defer close(release)
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/cancel", nil)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			response *http.Response
			err      error
		}
		resultCh := make(chan result, 1)
		go func() {
			response, err := transport.RoundTrip(req)
			resultCh <- result{response, err}
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("server did not receive request before cancel")
		}
		cancel()
		var got result
		select {
		case got = <-resultCh:
		case <-time.After(10 * time.Second):
			t.Fatal("RoundTrip did not return after context cancel")
		}
		if got.response != nil && got.response.Body != nil {
			_ = got.response.Body.Close()
		}
		if got.err == nil {
			t.Fatal("canceled RoundTrip returned nil error")
		}
		round11WaitDestroyCount(t, recorder, 1)
		if got := round11CallbackRegistryLen(); got != baseline {
			t.Fatalf("callback registry after cancel = %d, want baseline %d", got, baseline)
		}
	})
}

func TestRound11DoneStaysOpenUntilNativeCallbackStubIsReleased(t *testing.T) {
	engine := round10BindingNewEngine(t)
	transport := &RoundTripper{Engine: engine}
	defer transport.close()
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "callback-stub-barrier")
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/barrier", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	state, ok := response.Body.(*urlResponse)
	if !ok {
		t.Fatalf("response body type = %T, want *urlResponse", response.Body)
	}
	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(response.Body)
		readDone <- err
	}()
	var callbackPtr uintptr
	select {
	case callbackPtr = <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup never reached native URLRequestCallbackStub.Destroy")
	}
	if callbackPtr == 0 {
		t.Fatal("cleanup tried to destroy a zero callback pointer")
	}
	select {
	case <-state.done:
		t.Fatal("done closed while native callback stub destruction was still blocked")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-readDone:
		t.Fatalf("body read returned while cleanup was blocked: %v", err)
	default:
	}
	releaseStub()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("final body read: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("body read did not finish after callback stub destruction was released")
	}
	select {
	case <-state.done:
	default:
		t.Fatal("done did not close after resource cleanup completed")
	}
	round11WaitDestroyCount(t, recorder, 1)
	_ = response.Body.Close()
}
