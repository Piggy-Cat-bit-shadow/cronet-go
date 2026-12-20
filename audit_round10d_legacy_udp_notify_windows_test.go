//go:build with_purego && windows

package cronet

import (
	"context"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/sing/common/logger"
)

// TestAuditLegacyUDPOnCloseSettlesBeforeShutdownReturns models an old C/Go
// caller that never installs the new dialer-idle callback. Its UDP on_close
// must be invoked synchronously and therefore must have run before the legacy
// factory destructor's WaitForIdle lets Shutdown return. The optional idle
// registration is disabled only for this test (unexported hook).
func TestAuditLegacyUDPOnCloseSettlesBeforeShutdownReturns(t *testing.T) {
	old := disableDialerIdleRegistrationForTesting
	disableDialerIdleRegistrationForTesting = true
	defer func() { disableDialerIdleRegistrationForTesting = old }()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	exited := make(chan struct{})
	closeStarted := make(chan struct{})
	closeGate := make(chan struct{})
	closeFinished := make(chan struct{})
	var closeCount atomic.Int32
	var handle atomic.Uintptr
	dialer := func(address string, port uint16) (int, string, uint16, func()) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
		if err != nil {
			return -104, "", 0, nil
		}
		handle.Store(uintptr(fd))
		defer close(exited)
		onClose := func() {
			closeCount.Add(1)
			close(closeStarted)
			<-closeGate
			close(closeFinished)
		}
		return int(fd), "127.0.0.1", 0, onClose
	}

	engine := NewEngine()
	engine.SetUDPDialer(dialer)
	params := NewEngineParams()
	params.SetEnableQuic(true)
	params.SetEnableHTTP2(true)
	if err := params.SetHostResolverRules("MAP example.org 127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if result := engine.StartWithParams(params); result != ResultSuccess {
		t.Fatalf("StartWithParams: %v", result)
	}
	params.Destroy()
	streamEngine := engine.StreamEngine()
	conn := streamEngine.CreateConn(context.Background(), logger.NOP(), true, false)
	streamTerminated := make(chan struct{})
	conn.setOnTerminate(func() { close(streamTerminated) })
	if err := conn.Start("CONNECT", "https://example.org:443", map[string]string{
		"-force-quic": "true",
	}, 0, false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		_ = engine.Shutdown()
		engine.Destroy()
		t.Fatal("legacy UDP dialer was never called")
	}
	if handle.Load() != 0 {
		t.Log("unexpected pre-created handle")
	}
	// Retire the CONNECT stream through its normal cancellation path while the
	// Engine is still alive. The legacy Shutdown below is only about waiting
	// for the blocked UDP dialer/on_close worker, not about owning active
	// streams. conn.Done closes before the native stream Destroy is submitted;
	// wait for terminate's onTerminate callback (after Destroy returned) so the
	// Engine cannot be shut down before that native request has been committed.
	if err := conn.Close(); err != nil {
		engine.Destroy()
		t.Fatalf("closing CONNECT connection while Engine is alive: %v", err)
	}
	select {
	case <-streamTerminated:
	case <-time.After(5 * time.Second):
		close(release)
		close(closeGate)
		_ = engine.Shutdown()
		engine.Destroy()
		t.Fatal("CONNECT connection did not finish native stream Destroy before Shutdown")
	}

	shutdownDone := make(chan Result, 1)
	go func() { shutdownDone <- engine.Shutdown() }()
	// Let Shutdown enter the legacy factory WaitForIdle blocking on our worker.
	time.Sleep(100 * time.Millisecond)
	close(release)
	select {
	case <-closeStarted:
	case <-time.After(4 * time.Second):
		close(closeGate)
		engine.Destroy()
		t.Fatal("legacy UDP on_close was not invoked")
	}
	// Legacy on_close runs synchronously in the worker; Shutdown's legacy
	// WaitForIdle must still be blocked while on_close is blocked.
	select {
	case <-shutdownDone:
		close(closeGate)
		engine.Destroy()
		t.Fatal("legacy Shutdown returned before its synchronous UDP on_close completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(closeGate)
	var shutdownResult Result
	select {
	case shutdownResult = <-shutdownDone:
	case <-time.After(5 * time.Second):
		engine.Destroy()
		t.Fatal("legacy Shutdown did not return after UDP dialer was released")
	}
	select {
	case <-closeFinished:
	default:
		engine.Destroy()
		t.Fatal("legacy UDP on_close did not finish before Shutdown returned")
	}
	// In legacy mode on_close is synchronous inside the worker callback. The
	// destructor waited for that worker, so it must already be fully settled.
	if got := closeCount.Load(); got != 1 {
		engine.Destroy()
		t.Fatalf("legacy UDP on_close count after Shutdown returned = %d, want 1", got)
	}
	select {
	case <-exited:
	default:
	}
	if shutdownResult != ResultSuccess {
		engine.Destroy()
		t.Fatalf("legacy Shutdown result = %v, want %v", shutdownResult, ResultSuccess)
	}
	engine.Destroy()
	t.Log("AUDIT11 legacy: UDP on_close settled before legacy Shutdown returned")
}
