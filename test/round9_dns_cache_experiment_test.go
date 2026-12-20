package test

// Native evidence for the DNS side of NaiveClient / EngineParams. Opt in with
// CRONET_ROUND9_DNS_CACHE_EXPERIMENT=1 so a normal `go test ./...` does not pay for it.
//
// The harness drives Chromium's built-in DNS client through the same public
// SetAsyncDNS / SetDNSServerOverride / SetHostResolverRules options the NaiveClient
// uses, against a controlled UDP DNS server. It then observes the resolver's query
// log directly (not a guess about native caching):
//   - repeated requests for a TTL-bearing name do not re-query (positive cache);
//   - a 1-second TTL answer is still cached after 1.5 seconds, matching the
//     native 60-second minimum TTL for legacy (A/AAAA) results;
//   - an NXDOMAIN answer is cached (negative cache: the second request sends
//     no new query);
//   - a later Engine has its own empty cache (per-Engine isolation);
//   - CloseAllConnections does not evict the host cache;
//   - SetHostResolverRules MAP resolves locally without a DNS query.

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	cronet "github.com/sagernet/cronet-go"
)

type round9DNSQuery struct {
	Name  string
	Qtype uint16
}

type round9DNSServer struct {
	address string
	mu      sync.Mutex
	queries []round9DNSQuery
}

func (s *round9DNSServer) snapshot() []round9DNSQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]round9DNSQuery(nil), s.queries...)
}

func (s *round9DNSServer) count(name string, qtype uint16) int {
	count := 0
	for _, query := range s.snapshot() {
		if query.Name == name && (qtype == 0 || query.Qtype == qtype) {
			count++
		}
	}
	return count
}

func (s *round9DNSServer) dump(t *testing.T, label string) {
	t.Helper()
	t.Logf("DNS_QUERIES[%s]=%v", label, s.snapshot())
}

func startRound9DNSServer(t *testing.T) *round9DNSServer {
	t.Helper()
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { packet.Close() })
	server := &round9DNSServer{address: packet.LocalAddr().String()}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, addr, readErr := packet.ReadFrom(buffer)
			if readErr != nil {
				return
			}
			var query mDNS.Msg
			if err := query.Unpack(buffer[:n]); err != nil {
				continue
			}
			if len(query.Question) == 0 {
				continue
			}
			question := query.Question[0]
			server.mu.Lock()
			server.queries = append(server.queries, round9DNSQuery{Name: question.Name, Qtype: question.Qtype})
			server.mu.Unlock()
			response := new(mDNS.Msg)
			response.SetReply(&query)
			switch question.Name {
			case "cache.test.":
				if question.Qtype == mDNS.TypeA {
					rr, _ := mDNS.NewRR("cache.test. 60 IN A 127.0.0.1")
					response.Answer = append(response.Answer, rr)
				}
			case "short.test.":
				if question.Qtype == mDNS.TypeA {
					rr, _ := mDNS.NewRR("short.test. 1 IN A 127.0.0.1")
					response.Answer = append(response.Answer, rr)
				}
			case "nx.test.":
				response.Rcode = mDNS.RcodeNameError
				soa, _ := mDNS.NewRR("nx.test. 60 IN SOA ns.nx.test. hostmaster.nx.test. 1 3600 600 86400 60")
				response.Ns = append(response.Ns, soa)
			case "mapped.test.":
				rr, _ := mDNS.NewRR("mapped.test. 60 IN A 192.0.2.99")
				response.Answer = append(response.Answer, rr)
			}
			packed, packErr := response.Pack()
			if packErr != nil {
				continue
			}
			_, _ = packet.WriteTo(packed, addr)
		}
	}()
	return server
}

func TestRound9NativeDNSCacheExperiment(t *testing.T) {
	if os.Getenv("CRONET_ROUND9_DNS_CACHE_EXPERIMENT") != "1" {
		t.Skip("opt in with CRONET_ROUND9_DNS_CACHE_EXPERIMENT=1")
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

	dns := startRound9DNSServer(t)
	t.Logf("DNS_SERVER=%s HTTP_PORT=%d", dns.address, httpPort)

	createEngine := func(rules string, httpsSvcb bool) cronet.Engine {
		params := cronet.NewEngineParams()
		params.SetAsyncDNS(true)
		if setErr := params.SetDNSServerOverride([]string{dns.address}); setErr != nil {
			params.Destroy()
			t.Fatal(setErr)
		}
		params.SetUseDnsHttpsSvcb(httpsSvcb)
		if rules != "" {
			if setErr := params.SetHostResolverRules(rules); setErr != nil {
				params.Destroy()
				t.Fatal(setErr)
			}
		}
		engine := cronet.NewEngine()
		result := engine.StartWithParams(params)
		params.Destroy()
		if result != cronet.ResultSuccess {
			t.Fatalf("start engine: %v", result)
		}
		return engine
	}
	get := func(rt *cronet.RoundTripper, host string) (int, string, error) {
		request, requestErr := http.NewRequest("GET", fmt.Sprintf("http://%s:%d/", host, httpPort), nil)
		if requestErr != nil {
			return 0, "", requestErr
		}
		response, roundTripErr := rt.RoundTrip(request)
		if roundTripErr != nil {
			return 0, "", roundTripErr
		}
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		return response.StatusCode, string(body), readErr
	}

	engine1 := createEngine("", false)
	rt1 := &cronet.RoundTripper{Engine: engine1}
	for index := 1; index <= 3; index++ {
		status, body, requestErr := get(rt1, "cache.test")
		t.Logf("CACHE_GET_%d status=%d body=%q err=%v A=%d", index, status, body, requestErr,
			dns.count("cache.test.", mDNS.TypeA))
		if requestErr != nil || status != 200 || body != "ok" {
			t.Fatalf("cache.test request %d failed: status=%d body=%q err=%v", index, status, body, requestErr)
		}
	}
	afterWarm := dns.count("cache.test.", 0)
	t.Logf("CACHE_WARM_TOTAL_QUERIES=%d", afterWarm)
	engine1.CloseAllConnections()
	status, body, requestErr := get(rt1, "cache.test")
	t.Logf("AFTER_CLOSE_ALL status=%d body=%q err=%v changed=%d", status, body, requestErr,
		dns.count("cache.test.", 0)-afterWarm)
	if requestErr != nil || status != 200 || body != "ok" {
		t.Fatalf("after CloseAllConnections request failed: %v", requestErr)
	}

	for index := 1; index <= 2; index++ {
		status, body, requestErr = get(rt1, "short.test")
		t.Logf("SHORT_GET_%d status=%d body=%q err=%v A=%d", index, status, body, requestErr,
			dns.count("short.test.", mDNS.TypeA))
		if requestErr != nil || status != 200 || body != "ok" {
			t.Fatalf("short.test request %d failed: %v", index, requestErr)
		}
	}
	shortBefore := dns.count("short.test.", mDNS.TypeA)
	time.Sleep(1500 * time.Millisecond)
	status, body, requestErr = get(rt1, "short.test")
	t.Logf("SHORT_AFTER_1_5S status=%d body=%q err=%v before=%d after=%d (native floor is 60s, so no refresh expected)", status, body, requestErr,
		shortBefore, dns.count("short.test.", mDNS.TypeA))
	if requestErr != nil || status != 200 || body != "ok" {
		t.Fatalf("short.test after TTL failed: %v", requestErr)
	}
	if dns.count("short.test.", mDNS.TypeA) != shortBefore {
		t.Fatalf("the 1s TTL was honored, but native clamps legacy result TTL to 60s")
	}

	for index := 1; index <= 2; index++ {
		_, _, requestErr = get(rt1, "nx.test")
		t.Logf("NEGATIVE_GET_%d err=%v queries=%d", index, requestErr, dns.count("nx.test.", 0))
	}
	if dns.count("nx.test.", 0) != 2 {
		t.Fatalf("expected exactly one A + one AAAA query (negative result cached), got %d", dns.count("nx.test.", 0))
	}

	// A later Engine has a fresh standalone HostResolver/HostCache. It shares the
	// same DNS server, so any query it makes is visible and must be attributable
	// to the new engine rather than to the first engine's cache.
	beforeEngine2 := dns.count("cache.test.", 0)
	engine2 := createEngine("", false)
	rt2 := &cronet.RoundTripper{Engine: engine2}
	status, body, requestErr = get(rt2, "cache.test")
	t.Logf("ENGINE2_GET status=%d body=%q err=%v queries_delta=%d", status, body, requestErr,
		dns.count("cache.test.", 0)-beforeEngine2)
	if requestErr != nil || status != 200 || body != "ok" {
		t.Fatalf("engine2 request failed: %v", requestErr)
	}
	if dns.count("cache.test.", 0) == beforeEngine2 {
		t.Fatalf("a new Engine used the previous Engine's host cache; expected a fresh query")
	}
	engine2.Shutdown()
	engine2.Destroy()

	// Host resolver rules are applied before DNS: the MAP target must resolve to
	// the local HTTP server without any query to the UDP server.
	beforeRules := dns.count("mapped.test.", 0)
	engine3 := createEngine("MAP mapped.test 127.0.0.1", false)
	rt3 := &cronet.RoundTripper{Engine: engine3}
	status, body, requestErr = get(rt3, "mapped.test")
	t.Logf("RULES_GET status=%d body=%q err=%v queries_delta=%d", status, body, requestErr,
		dns.count("mapped.test.", 0)-beforeRules)
	if requestErr != nil || status != 200 || body != "ok" {
		t.Fatalf("mapped.test request failed: %v", requestErr)
	}
	if dns.count("mapped.test.", 0) != beforeRules {
		t.Fatalf("MAP mapped.test still sent a DNS query")
	}
	engine3.Shutdown()
	engine3.Destroy()

	// Note: an HTTP origin does not ask for type 65 even with
	// SetUseDnsHttpsSvcb(true); the type-65 / ECH evidence is in the HTTPS-origin
	// NaiveClient logs from lane-cronet-dns-flow (controlled netlog). This
	// experiment therefore keeps SetUseDnsHttpsSvcb(false) for its HTTP requests.

	engine1.Shutdown()
	engine1.Destroy()
	dns.dump(t, "final")
}
