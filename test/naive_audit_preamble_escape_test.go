package test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"
)

type auditPreambleServer struct {
	port uint16
	html string
}

func (s *auditPreambleServer) start(t *testing.T) []byte {
	t.Helper()
	caPath, certPath, keyPath := generateCertificate(t, "example.org")
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(rawLn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = io.Copy(io.Discard, r.Body)
			return
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(s.html))
			return
		}
		if r.URL.Path == "/x.js" {
			w.Header().Set("Content-Type", "application/javascript")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("console.log('asset');"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = rawLn.Close() })
	s.port = uint16(rawLn.Addr().(*net.TCPAddr).Port)
	return caPEM
}

func auditPreambleClient(t *testing.T, serverPort uint16, caPEM []byte) *cronet.NaiveClient {
	t.Helper()
	opts := cronet.NaiveClientOptions{
		ServerAddress:           M.ParseSocksaddrHostPort("127.0.0.1", serverPort),
		ServerName:              "example.org",
		Username:                "test",
		Password:                "test",
		TrustedRootCertificates: string(caPEM),
		DNSResolver:             localhostDNSResolver(t),
		TestPreambleTimeout:     800 * time.Millisecond,
	}
	client, err := cronet.NewNaiveClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestNaiveAuditPreambleDoubleSlashHostEscape checks whether the preamble link scanner
// stores a same-origin URL's path and then re-resolves that path as a URL, letting a
// path that begins with // select another host (SSRF / cross-origin request).
func TestNaiveAuditPreambleDoubleSlashHostEscape(t *testing.T) {
	if os.Getenv("CRONET_NAIVE_AUDIT_EXPERIMENT") != "1" {
		t.Skip("audit experiment")
	}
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
	// Bind the server first by using port 0 in the placeholder, then rewrite HTML with the
	// actual port before the client is started.
	caPEM := s.start(t)
	// s.port is now set; assign HTML. The link is same-origin at discovery time:
	// https://example.org:<s.port>//127.0.0.1:<targetPort>/x.js has host example.org and
	// path //127.0.0.1:<targetPort>/x.js. Start() re-resolves that path against the root.
	s.html = fmt.Sprintf(`<!doctype html><html><head><script src="//example.org:%d//127.0.0.1:%d/x.js"></script></head></html>`, s.port, targetPort)

	client := auditPreambleClient(t, s.port, caPEM)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = client.DialEarly(ctx, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Logf("AUDIT DialEarly err=%v", err)
	}

	select {
	case remote := <-accepted:
		t.Logf("AUDIT cross-origin connection reached target 127.0.0.1:%d from %s", targetPort, remote)
	case <-time.After(4 * time.Second):
		t.Logf("AUDIT no connection reached target 127.0.0.1:%d", targetPort)
	}
}

