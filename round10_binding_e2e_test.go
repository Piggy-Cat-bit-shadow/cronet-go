//go:build windows && amd64

// These are the same native end-to-end cases for both bindings: run them with
// `-tags with_purego` and without it against the same E865 DLL.
package cronet

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func round10BindingNewEngine(t *testing.T) Engine {
	t.Helper()
	params := NewEngineParams()
	params.SetEnableCheckResult(false)
	engine := NewEngine()
	if got := engine.StartWithParams(params); got != ResultSuccess {
		params.Destroy()
		engine.Destroy()
		t.Fatalf("start engine: %v", got)
	}
	params.Destroy()
	t.Cleanup(func() {
		engine.Shutdown()
		engine.Destroy()
	})
	return engine
}

func round10Get(t *testing.T, transport *RoundTripper, url string) (int, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return 0, "", err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read response body: %v", readErr)
	}
	return resp.StatusCode, string(body), nil
}

func TestRound10BindingEndToEnd(t *testing.T) {
	t.Run("success_then_second_request", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/first":
				_, _ = io.WriteString(w, "first-body")
			case "/second":
				_, _ = io.WriteString(w, "second-body")
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		for _, item := range []struct{ path, want string }{{"/first", "first-body"}, {"/second", "second-body"}} {
			status, body, err := round10Get(t, transport, server.URL+item.path)
			if err != nil {
				t.Fatalf("GET %s: %v", item.path, err)
			}
			if status != http.StatusOK || body != item.want {
				t.Fatalf("GET %s = status %d body %q, want 200 %q", item.path, status, body, item.want)
			}
		}
	})

	t.Run("connection_failure_then_second_request", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		closed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		unreachable := "http://" + closed.Addr().String() + "/must-fail"
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := round10Get(t, transport, unreachable); err == nil {
			t.Fatal("request to a closed localhost listener unexpectedly succeeded")
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "after-failure")
		}))
		defer server.Close()
		status, body, err := round10Get(t, transport, server.URL+"/ok")
		if err != nil || status != http.StatusOK || body != "after-failure" {
			t.Fatalf("second request after failure = status %d body %q err %v", status, body, err)
		}
	})

	t.Run("context_cancel_then_second_request", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		defer transport.close()
		started := make(chan struct{})
		release := make(chan struct{})
		var startedOnce sync.Once
		blocking := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedOnce.Do(func() { close(started) })
			<-release
		}))
		defer blocking.Close()
		defer close(release)

		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, blocking.URL+"/blocked", nil)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			resp *http.Response
			err  error
		}
		resultCh := make(chan result, 1)
		go func() {
			resp, err := transport.RoundTrip(req)
			resultCh <- result{resp, err}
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
		if got.resp != nil && got.resp.Body != nil {
			_ = got.resp.Body.Close()
		}
		if got.err == nil || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancelled RoundTrip error = %v, want context.Canceled", got.err)
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "after-cancel")
		}))
		defer server.Close()
		status, body, err := round10Get(t, transport, server.URL+"/ok")
		if err != nil || status != http.StatusOK || body != "after-cancel" {
			t.Fatalf("second request after cancel = status %d body %q err %v", status, body, err)
		}
	})

	t.Run("repeated_transport_close", func(t *testing.T) {
		engine := round10BindingNewEngine(t)
		transport := &RoundTripper{Engine: engine}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "close-ok")
		}))
		defer server.Close()
		status, body, err := round10Get(t, transport, server.URL+"/ok")
		if err != nil || status != http.StatusOK || body != "close-ok" {
			t.Fatalf("request before close = status %d body %q err %v", status, body, err)
		}
		transport.close()
		transport.close()
		transport.close()
	})
}
