package test

import (
	"context"
	"os"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// TestNaiveAuditRound10BlockingDialerCloseBounded is the Round10 acceptance
// test for the F2 native fix. With the Round9 DLL (E865) it fails because
// Close blocks while a custom dialer callback is blocked. With the fixed DLL,
// Close must return while the old dialer is still blocked, and a freshly
// created client/engine must still be able to perform a CONNECT + echo.
func TestNaiveAuditRound10BlockingDialerCloseBounded(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	srv := startPreambleH2Server(t, nil)
	dialer := &auditBlockingDialer{
		entered: make(chan struct{}, 64),
		exited:  make(chan struct{}, 64),
		release: make(chan struct{}),
	}
	client := srv.newClient(t, cronet.NaiveClientOptions{
		Dialer:              dialer,
		TestPreambleTimeout: 5 * time.Second,
	})

	dialResult := make(chan error, 1)
	go func() {
		_, err := client.DialContext(context.Background(), N.NetworkTCP,
			M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialResult <- err
	}()
	select {
	case <-dialer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("blocking dialer was never called")
	}

	closeResult := make(chan error, 1)
	start := time.Now()
	go func() { closeResult <- client.Close() }()
	select {
	case err := <-closeResult:
		t.Logf("AUDIT11 Close returned in %v while dialer still blocked (err=%v)", time.Since(start), err)
	case <-time.After(1500 * time.Millisecond):
		close(dialer.release)
		select {
		case <-closeResult:
		case <-time.After(5 * time.Second):
		}
		t.Fatalf("AUDIT11 Close stayed blocked with blocking custom dialer (Round9 F2 still present)")
	}

	// The old dialer is intentionally still blocked. A new engine must be able
	// to start and complete a real Naive CONNECT while the old worker remains.
	client2 := srv.newClient(t, cronet.NaiveClientOptions{})
	conn, err := client2.DialContext(context.Background(), N.NetworkTCP,
		M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		close(dialer.release)
		t.Fatalf("AUDIT11 next engine DialContext failed: %v", err)
	}
	roundTripConn(t, conn, []byte("after-bounded-close"))
	_ = conn.Close()
	t.Logf("AUDIT11 next engine usable while old dialer still blocked")

	// Release the old blocked dialer and let the detached worker finish.
	close(dialer.release)
	select {
	case <-dialer.exited:
		t.Log("AUDIT11 old dialer callback exited after release")
	case <-time.After(5 * time.Second):
		t.Log("AUDIT11 old dialer callback did not exit after release")
	}
	select {
	case err := <-dialResult:
		t.Logf("AUDIT11 old delayed dial result err=%v", err)
	case <-time.After(3 * time.Second):
		t.Log("AUDIT11 old dial call did not return after release")
	}
}
