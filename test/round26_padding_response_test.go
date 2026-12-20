package test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	M "github.com/sagernet/sing/common/metadata"

	"github.com/stretchr/testify/require"
)

// Round26 protocol audit: the Naive padding protocol is opt-in in BOTH
// directions. The client decides from the CONNECT RESPONSE whether the server
// supports it (presence of Padding / padding-type-reply). A server that answers
// 200 without any Padding header is an ordinary HTTP/2 CONNECT proxy and the
// tunnel payload must then be raw bytes.
//
// The peer below is a real TLS HTTP/2 CONNECT server: it sends the response
// headers and then a small raw, server-speaks-first greeting. The assertion
// starts after a successful Handshake(), so only the post-response framing is
// tested.
func startRound26PlainHTTP2ConnectPeer(t *testing.T) (uint16, string, *atomic.Bool) {
	t.Helper()
	caPem, certPem, keyPem := generateCertificate(t, "example.org")
	caContent, err := os.ReadFile(caPem)
	require.NoError(t, err)
	certificate, err := tls.LoadX509KeyPair(certPem, keyPem)
	require.NoError(t, err)

	var sawPadding atomic.Bool
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodConnect {
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if request.Header.Get("Padding") != "" {
			sawPadding.Store(true)
		}
		// Deliberately NO Padding response header and no padding-type-reply:
		// this is a plain HTTP/2 CONNECT proxy that does not know the padding
		// protocol. The reference client negotiates kNone from this response.
		writer.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(writer)
		_ = controller.Flush()
		// A server-speaks-first protocol payload, in the clear.
		_, _ = writer.Write([]byte("WELCOME\n"))
		_ = controller.Flush()
		// Keep the stream open until the client goes away.
		_, _ = io.Copy(io.Discard, request.Body)
	})
	server := &http.Server{Handler: handler}
	tlsListener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"h2"},
	})
	require.NoError(t, err)
	go func() { _ = server.Serve(tlsListener) }()
	t.Cleanup(func() { _ = server.Close() })
	return uint16(tlsListener.Addr().(*net.TCPAddr).Port), string(caContent), &sawPadding
}

func TestRound26PlainH2ProxyResponseDisablesClientPadding(t *testing.T) {
	port, caContent, sawPadding := startRound26PlainHTTP2ConnectPeer(t)
	client, err := cronet.NewNaiveClient(cronet.NaiveClientOptions{
		Context:                 context.Background(),
		ServerAddress:           M.ParseSocksaddrHostPort("127.0.0.1", port),
		ServerName:              "example.org",
		Username:                "test",
		Password:                "test",
		TrustedRootCertificates: caContent,
		DNSResolver:             localhostDNSResolver(t),
	})
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { _ = client.Close() })

	conn, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("127.0.0.1", 17001))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.Handshake())
	require.True(t, sawPadding.Load(), "the client must still offer Padding in the legacy request header")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(4*time.Second)))
	greeting := make([]byte, len("WELCOME\n"))
	_, err = io.ReadFull(conn, greeting)
	require.NoError(t, err,
		"after a 200 response with no Padding header the client must stop padding: raw greeting timed out")
	require.Equal(t, "WELCOME\n", string(greeting))
}

// Positive control for the test above: when the 200 response DOES carry the
// Padding header, the client must keep using variant-1 framing. The peer below
// decodes/encodes the first eight frames in each direction exactly like the
// Naive server and echoes the payload.
func startRound26PaddedEchoPeer(t *testing.T) (uint16, string) {
	t.Helper()
	caPem, certPem, keyPem := generateCertificate(t, "example.org")
	caContent, err := os.ReadFile(caPem)
	require.NoError(t, err)
	certificate, err := tls.LoadX509KeyPair(certPem, keyPem)
	require.NoError(t, err)

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodConnect {
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writer.Header().Set("Padding", strings.Repeat("~", 30))
		writer.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(writer)
		if controller.Flush() != nil {
			return
		}
		reader := bufio.NewReader(request.Body)
		for range 8 {
			var header [3]byte
			if _, err := io.ReadFull(reader, header[:]); err != nil {
				return
			}
			dataSize := int(binary.BigEndian.Uint16(header[:2]))
			paddingSize := int(header[2])
			payload := make([]byte, dataSize)
			if _, err := io.ReadFull(reader, payload); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, reader, int64(paddingSize)); err != nil {
				return
			}
			frame := make([]byte, 0, 3+dataSize+paddingSize)
			frame = append(frame, header[:3]...)
			frame = append(frame, payload...)
			frame = append(frame, make([]byte, paddingSize)...)
			if _, err := writer.Write(frame); err != nil {
				return
			}
			if controller.Flush() != nil {
				return
			}
		}
		_, _ = io.Copy(writer, reader)
	})
	server := &http.Server{Handler: handler}
	tlsListener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"h2"},
	})
	require.NoError(t, err)
	go func() { _ = server.Serve(tlsListener) }()
	t.Cleanup(func() { _ = server.Close() })
	return uint16(tlsListener.Addr().(*net.TCPAddr).Port), string(caContent)
}

func TestRound26PaddingResponseKeepsClientPadding(t *testing.T) {
	port, caContent := startRound26PaddedEchoPeer(t)
	client, err := cronet.NewNaiveClient(cronet.NaiveClientOptions{
		Context:                 context.Background(),
		ServerAddress:           M.ParseSocksaddrHostPort("127.0.0.1", port),
		ServerName:              "example.org",
		Username:                "test",
		Password:                "test",
		TrustedRootCertificates: caContent,
		DNSResolver:             localhostDNSResolver(t),
	})
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { _ = client.Close() })

	conn, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("127.0.0.1", 17001))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.Handshake())

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(4*time.Second)))
	_, err = conn.Write([]byte("hello"))
	require.NoError(t, err)
	echo := make([]byte, len("hello"))
	_, err = io.ReadFull(conn, echo)
	require.NoError(t, err, "a server that answered with a Padding header must still get variant-1 framing")
	require.Equal(t, "hello", string(echo))
}
