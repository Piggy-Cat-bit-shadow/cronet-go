package cronet

import (
	"context"
	"net"
	"testing"

	mDNS "github.com/miekg/dns"
	"github.com/sagernet/sing/common/logger"
)

func newHTTPSResponse(request *mDNS.Msg, hints bool) *mDNS.Msg {
	response := new(mDNS.Msg)
	response.SetReply(request)
	answer := &mDNS.HTTPS{
		SVCB: mDNS.SVCB{
			Hdr: mDNS.RR_Header{
				Name:   request.Question[0].Name,
				Rrtype: mDNS.TypeHTTPS,
				Class:  mDNS.ClassINET,
				Ttl:    60,
			},
			Priority: 1,
			Target:   "example.org.",
			Value: []mDNS.SVCBKeyValue{
				&mDNS.SVCBAlpn{Alpn: []string{"h2"}},
			},
		},
	}
	if hints {
		answer.Value = append(answer.Value,
			&mDNS.SVCBIPv4Hint{Hint: []net.IP{net.ParseIP("192.0.2.7").To4()}},
			&mDNS.SVCBIPv6Hint{Hint: []net.IP{net.ParseIP("2001:db8::7")}},
		)
	}
	response.Answer = append(response.Answer, answer)
	return response
}

func TestRound9ECHInjection(t *testing.T) {
	echConfig := []byte{0x00, 0x01, 0x02, 0x03}
	for _, quicEnabled := range []bool{true, false} {
		forwarded := 0
		upstream := func(_ context.Context, request *mDNS.Msg) *mDNS.Msg {
			forwarded++
			return newHTTPSResponse(request, true)
		}
		wrapped := wrapDNSResolverWithECH(upstream, "example.org", "example.org",
			func() []byte { return echConfig }, quicEnabled, logger.NOP())
		query := new(mDNS.Msg)
		query.SetQuestion("_443._https.example.org.", mDNS.TypeHTTPS)
		response := wrapped(context.Background(), query)
		if response == nil {
			t.Fatal("nil response")
		}
		if forwarded != 0 {
			t.Fatalf("ECH config present: upstream called %d times", forwarded)
		}
		packed, err := response.Pack()
		if err != nil {
			t.Fatalf("pack: %v", err)
		}
		var decoded mDNS.Msg
		if err := decoded.Unpack(packed); err != nil {
			t.Fatalf("unpack: %v", err)
		}
		if len(decoded.Answer) != 1 {
			t.Fatalf("answers = %d", len(decoded.Answer))
		}
		https, ok := decoded.Answer[0].(*mDNS.HTTPS)
		if !ok {
			t.Fatalf("answer type %T", decoded.Answer[0])
		}
		var alpns []string
		var port uint16
		for _, kv := range https.Value {
			switch value := kv.(type) {
			case *mDNS.SVCBAlpn:
				alpns = value.Alpn
			case *mDNS.SVCBPort:
				port = value.Port
			}
		}
		wantALPN := "h2"
		if quicEnabled {
			wantALPN = "h3"
		}
		if len(alpns) != 1 || alpns[0] != wantALPN {
			t.Errorf("quic=%v alpn = %v, want %s", quicEnabled, alpns, wantALPN)
		}
		if port != 443 {
			t.Errorf("quic=%v port = %d, want 443", quicEnabled, port)
		}
	}
}

func TestRound9ECHRewriteAndHintFilter(t *testing.T) {
	var gotName string
	upstream := func(_ context.Context, request *mDNS.Msg) *mDNS.Msg {
		gotName = request.Question[0].Name
		response := newHTTPSResponse(request, true)
		https := response.Answer[0].(*mDNS.HTTPS)
		https.Hdr.Name = request.Question[0].Name
		https.Target = "ech.example.net."
		return response
	}
	wrapped := wrapDNSResolverWithECH(upstream, "example.org", "ech.example.net",
		func() []byte { return nil }, true, logger.NOP())
	query := new(mDNS.Msg)
	query.SetQuestion("_443._https.example.org.", mDNS.TypeHTTPS)
	response := wrapped(context.Background(), query)
	if gotName != "_443._https.ech.example.net." {
		t.Fatalf("redirected query name = %q", gotName)
	}
	if len(response.Answer) != 1 {
		t.Fatalf("answers = %d", len(response.Answer))
	}
	https, ok := response.Answer[0].(*mDNS.HTTPS)
	if !ok {
		t.Fatalf("answer type %T", response.Answer[0])
	}
	if https.Hdr.Name != "_443._https.example.org." {
		t.Errorf("rewritten owner = %q", https.Hdr.Name)
	}
	if https.Target != "example.org." {
		t.Errorf("rewritten target = %q", https.Target)
	}
	for _, kv := range https.Value {
		switch kv.(type) {
		case *mDNS.SVCBIPv4Hint, *mDNS.SVCBIPv6Hint:
			t.Errorf("hint not filtered: %T", kv)
		}
	}
	if len(response.Question) != 1 || response.Question[0].Name != "_443._https.example.org." {
		t.Errorf("question not restored: %v", response.Question)
	}
}
