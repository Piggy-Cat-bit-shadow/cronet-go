package test

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// auditObservedConn is deliberately not *net.TCPConn/*net.UDPConn, forcing the
// socket-pair relay branch in NaiveClient's Go dialer wrappers. It observes
// whether a relay ever starts reading it and how many times it is closed.
type auditObservedConn struct {
	net.Conn
	readStarted atomic.Int32
	closeCount  atomic.Int32
	closed      chan struct{}
	closeOnce   sync.Once
}

func newAuditObservedConn(conn net.Conn) *auditObservedConn {
	return &auditObservedConn{Conn: conn, closed: make(chan struct{})}
}

func (c *auditObservedConn) Read(p []byte) (int, error) {
	c.readStarted.Add(1)
	return c.Conn.Read(p)
}

func (c *auditObservedConn) Close() error {
	c.closeCount.Add(1)
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type auditLateTCPRelayDialer struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	once    sync.Once
	target  string
	connCh  chan *auditObservedConn
}

func (d *auditLateTCPRelayDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	defer d.once.Do(func() { close(d.exited) })
	conn, err := net.DialTimeout("tcp", d.target, time.Second)
	if err != nil {
		return nil, err
	}
	observed := newAuditObservedConn(conn)
	d.connCh <- observed
	return observed, nil
}

func (d *auditLateTCPRelayDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

// TestNaiveAuditRound10LateTCPRelayRejectedAfterClose makes the dialer return a
// wrapped (non-*net.TCPConn) connection after Close already completed, forcing
// the Go TCP relay branch. The relay admission must reject it: no relay goroutine
// (no Read), exactly one Close of the returned connection, and the next engine
// must still be able to perform real Naive traffic.
func TestNaiveAuditRound10LateTCPRelayRejectedAfterClose(t *testing.T) {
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
		if conn, acceptErr := targetLn.Accept(); acceptErr == nil {
			acceptedCh <- conn
		}
	}()

	dialer := &auditLateTCPRelayDialer{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		target:  targetLn.Addr().String(),
		connCh:  make(chan *auditObservedConn, 1),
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
		t.Fatal("TCP relay late dialer was never called")
	}

	closeResult := make(chan error, 1)
	closeStart := time.Now()
	go func() { closeResult <- client.Close() }()
	released := false
	select {
	case closeErr := <-closeResult:
		t.Logf("AUDIT11 TCP relay: Close returned in %v while dialer blocked (err=%v)",
			time.Since(closeStart), closeErr)
	case <-time.After(1500 * time.Millisecond):
		close(dialer.release)
		released = true
		select {
		case <-closeResult:
		case <-time.After(5 * time.Second):
		}
		if os.Getenv("CRONET_NAIVE_AUDIT_ALLOW_BLOCKED") != "1" {
			t.Fatal("AUDIT11 TCP relay: Close stayed blocked with blocking dialer")
		}
		t.Log("AUDIT11 TCP relay: [diagnostic mode] old DLL blocked as expected; continuing to validate relay admission mechanics")
	}

	if !released {
		close(dialer.release)
	}
	var observed *auditObservedConn
	select {
	case observed = <-dialer.connCh:
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 TCP relay: dialer did not return a wrapped connection")
	}
	if got := len(acceptedCh); got != 0 {
		_ = (<-acceptedCh).Close()
	}
	select {
	case <-observed.closed:
		t.Log("AUDIT11 TCP relay: late wrapped conn closed by relay admission")
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 TCP relay: late wrapped conn was not closed")
	}
	time.Sleep(150 * time.Millisecond)
	if got := observed.readStarted.Load(); got != 0 {
		t.Fatalf("AUDIT11 TCP relay: relay started reading a post-Close connection (%d reads)", got)
	}
	if got := observed.closeCount.Load(); got != 1 {
		t.Fatalf("AUDIT11 TCP relay: late conn Close count=%d, want exactly 1", got)
	}
	select {
	case <-dialer.exited:
		t.Log("AUDIT11 TCP relay: old dialer call exited after rejection")
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 TCP relay: old dialer call did not exit")
	}
	select {
	case dialErr := <-dialResult:
		t.Logf("AUDIT11 TCP relay: old DialContext result err=%v", dialErr)
	case <-time.After(4 * time.Second):
		t.Log("AUDIT11 TCP relay: old DialContext did not return")
	}

	client2 := srv.newClient(t, cronet.NaiveClientOptions{})
	conn2, err := client2.DialContext(context.Background(), N.NetworkTCP,
		M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Fatalf("AUDIT11 TCP relay: next engine DialContext failed: %v", err)
	}
	roundTripConn(t, conn2, []byte("second-engine-after-tcp-relay-rejection"))
	_ = conn2.Close()
	t.Log("AUDIT11 TCP relay: second engine completed CONNECT + echo")
}

type auditLateUDPRelayDialer struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	once    sync.Once
	target  string
	connCh  chan *auditObservedConn
}

func (d *auditLateUDPRelayDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkUDP {
		return nil, net.ErrClosed
	}
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	defer d.once.Do(func() { close(d.exited) })
	targetAddr, err := net.ResolveUDPAddr("udp", d.target)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp", nil, targetAddr)
	if err != nil {
		return nil, err
	}
	observed := newAuditObservedConn(conn)
	d.connCh <- observed
	return observed, nil
}

func (d *auditLateUDPRelayDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

// TestNaiveAuditRound10LateUDPRelayRejectedAfterClose is the UDP counterpart:
// QUIC's custom UDP dialer returns a wrapped *net.UDPConn after client.Close,
// forcing NaiveClient's UDP relay branch. No new relay may be registered after
// Close, the returned connection must be closed once, and the next engine must
// be able to complete real Naive traffic (normal TCP path).
func TestNaiveAuditRound10LateUDPRelayRejectedAfterClose(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)

	targetConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer targetConn.Close()

	dialer := &auditLateUDPRelayDialer{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		target:  targetConn.LocalAddr().String(),
		connCh:  make(chan *auditObservedConn, 1),
	}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		QUIC:                true,
		Dialer:              dialer,
		TestPreambleTimeout: 5 * time.Second,
	})
	dialResult := make(chan error, 1)
	go func() {
		_, dialErr := client.DialEarly(context.Background(),
			M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialResult <- dialErr
	}()
	select {
	case <-dialer.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("UDP relay late dialer was never called")
	}

	closeResult := make(chan error, 1)
	closeStart := time.Now()
	go func() { closeResult <- client.Close() }()
	released := false
	select {
	case closeErr := <-closeResult:
		t.Logf("AUDIT11 UDP relay: Close returned in %v while UDP dialer blocked (err=%v)",
			time.Since(closeStart), closeErr)
	case <-time.After(1500 * time.Millisecond):
		close(dialer.release)
		released = true
		select {
		case <-closeResult:
		case <-time.After(5 * time.Second):
		}
		if os.Getenv("CRONET_NAIVE_AUDIT_ALLOW_BLOCKED") != "1" {
			t.Fatal("AUDIT11 UDP relay: Close stayed blocked with blocking UDP dialer")
		}
		t.Log("AUDIT11 UDP relay: [diagnostic mode] old DLL blocked as expected; continuing to validate relay admission mechanics")
	}

	if !released {
		close(dialer.release)
	}
	var observed *auditObservedConn
	select {
	case observed = <-dialer.connCh:
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 UDP relay: dialer did not return a wrapped UDP connection")
	}
	select {
	case <-observed.closed:
		t.Log("AUDIT11 UDP relay: late wrapped conn closed by relay admission")
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 UDP relay: late wrapped conn was not closed")
	}
	time.Sleep(150 * time.Millisecond)
	if got := observed.readStarted.Load(); got != 0 {
		t.Fatalf("AUDIT11 UDP relay: relay started reading a post-Close connection (%d reads)", got)
	}
	if got := observed.closeCount.Load(); got != 1 {
		t.Fatalf("AUDIT11 UDP relay: late conn Close count=%d, want exactly 1", got)
	}
	select {
	case <-dialer.exited:
		t.Log("AUDIT11 UDP relay: old UDP dialer call exited after rejection")
	case <-time.After(4 * time.Second):
		t.Fatal("AUDIT11 UDP relay: old UDP dialer call did not exit")
	}
	select {
	case dialErr := <-dialResult:
		t.Logf("AUDIT11 UDP relay: old DialEarly result err=%v", dialErr)
	case <-time.After(4 * time.Second):
		t.Log("AUDIT11 UDP relay: old DialEarly did not return")
	}

	client2 := srv.newClient(t, cronet.NaiveClientOptions{})
	conn2, err := client2.DialContext(context.Background(), N.NetworkTCP,
		M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Fatalf("AUDIT11 UDP relay: next engine DialContext failed: %v", err)
	}
	roundTripConn(t, conn2, []byte("second-engine-after-udp-relay-rejection"))
	_ = conn2.Close()
	t.Log("AUDIT11 UDP relay: second engine completed CONNECT + echo")
}
