package test

import (
	"context"
	"os"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	"github.com/sagernet/sing/common/logger"
)

// TestNaiveAuditRound10StartFailureKeepsDialerForRetry covers the start-state
// part of the dialer/idle lifecycle contract: StartWithParams validates public
// key pins after constructing the temporary config. A failed first attempt must
// not consume the registered dialer/idle callbacks; retrying the same Engine
// with valid params must still use the originally registered dialer.
func TestNaiveAuditRound10StartFailureKeepsDialerForRetry(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	engine := cronet.NewEngine()
	defer engine.Destroy() // replacement makes native Destroy idempotent after shutdown
	called := make(chan struct{}, 1)
	engine.SetDialer(func(address string, port uint16) int {
		select {
		case called <- struct{}{}:
		default:
		}
		return -104
	})

	badParams := cronet.NewEngineParams()
	badParams.SetEnableCheckResult(false)
	pins := cronet.NewPublicKeyPins()
	pins.SetHost("")
	badParams.AddPublicKeyPins(pins)
	firstResult := engine.StartWithParams(badParams)
	badParams.Destroy()
	pins.Destroy()
	if firstResult == cronet.ResultSuccess {
		t.Fatal("invalid public-key pin unexpectedly started engine")
	}
	t.Logf("AUDIT11 start-retry: first StartWithParams failed as intended result=%v", firstResult)

	goodParams := cronet.NewEngineParams()
	goodParams.SetEnableCheckResult(false)
	goodParams.SetEnableHTTP2(true)
	goodParams.SetEnableQuic(false)
	if err := goodParams.SetHostResolverRules("MAP example.org 127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if got := engine.StartWithParams(goodParams); got != cronet.ResultSuccess {
		t.Fatalf("retry StartWithParams failed: %v", got)
	}
	goodParams.Destroy()

	streamEngine := engine.StreamEngine()
	conn := streamEngine.CreateConn(context.Background(), logger.NOP(), true, false)
	_ = conn.Start("GET", "https://example.org/", map[string]string{"-force-quic": "false"}, 0, false)
	select {
	case <-called:
		t.Log("AUDIT11 start-retry: original custom dialer survived failed StartWithParams and retry")
	case <-time.After(6 * time.Second):
		t.Fatal("retried engine did not use the originally registered custom dialer")
	}
	_ = engine.Shutdown()
}
