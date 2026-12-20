//go:build !race

// These tests call native APIs whose uintptr-backed handles are flagged by Go's
// checkptr instrumentation under -race in the purego build. They are covered by
// the normal CGO and purego test runs; use
// -gcflags=all=-d=checkptr=0 when running them with the race detector.

package cronet

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// Keep these compile-time checks in both build modes: these methods used to
// exist only in the CGO or the purego binding.
var (
	_ interface {
		SetURL(string)
		AddURLChain(string)
		ClearURLChain()
		SetStatusCode(int32)
		SetStatusText(string)
		AddHeader(HTTPHeader)
		ClearHeaders()
		SetCached(bool)
		SetNegotiatedProtocol(string)
		SetProxyServer(string)
		SetReceivedByteCount(int64)
	} = URLResponseInfo{}
	_ interface {
		SetMetrics(Metrics)
		AddAnnotation(unsafe.Pointer)
		ClearAnnotations()
		SetFinishedReason(URLRequestFinishedInfoFinishedReason)
	} = RequestFinishedInfo{}
	_ interface {
		AddPinnedSHA256(string)
		PinnedSHA256Size() int
		PinnedSHA256At(int) string
		ClearPinnedSHA256()
		AddPinSHA256(string)
		PinSHA256Size() int
		PinSHA256At(int) string
	} = PublicKeyPins{}
	_ interface{ Destroy() } = UploadDataSink{}
)

func requireCoreNative(t *testing.T) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Skipf("cronet native library unavailable: %v", recovered)
		}
	}()
	params := NewEngineParams()
	params.Destroy()
}

func TestCoreEngineParamsDefaults(t *testing.T) {
	requireCoreNative(t)
	params := NewEngineParams()
	defer params.Destroy()

	if !params.EnableCheckResult() {
		t.Fatal("EnableCheckResult default is false, want native default true")
	}
	if !params.EnableQuic() || !params.EnableHTTP2() || !params.EnableBrotli() {
		t.Fatal("protocol defaults do not match native defaults (quic/http2/brotli true)")
	}
	if !params.EnablePublicKeyPinningBypassForLocalTrustAnchors() {
		t.Fatal("public key pinning local-anchor bypass default is false")
	}
	if params.HTTPCacheMode() != HTTPCacheModeDisabled {
		t.Fatalf("HTTPCacheMode default = %d, want disabled", params.HTTPCacheMode())
	}
	if params.HTTPCacheMaxSize() != 0 {
		t.Fatalf("HTTPCacheMaxSize default = %d, want 0", params.HTTPCacheMaxSize())
	}
	if params.UserAgent() != "" || params.AcceptLanguage() != "" || params.StoragePath() != "" || params.ExperimentalOptions() != "" {
		t.Fatal("EngineParams string defaults are not empty")
	}
	if !math.IsNaN(params.NetworkThreadPriority()) {
		t.Fatalf("NetworkThreadPriority default = %v, want NaN", params.NetworkThreadPriority())
	}
	if params.QuicHintSize() != 0 || params.PublicKeyPinsSize() != 0 {
		t.Fatal("EngineParams list defaults are not empty")
	}
}

func TestCoreEngineParamsRoundTrip(t *testing.T) {
	requireCoreNative(t)
	params := NewEngineParams()
	defer params.Destroy()

	params.SetUserAgent("agent/1 生命")
	params.SetAcceptLanguage("zh-CN,en;q=0.8")
	params.SetStoragePath(`C:\cache dir\缓存`)
	if params.UserAgent() != "agent/1 生命" || params.AcceptLanguage() != "zh-CN,en;q=0.8" || params.StoragePath() != `C:\cache dir\缓存` {
		t.Fatal("string EngineParams do not round-trip through native")
	}
	params.SetUserAgent("")
	if params.UserAgent() != "" {
		t.Fatalf("empty user agent did not reset: %q", params.UserAgent())
	}

	for _, value := range []bool{false, true} {
		params.SetEnableCheckResult(value)
		params.SetEnableQuic(value)
		params.SetEnableHTTP2(value)
		params.SetEnableBrotli(value)
		params.SetEnablePublicKeyPinningBypassForLocalTrustAnchors(value)
		if params.EnableCheckResult() != value || params.EnableQuic() != value || params.EnableHTTP2() != value || params.EnableBrotli() != value || params.EnablePublicKeyPinningBypassForLocalTrustAnchors() != value {
			t.Fatalf("boolean EngineParams did not round-trip value %v", value)
		}
	}

	for _, mode := range []EngineParamsHTTPCacheMode{HTTPCacheModeDisabled, HTTPCacheModeInMemory, HTTPCacheModeDiskNoHTTP, HTTPCacheModeDisk} {
		params.SetHTTPCacheMode(mode)
		if params.HTTPCacheMode() != mode {
			t.Fatalf("HTTPCacheMode %d did not round-trip: %d", mode, params.HTTPCacheMode())
		}
	}
	params.SetHTTPCacheMaxSize(math.MaxInt64)
	if params.HTTPCacheMaxSize() != math.MaxInt64 {
		t.Fatalf("HTTPCacheMaxSize did not round-trip: %d", params.HTTPCacheMaxSize())
	}
	params.SetHTTPCacheMaxSize(-1)
	if params.HTTPCacheMaxSize() != -1 {
		t.Fatalf("negative HTTPCacheMaxSize did not round-trip: %d", params.HTTPCacheMaxSize())
	}

	params.SetNetworkThreadPriority(3.5)
	if params.NetworkThreadPriority() != 3.5 {
		t.Fatalf("NetworkThreadPriority did not round-trip: %v", params.NetworkThreadPriority())
	}
	params.SetNetworkThreadPriority(math.NaN())
	if !math.IsNaN(params.NetworkThreadPriority()) {
		t.Fatalf("NaN NetworkThreadPriority did not round-trip: %v", params.NetworkThreadPriority())
	}

	hint := NewQuicHint()
	hint.SetHost("quic.example")
	hint.SetPort(math.MaxInt32)
	hint.SetAlternatePort(math.MinInt32)
	params.AddQuicHint(hint)
	hint.Destroy()
	if params.QuicHintSize() != 1 {
		t.Fatalf("QuicHintSize = %d, want 1", params.QuicHintSize())
	}
	gotHint := params.QuicHintAt(0)
	if gotHint.Host() != "quic.example" || gotHint.Port() != math.MaxInt32 || gotHint.AlternatePort() != math.MinInt32 {
		t.Fatal("QuicHint values did not round-trip through EngineParams")
	}
	params.ClearQuicHints()
	if params.QuicHintSize() != 0 {
		t.Fatal("ClearQuicHints did not clear the list")
	}

	pins := NewPublicKeyPins()
	pins.SetHost("pins.example")
	pins.SetIncludeSubdomains(true)
	pins.SetExpirationDate(1234567890123)
	pins.AddPinSHA256("sha256/one")
	pins.AddPinnedSHA256("sha256/two")
	if pins.PinSHA256Size() != 2 || pins.PinnedSHA256Size() != 2 {
		t.Fatal("pin aliases disagree on size")
	}
	if pins.PinSHA256At(0) != "sha256/one" || pins.PinSHA256At(1) != "sha256/two" ||
		pins.PinnedSHA256At(0) != "sha256/one" || pins.PinnedSHA256At(1) != "sha256/two" {
		t.Fatal("pin methods disagree on values")
	}
	pins.ClearPinnedSHA256()
	if pins.PinSHA256Size() != 0 {
		t.Fatal("ClearPinnedSHA256 did not clear pins")
	}
	pins.AddPinnedSHA256("sha256/three")
	params.AddPublicKeyPins(pins)
	pins.Destroy()
	if params.PublicKeyPinsSize() != 1 {
		t.Fatalf("PublicKeyPinsSize = %d, want 1", params.PublicKeyPinsSize())
	}
	gotPins := params.PublicKeyPinsAt(0)
	if gotPins.Host() != "pins.example" || !gotPins.IncludeSubdomains() || gotPins.ExpirationDate() != 1234567890123 ||
		gotPins.PinnedSHA256Size() != 1 || gotPins.PinnedSHA256At(0) != "sha256/three" {
		t.Fatal("PublicKeyPins did not round-trip through EngineParams")
	}
	params.ClearPublicKeyPins()
	if params.PublicKeyPinsSize() != 0 {
		t.Fatal("ClearPublicKeyPins did not clear the list")
	}

	options := `{"alpha":{"beta":1},"text":"keep"}`
	params.SetExperimentalOptions(options)
	if params.ExperimentalOptions() != options {
		t.Fatalf("ExperimentalOptions did not round-trip: %q", params.ExperimentalOptions())
	}
}

func TestCoreEngineParamsLongStringRoundTrip(t *testing.T) {
	requireCoreNative(t)
	params := NewEngineParams()
	defer params.Destroy()
	want := strings.Repeat("0123456789abcdef", 5000) // 80 KiB
	params.SetExperimentalOptions(want)
	got := params.ExperimentalOptions()
	if len(got) != len(want) {
		t.Fatalf("ExperimentalOptions length = %d, want %d", len(got), len(want))
	}
	if got != want {
		t.Fatal("ExperimentalOptions content was truncated or altered")
	}
}

func TestCoreExperimentalOptionAfterJSONNull(t *testing.T) {
	requireCoreNative(t)
	params := NewEngineParams()
	defer params.Destroy()
	params.SetExperimentalOptions("null")
	if err := params.SetExperimentalOption("AsyncDNS", true); err != nil {
		t.Fatalf("SetExperimentalOption after JSON null: %v", err)
	}
	if got := params.ExperimentalOptions(); !strings.Contains(got, `"AsyncDNS"`) {
		t.Fatalf("AsyncDNS was not stored: %s", got)
	}
	if err := params.SetExperimentalOption("AsyncDNS", nil); err != nil {
		t.Fatalf("deleting AsyncDNS: %v", err)
	}
	if got := params.ExperimentalOptions(); strings.Contains(got, `"AsyncDNS"`) {
		t.Fatalf("AsyncDNS was not deleted: %s", got)
	}
}

func TestCoreNaivePreambleTimeoutValidation(t *testing.T) {
	tooLarge := time.Duration(math.MaxInt32+1) * time.Millisecond
	for _, testCase := range []struct {
		name       string
		tunnel     time.Duration
		preamble   time.Duration
		invalidFor string
	}{
		{"tunnel above int32 milliseconds", tooLarge, 0, "tunnel_timeout_ms"},
		{"preamble above int32 milliseconds", 0, tooLarge, "preamble_timeout_ms"},
		{"tunnel below millisecond resolution", time.Microsecond, 0, "tunnel_timeout_ms"},
		{"preamble below millisecond resolution", 0, time.Microsecond, "preamble_timeout_ms"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// Validation runs before any native read/write, so the zero value
			// is sufficient here and this test also runs without the DLL.
			err := (EngineParams{}).SetNaivePreambleOptions(true, testCase.tunnel, testCase.preamble)
			if err == nil {
				t.Fatalf("SetNaivePreambleOptions accepted a value native FindInt ignores (%s)", testCase.invalidFor)
			}
			if !strings.Contains(err.Error(), testCase.invalidFor) {
				t.Fatalf("error %q does not name %s", err, testCase.invalidFor)
			}
		})
	}
}

func TestCoreNaivePreambleTimeoutRoundTrip(t *testing.T) {
	requireCoreNative(t)
	params := NewEngineParams()
	defer params.Destroy()
	if err := params.SetNaivePreambleOptions(true, time.Duration(math.MaxInt32)*time.Millisecond, 150*time.Millisecond); err != nil {
		t.Fatalf("valid boundary timeout rejected: %v", err)
	}
	var options map[string]map[string]any
	if err := json.Unmarshal([]byte(params.ExperimentalOptions()), &options); err != nil {
		t.Fatalf("ExperimentalOptions is not JSON: %v", err)
	}
	preamble := options["NaivePreamble"]
	if preamble["enable"] != true || preamble["tunnel_timeout_ms"] != float64(math.MaxInt32) || preamble["preamble_timeout_ms"] != float64(150) {
		t.Fatalf("unexpected NaivePreamble options: %#v", preamble)
	}
	if err := params.SetNaivePreambleOptions(false, time.Second, time.Second); err != nil {
		t.Fatalf("disabling NaivePreamble: %v", err)
	}
	if strings.Contains(params.ExperimentalOptions(), `"NaivePreamble"`) {
		t.Fatalf("NaivePreamble was not removed: %s", params.ExperimentalOptions())
	}
}

func TestCoreFinishedInfoListenerDestroyReleasesOnce(t *testing.T) {
	requireCoreNative(t)
	listener := NewURLRequestFinishedInfoListener(func(listener URLRequestFinishedInfoListener, requestInfo RequestFinishedInfo, responseInfo URLResponseInfo, error Error) {
	})
	listener.Destroy()
	// Allocate another native listener after the first destroy so a double
	// release cannot stay hidden until process exit.
	other := NewURLRequestFinishedInfoListener(func(listener URLRequestFinishedInfoListener, requestInfo RequestFinishedInfo, responseInfo URLResponseInfo, error Error) {
	})
	other.Destroy()
}

func TestCoreBufferInitWithEmptyData(t *testing.T) {
	requireCoreNative(t)
	buffer := NewBuffer()
	defer buffer.Destroy()
	buffer.InitWithDataAndCallback(nil, BufferCallback{})
	if size := buffer.Size(); size != 0 {
		t.Fatalf("zero-length buffer size = %d, want 0", size)
	}
	buffer.InitWithDataAndCallback([]byte{}, BufferCallback{})
	if size := buffer.Size(); size != 0 {
		t.Fatalf("empty slice buffer size = %d, want 0", size)
	}
}

func TestCoreURLResponseInfoMutators(t *testing.T) {
	requireCoreNative(t)
	info := NewURLResponseInfo()
	defer info.Destroy()
	info.SetURL("https://final.example/path")
	info.AddURLChain("https://first.example/")
	info.AddURLChain("https://final.example/path")
	info.SetStatusCode(204)
	info.SetStatusText("No Content")
	info.SetCached(true)
	info.SetNegotiatedProtocol("h2")
	info.SetProxyServer("proxy.example:8080")
	info.SetReceivedByteCount(12345)
	header := NewHTTPHeader()
	header.SetName("x-audit")
	header.SetValue("present")
	info.AddHeader(header)
	header.Destroy()

	if info.URL() != "https://final.example/path" || info.URLChainSize() != 2 ||
		info.URLChainAt(0) != "https://first.example/" || info.URLChainAt(1) != "https://final.example/path" ||
		info.StatusCode() != 204 || info.StatusText() != "No Content" || !info.Cached() ||
		info.NegotiatedProtocol() != "h2" || info.ProxyServer() != "proxy.example:8080" ||
		info.ReceivedByteCount() != 12345 || info.HeaderSize() != 1 {
		t.Fatal("URLResponseInfo setters did not round-trip through native")
	}
	gotHeader := info.HeaderAt(0)
	if gotHeader.Name() != "x-audit" || gotHeader.Value() != "present" {
		t.Fatal("URLResponseInfo.AddHeader did not copy the supplied header")
	}
	info.ClearURLChain()
	info.ClearHeaders()
	if info.URLChainSize() != 0 || info.HeaderSize() != 0 {
		t.Fatal("URLResponseInfo clear methods did not clear lists")
	}
}

func TestCoreRequestFinishedInfoMutators(t *testing.T) {
	requireCoreNative(t)
	info := NewURLRequestFinishedInfo()
	defer info.Destroy()

	metrics := NewMetrics()
	metrics.SetSentByteCount(111)
	metrics.SetReceivedByteCount(222)
	metrics.SetSocketReused(true)
	info.SetMetrics(metrics)
	metrics.Destroy()
	gotMetrics := info.Metrics()
	if gotMetrics.SentByteCount() != 111 || gotMetrics.ReceivedByteCount() != 222 || !gotMetrics.SocketReused() {
		t.Fatal("RequestFinishedInfo.SetMetrics did not round-trip through native")
	}
	info.SetFinishedReason(URLRequestFinishedInfoFinishedReasonFailed)
	if info.FinishedReason() != URLRequestFinishedInfoFinishedReasonFailed {
		t.Fatal("RequestFinishedInfo.SetFinishedReason did not round-trip")
	}
	annotation := 42
	info.AddAnnotation(unsafe.Pointer(&annotation))
	if info.AnnotationSize() != 1 || info.AnnotationAt(0) != unsafe.Pointer(&annotation) {
		t.Fatal("RequestFinishedInfo.AddAnnotation did not round-trip")
	}
	info.ClearAnnotations()
	if info.AnnotationSize() != 0 {
		t.Fatal("RequestFinishedInfo.ClearAnnotations did not clear")
	}
}

func TestCoreEngineDialerMapsArePerEngine(t *testing.T) {
	requireCoreNative(t)
	first := NewEngine()
	second := NewEngine()
	defer first.Destroy()

	dialer := func(address string, port uint16) int { return -104 }
	udpDialer := func(address string, port uint16) (int, string, uint16, func()) {
		return -104, "", 0, nil
	}
	first.SetDialer(dialer)
	second.SetDialer(dialer)
	first.SetUDPDialer(udpDialer)
	second.SetUDPDialer(udpDialer)

	firstToken, firstTokenPresent := registeredDialerToken(first.ptr)
	secondToken, secondTokenPresent := registeredDialerToken(second.ptr)
	if !firstTokenPresent || !secondTokenPresent || firstToken == 0 || secondToken == 0 {
		t.Fatal("dialer setter did not register a generation token for each Engine")
	}
	if firstToken == secondToken {
		t.Fatalf("two Engines share one dialer generation token: %#x", firstToken)
	}
	dialerAccess.RLock()
	_, firstDialerPresent := dialerMap[firstToken]
	_, secondDialerPresent := dialerMap[secondToken]
	dialerAccess.RUnlock()
	udpDialerAccess.RLock()
	_, firstUDPPresent := udpDialerMap[firstToken]
	_, secondUDPPresent := udpDialerMap[secondToken]
	udpDialerAccess.RUnlock()
	if !firstDialerPresent || !secondDialerPresent || !firstUDPPresent || !secondUDPPresent {
		t.Fatal("dialer registrations for two engines were not stored independently")
	}

	second.Destroy()
	dialerAccess.RLock()
	_, firstDialerPresent = dialerMap[firstToken]
	_, secondDialerPresent = dialerMap[secondToken]
	dialerAccess.RUnlock()
	udpDialerAccess.RLock()
	_, firstUDPPresent = udpDialerMap[firstToken]
	_, secondUDPPresent = udpDialerMap[secondToken]
	udpDialerAccess.RUnlock()
	if !firstDialerPresent || !firstUDPPresent {
		t.Fatal("destroying the second engine removed the first engine's dialers")
	}
	if secondDialerPresent || secondUDPPresent {
		t.Fatal("destroying the second engine did not remove its dialers")
	}
	if _, ok := registeredDialerToken(second.ptr); ok {
		t.Fatal("destroying the second engine left its generation token registered")
	}
	if token, ok := registeredDialerToken(first.ptr); !ok || token != firstToken {
		t.Fatalf("destroying the second engine changed the first engine's token: got (%#x,%v), want %#x", token, ok, firstToken)
	}
}
