//go:build windows

package test

// Native evidence for the UDP socket-factory callback contract. Opt in with
// CRONET_ROUND9_UDP_DIALER_EXPERIMENT=1.
//
// A raw Engine (not NaiveClient, which has its own UDP dialer) is pointed at the
// controlled DNS server through SetAsyncDNS/SetDNSServerOverride, and a custom
// cronet.UDPDialer supplies the socket for the DNS query. The dialer records every
// callback, returns a real connected Winsock UDP socket for the DNS server address,
// and reports the onClose notifications. This exercises: UDP callback invocation
// (address/port text), fd adoption by Windows TCPSocket, onClose on normal release,
// and onClose on a dial error (documented "including adoption failure and abandoned
// connects").

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	cronet "github.com/sagernet/cronet-go"
	"golang.org/x/sys/windows"
)

type round9UDPDialerState struct {
	mu         sync.Mutex
	calls      []string
	closed     atomic.Int64
	fail       atomic.Bool
	failCloses atomic.Int64
}

func (s *round9UDPDialerState) record(address string, port uint16) {
	s.mu.Lock()
	s.calls = append(s.calls, fmt.Sprintf("%s:%d", address, port))
	s.mu.Unlock()
}

func (s *round9UDPDialerState) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *round9UDPDialerState) dial(address string, port uint16) (int, string, uint16, func()) {
	s.record(address, port)
	if s.fail.Load() {
		return -104, "", 0, func() { s.failCloses.Add(1) }
	}
	if address != "127.0.0.1" {
		// The resolver's IPv6 reachability probe is a UDP connect to a global
		// IPv6 address. Fail it so this experiment only counts DNS sockets.
		return -109, "", 0, nil
	}
	socket, err := windows.WSASocket(windows.AF_INET, windows.SOCK_DGRAM, windows.IPPROTO_UDP,
		nil, 0, windows.WSA_FLAG_OVERLAPPED|windows.WSA_FLAG_NO_HANDLE_INHERIT)
	if err != nil {
		return -104, "", 0, nil
	}
	sockaddr := &windows.SockaddrInet4{Port: int(port)}
	copy(sockaddr.Addr[:], net.ParseIP(address).To4())
	if err = windows.Connect(socket, sockaddr); err != nil {
		_ = windows.Closesocket(socket)
		return -104, "", 0, nil
	}
	localAddress := ""
	var localPort uint16
	if name, nameErr := windows.Getsockname(socket); nameErr == nil {
		if inet4, ok := name.(*windows.SockaddrInet4); ok {
			localAddress = net.IP(inet4.Addr[:]).String()
			localPort = uint16(inet4.Port)
		}
	}
	return int(socket), localAddress, localPort, func() { s.closed.Add(1) }
}

func TestRound9NativeUDPDialerExperiment(t *testing.T) {
	if os.Getenv("CRONET_ROUND9_UDP_DIALER_EXPERIMENT") != "1" {
		t.Skip("opt in with CRONET_ROUND9_UDP_DIALER_EXPERIMENT=1")
	}
	httpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer httpListener.Close()
	httpServer := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Connection", "close")
		_, _ = writer.Write([]byte("ok"))
	})}
	go httpServer.Serve(httpListener)
	defer httpServer.Close()
	httpPort := httpListener.Addr().(*net.TCPAddr).Port

	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Close()
	dnsPort := uint16(packet.LocalAddr().(*net.UDPAddr).Port)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, addr, readErr := packet.ReadFrom(buffer)
			if readErr != nil {
				return
			}
			var query mDNS.Msg
			if unpackErr := query.Unpack(buffer[:n]); unpackErr != nil {
				continue
			}
			response := new(mDNS.Msg)
			response.SetReply(&query)
			if len(query.Question) > 0 && query.Question[0].Name == "udp-dialer.test." && query.Question[0].Qtype == mDNS.TypeA {
				rr, _ := mDNS.NewRR("udp-dialer.test. 60 IN A 127.0.0.1")
				response.Answer = append(response.Answer, rr)
			}
			packed, packErr := response.Pack()
			if packErr != nil {
				continue
			}
			_, _ = packet.WriteTo(packed, addr)
		}
	}()

	createEngine := func(state *round9UDPDialerState) cronet.Engine {
		params := cronet.NewEngineParams()
		params.SetAsyncDNS(true)
		if setErr := params.SetDNSServerOverride([]string{fmt.Sprintf("127.0.0.1:%d", dnsPort)}); setErr != nil {
			params.Destroy()
			t.Fatal(setErr)
		}
		params.SetUseDnsHttpsSvcb(false)
		engine := cronet.NewEngine()
		engine.SetUDPDialer(state.dial)
		result := engine.StartWithParams(params)
		params.Destroy()
		if result != cronet.ResultSuccess {
			t.Fatalf("start engine: %v", result)
		}
		return engine
	}
	request := func(engine cronet.Engine, host string) (int, string, error) {
		rt := &cronet.RoundTripper{Engine: engine}
		req, requestErr := http.NewRequest("GET", fmt.Sprintf("http://%s:%d/", host, httpPort), nil)
		if requestErr != nil {
			return 0, "", requestErr
		}
		response, roundTripErr := rt.RoundTrip(req)
		if roundTripErr != nil {
			return 0, "", roundTripErr
		}
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		return response.StatusCode, string(body), readErr
	}

	state := &round9UDPDialerState{}
	engine := createEngine(state)
	status, body, requestErr := request(engine, "udp-dialer.test")
	t.Logf("UDP_DIALER_GET status=%d body=%q err=%v calls=%v closed=%d", status, body, requestErr,
		state.snapshot(), state.closed.Load())
	if requestErr != nil || status != 200 || body != "ok" {
		t.Fatalf("request through the custom UDP dialer failed: %v", requestErr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for state.closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("UDP_DIALER_AFTER_GET calls=%v closed=%d", state.snapshot(), state.closed.Load())
	if state.closed.Load() == 0 {
		t.Fatalf("no onClose notification for the released DNS UDP socket")
	}
	engine.Shutdown()
	engine.Destroy()
	t.Logf("UDP_DIALER_AFTER_SHUTDOWN calls=%v closed=%d", state.snapshot(), state.closed.Load())

	// Error path: returning a negative net error together with an onClose closure
	// must still notify onClose. The documented contract says onClose covers
	// adoption failure and abandoned connects.
	failureState := &round9UDPDialerState{}
	failureState.fail.Store(true)
	engine2 := createEngine(failureState)
	_, _, requestErr = request(engine2, "udp-dialer.test")
	time.Sleep(200 * time.Millisecond)
	t.Logf("UDP_DIALER_ERROR_GET err=%v calls=%v failCloses=%d", requestErr,
		failureState.snapshot(), failureState.failCloses.Load())
	engine2.Shutdown()
	engine2.Destroy()
	if failureState.failCloses.Load() == 0 {
		t.Fatalf("onClose was not notified for a dialer returning an error")
	}
}
