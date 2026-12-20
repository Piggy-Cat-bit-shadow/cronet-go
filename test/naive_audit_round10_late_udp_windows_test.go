//go:build windows

package test

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	cronet "github.com/sagernet/cronet-go"
	"github.com/sagernet/sing/common/logger"
	"golang.org/x/sys/windows"
)

var procGetHandleInformation = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetHandleInformation")

func auditHandleIsOpen(handle windows.Handle) bool {
	var flags uint32
	ok, _, _ := procGetHandleInformation.Call(uintptr(handle), uintptr(unsafe.Pointer(&flags)))
	return ok != 0
}

type auditLateUDPSuccessDialer struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	onClose chan struct{}
	once    sync.Once

	// Optional gate set by the test after Shutdown returned; when non-nil the
	// on_close callback blocks here to prove it cannot block shutdown/destroy.
	onCloseRelease chan struct{}

	handle     atomic.Uintptr
	closeCount atomic.Int32
}

func (d *auditLateUDPSuccessDialer) Dial(address string, port uint16) (int, string, uint16, func()) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	defer d.once.Do(func() { close(d.exited) })
	handle, err := windows.Socket(windows.AF_INET, windows.SOCK_DGRAM, windows.IPPROTO_UDP)
	if err != nil {
		return -104, "", 0, nil
	}
	d.handle.Store(uintptr(handle))
	onClose := func() {
		if d.closeCount.Add(1) == 1 {
			close(d.onClose)
		}
		if d.onCloseRelease != nil {
			<-d.onCloseRelease
		}
	}
	return int(handle), "127.0.0.1", 0, onClose
}

// TestNaiveAuditRound10LateUDPSuccessClosedAndNotified exercises the UDP arm
// of the late-success boundary: QUIC asks for a UDP socket, the dialer blocks,
// Engine.Shutdown returns bounded, then the dialer returns a real UDP socket
// handle and on_close closure. Chromium must close that fd, invoke on_close
// exactly once asynchronously, let the old call exit, and leave a second
// engine usable.
func TestNaiveAuditRound10LateUDPSuccessClosedAndNotified(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)
	dialer := &auditLateUDPSuccessDialer{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		onClose: make(chan struct{}),
	}

	engine := cronet.NewEngine()
	if !engine.SetTrustedRootCertificates(string(srv.caPEM)) {
		t.Fatal("SetTrustedRootCertificates failed")
	}
	engine.SetUDPDialer(dialer.Dial)
	params := cronet.NewEngineParams()
	params.SetEnableQuic(true)
	params.SetEnableHTTP2(true)
	if err := params.SetHostResolverRules("MAP example.org 127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if result := engine.StartWithParams(params); result != cronet.ResultSuccess {
		t.Fatalf("StartWithParams: %v", result)
	}
	params.Destroy()

	streamEngine := engine.StreamEngine()
	conn := streamEngine.CreateConn(context.Background(), logger.NOP(), true, false)
	if err := conn.Start("CONNECT", "https://example.org:443", map[string]string{
		"-force-quic": "true",
	}, 0, false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-dialer.entered:
		t.Log("AUDIT11 UDP late: custom UDP dialer entered")
	case <-time.After(8 * time.Second):
		_ = engine.Shutdown()
		engine.Destroy()
		t.Fatal("AUDIT11 UDP late: custom UDP dialer was never called")
	}

	shutdownResult := make(chan cronet.Result, 1)
	shutdownStart := time.Now()
	go func() { shutdownResult <- engine.Shutdown() }()
	released := false
	select {
	case result := <-shutdownResult:
		t.Logf("AUDIT11 UDP late: Shutdown returned in %v while UDP dialer blocked (result=%v)",
			time.Since(shutdownStart), result)
	case <-time.After(1500 * time.Millisecond):
		close(dialer.release)
		released = true
		select {
		case <-shutdownResult:
		case <-time.After(5 * time.Second):
		}
		if os.Getenv("CRONET_NAIVE_AUDIT_ALLOW_BLOCKED") != "1" {
			engine.Destroy()
			t.Fatal("AUDIT11 UDP late: Shutdown stayed blocked with blocking UDP dialer")
		}
		t.Log("AUDIT11 UDP late: [diagnostic mode] old DLL blocked as expected; continuing to validate fd/on_close mechanics")
	}

	var releaseOnClose func()
	if !released {
		dialer.onCloseRelease = make(chan struct{})
		var onCloseReleaseOnce sync.Once
		releaseOnClose = func() {
			onCloseReleaseOnce.Do(func() { close(dialer.onCloseRelease) })
		}
		defer releaseOnClose()
		close(dialer.release)
	}
	select {
	case <-dialer.onClose:
		t.Logf("AUDIT11 UDP late: on_close called once after abandoned late success (count=%d)",
			dialer.closeCount.Load())
	case <-time.After(4 * time.Second):
		engine.Destroy()
		t.Fatal("AUDIT11 UDP late: on_close was never called")
	}
	if got := dialer.closeCount.Load(); got != 1 {
		engine.Destroy()
		t.Fatalf("AUDIT11 UDP late: on_close count=%d, want 1", got)
	}
	handle := windows.Handle(dialer.handle.Load())
	if handle == 0 {
		t.Fatal("AUDIT11 UDP late: dialer did not store a handle")
	}
	if auditHandleIsOpen(handle) {
		// Give the worker a short moment to finish DialResult destruction; the
		// notification is dispatched asynchronously and fd close precedes it.
		deadline := time.Now().Add(2 * time.Second)
		for auditHandleIsOpen(handle) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if auditHandleIsOpen(handle) {
		engine.Destroy()
		t.Fatalf("AUDIT11 UDP late: late successful UDP fd %#x is still open", handle)
	}
	t.Logf("AUDIT11 UDP late: fd %#x closed after late success", handle)

	select {
	case <-dialer.exited:
		t.Log("AUDIT11 UDP late: old UDP dialer call exited")
	case <-time.After(4 * time.Second):
		engine.Destroy()
		t.Fatal("AUDIT11 UDP late: old UDP dialer call did not exit")
	}
	if releaseOnClose != nil {
		// on_close was posted asynchronously and is currently blocked. Destroy
		// (ordinary engine teardown) must still return promptly; the blocked
		// notification must not hold the network/engine shutdown path.
		destroyDone := make(chan struct{})
		destroyStart := time.Now()
		go func() {
			engine.Destroy()
			close(destroyDone)
		}()
		select {
		case <-destroyDone:
			t.Logf("AUDIT11 UDP late: Destroy returned in %v while on_close is blocked",
				time.Since(destroyStart))
		case <-time.After(1500 * time.Millisecond):
			releaseOnClose()
			<-destroyDone
			t.Fatal("AUDIT11 UDP late: Destroy stayed blocked on a blocking on_close callback")
		}
		releaseOnClose()
		time.Sleep(50 * time.Millisecond)
		if got := dialer.closeCount.Load(); got != 1 {
			t.Fatalf("AUDIT11 UDP late: on_close count after unblock=%d, want 1", got)
		}
		t.Log("AUDIT11 UDP late: blocked on_close was invoked exactly once")
	} else {
		engine.Destroy()
	}

	// Second engine basic usability after the old engine was destroyed while
	// its UDP worker was blocked and later completed successfully.
	engine2 := cronet.NewEngine()
	params2 := cronet.NewEngineParams()
	params2.SetEnableQuic(false)
	params2.SetEnableHTTP2(true)
	if result := engine2.StartWithParams(params2); result != cronet.ResultSuccess {
		t.Fatalf("second StartWithParams: %v", result)
	}
	params2.Destroy()
	if engine2.Version() == "" {
		t.Fatal("second engine has no version")
	}
	_ = engine2.Shutdown()
	engine2.Destroy()
	t.Log("AUDIT11 UDP late: second engine started, reported version and shut down")
}
