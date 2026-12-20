package test

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
)

func auditPreambleEscapeRun(t *testing.T, linkTemplate string, wantConnection bool) {
	t.Helper()
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	targetPort := targetLn.Addr().(*net.TCPAddr).Port
	accepted := make(chan string, 4)
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			accepted <- c.RemoteAddr().String()
			_ = c.Close()
		}
	}()
	s := &auditPreambleServer{}
	caPEM := s.start(t)
	s.html = fmt.Sprintf(linkTemplate, s.port, targetPort)
	client := auditPreambleClient(t, s.port, caPEM)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = client.DialEarly(ctx, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Logf("AUDIT DialEarly err=%v", err)
	}
	connected := false
	select {
	case remote := <-accepted:
		connected = true
		t.Logf("AUDIT target 127.0.0.1:%d connection reached from %s", targetPort, remote)
	case <-time.After(1 * time.Second):
		t.Logf("AUDIT no connection reached target 127.0.0.1:%d", targetPort)
	}
	if connected != wantConnection {
		t.Fatalf("AUDIT want cross-origin connection=%v got %v", wantConnection, connected)
	}
}

func TestNaiveAuditPreambleNormalPathControl(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
	// Ordinary same-origin absolute paths stay on the preamble server.
	auditPreambleEscapeRun(t, `<!doctype html><html><head><script src="/x.js"></script></head></html>`, false)
}
