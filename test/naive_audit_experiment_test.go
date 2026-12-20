package test

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// auditBlockingDialer makes the host dialer hang, optionally honoring ctx.
type auditBlockingDialer struct {
	entered chan struct{}
	exited  chan struct{}
	release chan struct{}
	honor   bool
}

func (d *auditBlockingDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	defer func() {
		if d.exited != nil {
			select {
			case d.exited <- struct{}{}:
			default:
			}
		}
	}()
	if d.honor {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.release:
			return nil, net.ErrClosed
		}
	}
	<-d.release
	return nil, net.ErrClosed
}

func (d *auditBlockingDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

func auditWait(t *testing.T, name string, ch <-chan error, d time.Duration) (bool, error) {
	t.Helper()
	select {
	case err := <-ch:
		return true, err
	case <-time.After(d):
		t.Logf("AUDIT %s: still blocked after %v", name, d)
		return false, nil
	}
}

func auditWaitSignal(name string, ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// TestNaiveAuditBlockingDialerClose demonstrates whether Native engine destruction
// can complete while a custom TCP dialer callback is blocked.
func TestNaiveAuditBlockingDialerClose(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)
	dialer := &auditBlockingDialer{entered: make(chan struct{}, 64), exited: make(chan struct{}, 64), release: make(chan struct{})}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		Dialer:              dialer,
		TestPreambleTimeout: 5 * time.Second,
	})

	dialResult := make(chan error, 1)
	go func() {
		_, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialResult <- err
	}()

	select {
	case <-dialer.entered:
		t.Log("AUDIT dialer callback entered")
	case <-time.After(5 * time.Second):
		t.Fatal("dialer was never called")
	}

	closeResult := make(chan error, 1)
	start := time.Now()
	go func() { closeResult <- client.Close() }()

	done, err := auditWait(t, "Close while dialer blocked", closeResult, 2*time.Second)
	if done {
		t.Logf("AUDIT Close completed before release in %v err=%v", time.Since(start), err)
	} else {
		t.Logf("AUDIT Close did NOT complete within %v while dialer callback is blocked", 2*time.Second)
	}

	close(dialer.release)
	done2, err2 := auditWait(t, "Close after dialer release", closeResult, 5*time.Second)
	t.Logf("AUDIT Close after dialer release completed=%v err=%v elapsed=%v", done2, err2, time.Since(start))
	select {
	case e := <-dialResult:
		t.Logf("AUDIT dial result err=%v", e)
	case <-time.After(3 * time.Second):
		t.Logf("AUDIT dial did not return")
	}
	if !done2 {
		t.Fatal("Close did not complete even after dialer release")
	}
}

// TestNaiveAuditContextHonoringDialerClose is the positive control: the same
// blocking dialer that honors ctx cancellation should not hold Close up.
func TestNaiveAuditContextHonoringDialerClose(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)
	dialer := &auditBlockingDialer{entered: make(chan struct{}, 64), release: make(chan struct{}), honor: true}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		Dialer:              dialer,
		TestPreambleTimeout: 5 * time.Second,
	})
	dialResult := make(chan error, 1)
	go func() {
		_, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialResult <- err
	}()
	select {
	case <-dialer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("dialer was never called")
	}
	closeResult := make(chan error, 1)
	start := time.Now()
	go func() { closeResult <- client.Close() }()
	done, err := auditWait(t, "ctx-honoring Close", closeResult, 3*time.Second)
	t.Logf("AUDIT ctx-honoring dialer Close completed=%v err=%v elapsed=%v", done, err, time.Since(start))
	close(dialer.release)
	if !done {
		select {
		case err2 := <-closeResult:
			t.Logf("AUDIT ctx-honoring Close later completed err=%v", err2)
		case <-time.After(3 * time.Second):
			t.Log("AUDIT ctx-honoring Close did not complete after release")
		}
	}
}

// TestNaiveAuditRequestCancelDoesNotCancelDial checks whether cancellation of one
// request/socket reaches the in-flight custom dialer callback.
func TestNaiveAuditRequestCancelDoesNotCancelDial(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)
	dialer := &auditBlockingDialer{entered: make(chan struct{}, 64), exited: make(chan struct{}, 64), release: make(chan struct{}), honor: true}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		Dialer:              dialer,
		TestPreambleTimeout: 2 * time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	t.Logf("AUDIT request dial err=%v after %v", err, time.Since(start))
	if !auditWaitSignal("dialer entered", dialer.entered, 2*time.Second) {
		t.Fatal("dialer never entered")
	}
	exited := auditWaitSignal("dialer exit after request cancel", dialer.exited, 1500*time.Millisecond)
	t.Logf("AUDIT dialer exited within 1.5s after request cancellation: %v", exited)
	close(dialer.release)
	client.Close()
}
