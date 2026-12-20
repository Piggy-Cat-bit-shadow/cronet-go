package test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// auditLateTCPSuccessDialer blocks, then returns a real successful *net.TCPConn
// to a test listener. This is the Round10 late-success case: the native worker
// finally produces a valid fd after shutdown already returned, and the fd must
// be closed exactly once without becoming a live connection.
type auditLateTCPSuccessDialer struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	once    sync.Once
	target  string
}

func (d *auditLateTCPSuccessDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	defer d.once.Do(func() { close(d.exited) })
	return net.DialTimeout("tcp", d.target, time.Second)
}

func (d *auditLateTCPSuccessDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

// TestNaiveAuditRound10LateTCPSuccessFdClosed covers the warning from Codex
// review: the old fixture only returned an error from the released dialer and
// merely logged a timeout for the old callback exit. This test makes the dial
// actually succeed late, observes the peer EOF caused by Chromium closing the
// returned fd, waits for the old call to exit, and then proves a second engine
// can complete a real Naive CONNECT + echo while the old worker is unwinding.
func TestNaiveAuditRound10LateTCPSuccessFdClosed(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)

	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	acceptedCh := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := targetLn.Accept()
		if acceptErr == nil {
			acceptedCh <- conn
		}
	}()

	dialer := &auditLateTCPSuccessDialer{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		target:  targetLn.Addr().String(),
	}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		Dialer:              dialer,
		TestPreambleTimeout: 5 * time.Second,
	})
	dialResult := make(chan error, 1)
	go func() {
		_, dialErr := client.DialContext(context.Background(), N.NetworkTCP,
			M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialResult <- dialErr
	}()
	select {
	case <-dialer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("late-success dialer was never called")
	}

	closeResult := make(chan error, 1)
	closeStart := time.Now()
	go func() { closeResult <- client.Close() }()
	released := false
	select {
	case closeErr := <-closeResult:
		t.Logf("AUDIT11 TCP late: Close returned in %v while dialer still blocked (err=%v)",
			time.Since(closeStart), closeErr)
	case <-time.After(1500 * time.Millisecond):
		close(dialer.release)
		released = true
		select {
		case <-closeResult:
		case <-time.After(5 * time.Second):
		}
		if os.Getenv("CRONET_NAIVE_AUDIT_ALLOW_BLOCKED") != "1" {
			t.Fatal("AUDIT11 TCP late: Close stayed blocked with blocking custom dialer")
		}
		t.Log("AUDIT11 TCP late: [diagnostic mode] old DLL blocked as expected; continuing to validate fd mechanics")
	}

	// The old dialer is still blocked at this point. Release it so it returns a
	// genuinely successful TCP connection and its duplicated fd to the native
	// worker (which is already detached/abandoned).
	if !released {
		close(dialer.release)
	}

	var accepted net.Conn
	select {
	case accepted = <-acceptedCh:
		t.Logf("AUDIT11 TCP late: target accepted connection from %s", accepted.RemoteAddr())
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 TCP late: released dialer never connected to target")
	}
	_ = accepted.SetReadDeadline(time.Now().Add(4 * time.Second))
	buf := make([]byte, 1)
	n, readErr := accepted.Read(buf)
	t.Logf("AUDIT11 TCP late: after abandoned success, peer read n=%d err=%v", n, readErr)
	if n != 0 || !errors.Is(readErr, io.EOF) {
		t.Fatalf("AUDIT11 TCP late: native did not close the late successful fd (n=%d err=%v)", n, readErr)
	}
	_ = accepted.Close()

	select {
	case <-dialer.exited:
		t.Log("AUDIT11 TCP late: old dialer call exited after returning success")
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 TCP late: old dialer call did not exit")
	}
	select {
	case dialErr := <-dialResult:
		t.Logf("AUDIT11 TCP late: old DialContext result err=%v", dialErr)
	case <-time.After(4 * time.Second):
		t.Log("AUDIT11 TCP late: old DialContext did not return")
	}

	// A brand new engine must complete real business after the old engine has
	// been torn down while its worker was blocked and later completed late.
	client2 := srv.newClient(t, cronet.NaiveClientOptions{})
	conn2, err := client2.DialContext(context.Background(), N.NetworkTCP,
		M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Fatalf("AUDIT11 TCP late: next engine DialContext failed: %v", err)
	}
	roundTripConn(t, conn2, []byte("second-engine-after-late-tcp-success"))
	_ = conn2.Close()
	t.Log("AUDIT11 TCP late: second engine completed CONNECT + echo")
}
