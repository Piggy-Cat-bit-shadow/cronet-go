package cronet

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

var _ N.Dialer = (*NaiveClient)(nil)

type QUICCongestionControl string

const (
	QUICCongestionControlDefault QUICCongestionControl = ""
	QUICCongestionControlBBR     QUICCongestionControl = "TBBR"
	QUICCongestionControlBBRv2   QUICCongestionControl = "B2ON"
	// QUICHE selects Cubic on the QBIC tag only when the quic_default_to_bbr
	// reloadable flag is set, and Chromium builds it with that flag false; CQBC
	// is the client-only tag QuicSentPacketManager honors unconditionally.
	QUICCongestionControlCubic QUICCongestionControl = "CQBC"
	QUICCongestionControlReno  QUICCongestionControl = "RENO"
)

type clientState uint32

const (
	clientStateCreated clientState = iota
	clientStateStarting
	clientStateRunning
	clientStateClosing
	clientStateClosed
)

// streamConnector is the part of StreamEngine used by dialEarly. Keeping it
// behind a small interface lets lifecycle tests exercise in-flight registration
// without loading a native engine.
type streamConnector interface {
	CreateConn(ctx context.Context, l logger.ContextLogger, readWaitHeaders bool, writeWaitHeaders bool) *BidirectionalConn
}

// Naive control headers.
//
// These are consumed by the Naive implementation rather than forwarded as
// ordinary request headers, and overriding them changes protocol behaviour:
//
//	Padding                 enables the padded framing on the SERVER side. An empty
//	                        value turns framing off at the server while this client
//	                        keeps framing, so every byte after CONNECT is
//	                        misinterpreted - a guaranteed stream corruption.
//	Proxy-Authorization     the credentials. Overriding it contradicts an explicit
//	                        username/password configuration and yields an
//	                        unexplained 407.
//	-connect-authority      the CONNECT target. Overriding it can make the tunnel
//	                        reach a host the user never configured, which is a
//	                        routing-integrity failure.
//	-force-quic              selects the QUIC path.
//	-network-isolation-key  the connection-pool isolation key. This one is written
//	                        AFTER the extraHeaders loop, so it was never
//	                        overridable, but it is listed for completeness so the
//	                        set stays honest as the implementation changes.
//
// HTTP header names are case-insensitive, so "Padding", "padding" and "PADDING"
// are the same header and must all collide. The dashes-prefixed entries are
// Cronet-internal pseudo-controls; they are matched case-insensitively too, which
// is strictly safer than matching them exactly.
var reservedNaiveHeaders = []string{
	"Padding",
	"Proxy-Authorization",
	"-connect-authority",
	"-force-quic",
	"-network-isolation-key",
}

// IsReservedNaiveHeader reports whether name collides with a Naive control header.
//
// The comparison is case-insensitive, because that is how HTTP treats header
// names: a case-sensitive check would let "padding" through and corrupt the
// stream.
func IsReservedNaiveHeader(name string) bool {
	for _, reserved := range reservedNaiveHeaders {
		if strings.EqualFold(name, reserved) {
			return true
		}
	}
	return false
}

// ValidateExtraHeaders rejects a user header set that would override a control
// header, so the misconfiguration surfaces as a configuration error instead of a
// stream corruption, an unexplained 407, or a tunnel to the wrong host.
func ValidateExtraHeaders(extraHeaders map[string]string) error {
	for key := range extraHeaders {
		if IsReservedNaiveHeader(key) {
			return E.New("extra_headers must not override the reserved Naive control header ", key)
		}
	}
	return nil
}

type NaiveClient struct {
	state                     atomic.Uint32
	ctx                       context.Context
	dialer                    N.Dialer
	logger                    logger.ContextLogger
	serverAddress             M.Socksaddr
	serverName                string
	serverURL                 string
	authorization             string
	concurrency               int
	extraHeaders              map[string]string
	receiveWindow             uint64
	trustedRootCertificates   string
	dnsResolver               DNSResolverFunc
	echEnabled                bool
	echConfigList             []byte
	echQueryServerName        string
	echMutex                  sync.RWMutex
	testForceUDPLoopback      bool
	testPreambleTunnelTimeout time.Duration
	testPreambleTimeout       time.Duration
	quicEnabled               bool
	quicCongestionControl     QUICCongestionControl
	quicSessionReceiveWindow  uint64
	counter                   atomic.Uint64
	started                   chan struct{}
	lifecycleDone             chan struct{}
	startedOnce               sync.Once
	lifecycleDoneOnce         sync.Once
	singleEngine              bool
	engines                   []Engine
	streamEngines             []streamConnector
	lifecycleMu               sync.RWMutex
	activeConnections         sync.WaitGroup
	proxyWaitGroup            sync.WaitGroup
	relayMu                   sync.Mutex
	proxyCancel               context.CancelFunc
	testHooks                 *naiveClientTestHooks
}

// naiveClientTestHooks are deterministic seams for the pure-Go lifecycle tests.
// Production leaves them nil. They are deliberately on the client, not package
// globals, so tests cannot accidentally perturb another client.
type naiveClientTestHooks struct {
	startEngine     func(tcpDialer Dialer, udpDialer UDPDialer, dnsServerAddress M.Socksaddr) (Engine, error)
	streamConnector streamConnector
	destroyEngine   func(Engine)
}

type NaiveClientOptions struct {
	Context                 context.Context
	ServerAddress           M.Socksaddr
	ServerName              string
	Username                string
	Password                string
	InsecureConcurrency     int
	ReceiveWindow           uint64
	ExtraHeaders            map[string]string
	TrustedRootCertificates string
	// DNSResolver is required. Chromium's custom DNS sockets always route back
	// through this callback (there is no bare/nil built-in fallback here); a
	// caller without one must supply a policy resolver or fix its integration
	// before constructing a NaiveClient.
	DNSResolver               DNSResolverFunc
	Logger                    logger.ContextLogger
	Dialer                    N.Dialer
	ECHEnabled                bool
	ECHConfigList             []byte
	ECHQueryServerName        string
	TestForceUDPLoopback      bool
	TestForceSingleEngine     bool
	TestPreambleTunnelTimeout time.Duration
	TestPreambleTimeout       time.Duration
	QUIC                      bool
	QUICCongestionControl     QUICCongestionControl
	QUICSessionReceiveWindow  uint64
}

func NewNaiveClient(config NaiveClientOptions) (*NaiveClient, error) {
	// Reject a reserved-header collision BEFORE anything else, so the
	// misconfiguration is reported as a configuration error and does not depend
	// on the native library being loadable.
	if err := ValidateExtraHeaders(config.ExtraHeaders); err != nil {
		return nil, err
	}
	if err := validateNaiveClientConfig(config); err != nil {
		return nil, err
	}
	err := checkLibrary()
	if err != nil {
		return nil, err
	}
	return newNaiveClientWithoutLibraryCheck(config)
}

// validateNaiveClientConfig contains the pure-Go constructor validation that
// must not depend on whether a native Cronet library is installed. In
// particular a nil DNSResolver is always "DNSResolver is required", never a
// library-load failure that varies by host.
func validateNaiveClientConfig(config NaiveClientOptions) error {
	if !config.ServerAddress.IsValid() {
		return E.New("invalid server address")
	}
	if config.DNSResolver == nil {
		return E.New("DNSResolver is required")
	}
	return nil
}

// newNaiveClientWithoutLibraryCheck builds the client without requiring the native
// library to be loadable.
//
// It exists so the lifecycle state machine - the CAS transitions in Start and Close,
// and the cleanup they promise - can be tested on any machine, including CI runners
// with no Cronet build. That logic is pure Go and its failure modes (a leaked
// goroutine, a Close that never completes, a second Close that panics) are exactly
// the ones that only show up under -race or in a long-running client, so it should
// not be reachable only through a test that needs native binaries.
//
// It is unexported and performs no I/O, so it cannot be used to skip the library
// check in production: NewNaiveClient always calls checkLibrary first.
func newNaiveClientWithoutLibraryCheck(config NaiveClientOptions) (*NaiveClient, error) {
	if err := validateNaiveClientConfig(config); err != nil {
		return nil, err
	}

	serverName := config.ServerName
	if serverName == "" {
		serverName = config.ServerAddress.AddrString()
	}

	serverURL := &url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(serverName, F.ToString(config.ServerAddress.Port)),
	}

	var authorization string
	if config.Username != "" {
		authorization = "Basic " + base64.StdEncoding.EncodeToString(
			[]byte(config.Username+":"+config.Password))
	}

	concurrency := config.InsecureConcurrency
	if concurrency < 1 {
		concurrency = 1
	}

	ctx := config.Context
	if ctx == nil {
		ctx = context.Background()
	}

	dialer := config.Dialer
	if dialer == nil {
		dialer = N.SystemDialer
	}

	l := config.Logger
	if l == nil {
		l = logger.NOP()
	}

	return &NaiveClient{
		ctx:                       ctx,
		dialer:                    dialer,
		logger:                    l,
		serverAddress:             config.ServerAddress,
		serverName:                serverName,
		serverURL:                 serverURL.String(),
		authorization:             authorization,
		extraHeaders:              config.ExtraHeaders,
		concurrency:               concurrency,
		trustedRootCertificates:   config.TrustedRootCertificates,
		dnsResolver:               config.DNSResolver,
		echEnabled:                config.ECHEnabled,
		echConfigList:             config.ECHConfigList,
		echQueryServerName:        config.ECHQueryServerName,
		testForceUDPLoopback:      config.TestForceUDPLoopback,
		testPreambleTunnelTimeout: config.TestPreambleTunnelTimeout,
		testPreambleTimeout:       config.TestPreambleTimeout,
		singleEngine:              config.TestForceSingleEngine || runtime.GOOS == "ios",
		quicEnabled:               config.QUIC,
		quicCongestionControl:     config.QUICCongestionControl,
		receiveWindow:             config.ReceiveWindow,
		quicSessionReceiveWindow:  config.QUICSessionReceiveWindow,
		started:                   make(chan struct{}),
		lifecycleDone:             make(chan struct{}),
	}, nil
}

func (c *NaiveClient) signalStarted() {
	c.startedOnce.Do(func() { close(c.started) })
}

func (c *NaiveClient) signalLifecycleDone() {
	c.lifecycleDoneOnce.Do(func() { close(c.lifecycleDone) })
}

func (c *NaiveClient) startEngineForStart(tcpDialer Dialer, udpDialer UDPDialer, dnsServerAddress M.Socksaddr) (Engine, error) {
	if c.testHooks != nil && c.testHooks.startEngine != nil {
		return c.testHooks.startEngine(tcpDialer, udpDialer, dnsServerAddress)
	}
	return c.startEngine(tcpDialer, udpDialer, dnsServerAddress)
}

func (c *NaiveClient) streamConnectorFor(engine Engine) streamConnector {
	if c.testHooks != nil && c.testHooks.streamConnector != nil {
		return c.testHooks.streamConnector
	}
	return engine.StreamEngine()
}

func (c *NaiveClient) destroyEngine(engine Engine) {
	if c.testHooks != nil && c.testHooks.destroyEngine != nil {
		c.testHooks.destroyEngine(engine)
		return
	}
	engine.Shutdown()
	engine.Destroy()
}

func (c *NaiveClient) Start() (err error) {
	if !c.state.CompareAndSwap(uint32(clientStateCreated), uint32(clientStateStarting)) {
		state := clientState(c.state.Load())
		switch state {
		case clientStateStarting:
			return errors.New("start already in progress")
		case clientStateRunning:
			return errors.New("already started")
		default:
			return net.ErrClosed
		}
	}

	var startError error
	var engines []Engine
	published := false

	// There is exactly one owner of cleanup. A successful publication returns
	// before cleanup; a failure, a panic, and a Close that took Starting away
	// all take this path. In the last case Start still owns the engines it
	// built and destroys them itself: Close never returns while they could
	// still be published as Running.
	defer func() {
		if recovered := recover(); recovered != nil {
			err = E.Cause(panicError(recovered), "start cronet engine")
		}
		if err == nil && published {
			return
		}
		if err == nil {
			err = net.ErrClosed
		}
		if c.proxyCancel != nil {
			c.proxyCancel()
		}
		for _, engine := range engines {
			c.destroyEngine(engine)
		}
		// Do not retain handles that are about to be destroyed, and do not let a
		// later Engine()/WithEngine observe a half-started client.
		c.engines = nil
		c.streamEngines = nil
		c.state.Store(uint32(clientStateClosed))
		c.signalStarted()
		c.signalLifecycleDone()
	}()

	proxyContext, proxyCancel := context.WithCancel(c.ctx)
	c.proxyCancel = proxyCancel

	dnsServerAddress := M.ParseSocksaddrHostPort("127.0.0.1", 53)
	serverNameAddress := M.ParseAddr(c.serverName)
	dnsResolver := wrapDNSResolverWithFakeServerAddress(c.dnsResolver, c.serverName)

	if c.echEnabled {
		echQueryServerName := c.echQueryServerName
		if echQueryServerName == "" {
			echQueryServerName = c.serverName
		}
		dnsResolver = wrapDNSResolverWithECH(dnsResolver, c.serverName, echQueryServerName, c.getECHConfigList, c.quicEnabled, c.logger)
	}

	tcpDialer := Dialer(func(address string, port uint16) int {
		if address == dnsServerAddress.AddrString() && port == dnsServerAddress.Port {
			fd, conn, err := createSocketPair()
			if err != nil {
				c.logger.ErrorContext(c.ctx, "socket pair failed: ", err)
				return NetErrorConnectionFailed.Code()
			}

			go func() {
				_ = serveDNSStreamConn(proxyContext, conn, dnsResolver)
			}()

			return fd
		}

		destination := c.dialDestination(address, port)

		c.logger.DebugContext(c.ctx, "open TCP connection to ", destination)
		conn, err := c.dialer.DialContext(proxyContext, N.NetworkTCP, destination)
		if err != nil {
			c.logger.ErrorContext(c.ctx, "open TCP connection to ", destination, ": ", err)
			return toNetError(err).Code()
		}

		if tcpConn, ok := N.CastReader[*net.TCPConn](conn); ok {
			fd, duplicateError := dupSocketFD(tcpConn)
			if duplicateError == nil {
				conn.Close()
				return fd
			}
		}

		if !c.beginProxyRelay() {
			conn.Close()
			return toNetError(net.ErrClosed).Code()
		}
		c.logger.DebugContext(c.ctx, "relaying TCP connection to ", destination)
		fd, pipeConn, err := createSocketPair()
		if err != nil {
			c.proxyWaitGroup.Done()
			c.logger.ErrorContext(c.ctx, "socket pair failed: ", err)
			conn.Close()
			return NetErrorConnectionFailed.Code()
		}

		go func() {
			defer c.proxyWaitGroup.Done()
			bufio.CopyConn(proxyContext, conn, pipeConn)
			conn.Close()
			pipeConn.Close()
		}()

		return fd
	})

	udpDialer := UDPDialer(func(address string, port uint16) (fd int, localAddress string, localPort uint16, onClose func()) {
		if address == dnsServerAddress.AddrString() && port == dnsServerAddress.Port {
			fd, conn, err := createPacketSocketPair(c.testForceUDPLoopback)
			if err != nil {
				c.logger.ErrorContext(c.ctx, "socket pair failed: ", err)
				return NetErrorConnectionFailed.Code(), "", 0, nil
			}
			localAddr := M.SocksaddrFromNet(conn.LocalAddr())
			if localAddr.IsValid() {
				localAddress = localAddr.AddrString()
				localPort = localAddr.Port
			}

			dnsContext, dnsCancel := context.WithCancel(proxyContext)
			go func() {
				defer dnsCancel()
				_ = serveDNSPacketConn(dnsContext, conn, dnsResolver)
			}()

			return fd, localAddress, localPort, dnsCancel
		}

		destination := M.ParseSocksaddrHostPort(address, port)
		isFakeServerAddress := slices.Contains(fakeServerAddresses, destination.Addr)
		// Chromium skips AAAA queries unless a UDP connect to
		// [2001:4860:4860::8888]:443 through the custom dialer succeeds; with no
		// local address reported, the socket reports the peer address as local,
		// which passes the reachability check.
		if !c.quicEnabled || !isFakeServerAddress && destination.Addr != serverNameAddress {
			fd, conn, err := createPacketSocketPair(c.testForceUDPLoopback)
			if err != nil {
				c.logger.ErrorContext(c.ctx, "socket pair failed: ", err)
				return NetErrorConnectionFailed.Code(), "", 0, nil
			}
			conn.Close()
			return fd, "", 0, nil
		}
		destination = c.dialDestination(address, port)

		c.logger.DebugContext(c.ctx, "open UDP connection to ", destination)
		conn, err := c.dialer.DialContext(proxyContext, N.NetworkUDP, destination)
		if err != nil {
			c.logger.ErrorContext(c.ctx, "open UDP connection to ", destination, ": ", err)
			return toNetError(err).Code(), "", 0, nil
		}

		localAddr := M.SocksaddrFromNet(conn.LocalAddr())
		if localAddr.IsValid() {
			localAddress = localAddr.AddrString()
			localPort = localAddr.Port
		}

		if udpConn, ok := N.CastReader[*net.UDPConn](conn); ok {
			fd, duplicateError := dupSocketFD(udpConn)
			if duplicateError == nil {
				conn.Close()
				return fd, localAddress, localPort, nil
			}
		}

		if !c.beginProxyRelay() {
			conn.Close()
			return toNetError(net.ErrClosed).Code(), "", 0, nil
		}
		c.logger.DebugContext(c.ctx, "relaying UDP connection to ", destination)
		fd, pipeConn, err := createPacketSocketPair(c.testForceUDPLoopback)
		if err != nil {
			c.proxyWaitGroup.Done()
			c.logger.ErrorContext(c.ctx, "socket pair failed: ", err)
			conn.Close()
			return NetErrorConnectionFailed.Code(), "", 0, nil
		}

		remoteAddress := M.SocksaddrFromNet(conn.RemoteAddr())
		packetConn := bufio.NewUnbindPacketConn(conn)
		pipePacketConn := bufio.NewUnbindPacketConnWithAddr(pipeConn.(net.Conn), remoteAddress)

		relayContext, relayCancel := context.WithCancel(proxyContext)
		go func() {
			defer c.proxyWaitGroup.Done()
			defer relayCancel()
			_ = bufio.CopyPacketConn(relayContext, packetConn, pipePacketConn)
		}()

		return fd, localAddress, localPort, relayCancel
	})

	engineCount := 1
	if c.concurrency > 1 && !c.singleEngine {
		engineCount = c.concurrency
	}
	for i := 0; i < engineCount; i++ {
		var engine Engine
		engine, startError = c.startEngineForStart(tcpDialer, udpDialer, dnsServerAddress)
		if startError != nil {
			return startError
		}
		engines = append(engines, engine)
	}

	c.engines = engines
	streamEngines := make([]streamConnector, len(engines))
	for index, engine := range engines {
		streamEngines[index] = c.streamConnectorFor(engine)
	}
	c.streamEngines = streamEngines

	// Publication gate. Close can change Starting to Closing while native
	// engine construction is in flight; a plain state Store here would turn a
	// completed Close into a live Running client. The CAS is the single point
	// that publishes both the engines and the Running state. If Close won, the
	// deferred cleanup destroys the engines and the same Close wakes only
	// after that cleanup.
	if !c.state.CompareAndSwap(uint32(clientStateStarting), uint32(clientStateRunning)) {
		return net.ErrClosed
	}
	published = true
	c.signalStarted()
	return nil
}

func (c *NaiveClient) startEngine(tcpDialer Dialer, udpDialer UDPDialer, dnsServerAddress M.Socksaddr) (Engine, error) {
	engine := NewEngine()
	destroyEngine := func() {
		engine.Shutdown()
		engine.Destroy()
	}

	if c.trustedRootCertificates != "" {
		if !engine.SetTrustedRootCertificates(c.trustedRootCertificates) {
			destroyEngine()
			return Engine{}, E.New("failed to set trusted CA certificates")
		}
	}

	engine.SetDialer(tcpDialer)
	engine.SetUDPDialer(udpDialer)

	params := NewEngineParams()
	if c.quicEnabled {
		params.SetEnableQuic(true)
	} else {
		params.SetEnableQuic(false)
		params.SetEnableHTTP2(true)
	}

	paramsError := params.SetAsyncDNS(true)
	if paramsError == nil {
		paramsError = params.SetDNSServerOverride([]string{dnsServerAddress.String()})
	}
	if paramsError == nil {
		paramsError = params.SetUseDnsHttpsSvcb(c.echEnabled)
	}
	if paramsError == nil {
		if c.quicEnabled {
			streamReceiveWindow := c.receiveWindow
			if streamReceiveWindow == 0 {
				streamReceiveWindow = 6 * 1024 * 1024
			}
			sessionReceiveWindow := c.quicSessionReceiveWindow
			if sessionReceiveWindow == 0 {
				sessionReceiveWindow = 15 * 1024 * 1024
			}
			paramsError = params.SetQUICOptions("", string(c.quicCongestionControl), streamReceiveWindow, sessionReceiveWindow)
		} else {
			receiveWindow := c.receiveWindow
			if receiveWindow == 0 {
				if runtime.GOOS == "ios" {
					receiveWindow = 4 * 1024 * 1024
				} else {
					receiveWindow = 128 * 1024 * 1024
				}
			}
			paramsError = params.SetHTTP2Options(receiveWindow, receiveWindow/2)
		}
	}
	if paramsError == nil {
		paramsError = params.SetSocketPoolOptions(2048, 2048, 2040)
	}
	if paramsError == nil {
		paramsError = params.SetNaivePreambleOptions(true, c.testPreambleTunnelTimeout, c.testPreambleTimeout)
	}
	if paramsError != nil {
		params.Destroy()
		destroyEngine()
		return Engine{}, paramsError
	}

	result := engine.StartWithParams(params)
	params.Destroy()
	if result != ResultSuccess {
		destroyEngine()
		return Engine{}, E.New("failed to start engine: ", int(result))
	}
	return engine, nil
}

// Engine returns a raw borrowed handle to the primary Cronet engine while the
// client is Running. It is intended for diagnostics/control that the caller
// coordinates with the client's lifetime (for example StartNetLogToFile).
//
// # Lifetime: the returned Engine carries no ownership or lease
//
// Engine() returns only a uintptr-backed value. It is NOT safe to retain or use
// the returned Engine concurrently with Close: Close can begin immediately after
// this method returns, destroy the native object, and leave the caller with a
// dangling handle. The Running check here is only a snapshot check; it does not
// extend the engine's lifetime. A caller that cannot serialize Close outside the
// Engine call should use WithEngine, whose callback runs while Close's
// destruction path is excluded. CloseAllConnections is guarded separately, but
// it does not make a previously returned Engine() handle safe either.
func (c *NaiveClient) Engine() Engine {
	if clientState(c.state.Load()) != clientStateRunning {
		return Engine{}
	}
	c.lifecycleMu.RLock()
	defer c.lifecycleMu.RUnlock()
	if clientState(c.state.Load()) != clientStateRunning || len(c.engines) == 0 {
		return Engine{}
	}
	return c.engines[0]
}

// WithEngine runs fn with the primary engine while holding the lifecycle read
// guard that Close's destruction path must acquire before it can shut down the
// engines. This is the supported ownership window for callers that need to use
// a raw Engine across more than the returning expression.
//
// fn MUST NOT call Close on this client, or wait for another goroutine that is
// calling Close: Close waits for this read guard, so waiting for Close from
// inside fn is a deadlock. Use fn only for bounded engine operations such as
// starting/stopping a net log or querying diagnostics. The guard does not make
// the Engine value valid after fn returns; do not store it.
func (c *NaiveClient) WithEngine(fn func(Engine) error) error {
	if fn == nil {
		return os.ErrInvalid
	}
	c.lifecycleMu.RLock()
	defer c.lifecycleMu.RUnlock()
	if clientState(c.state.Load()) != clientStateRunning || len(c.engines) == 0 {
		return net.ErrClosed
	}
	return fn(c.engines[0])
}

func (c *NaiveClient) CloseAllConnections() {
	c.lifecycleMu.RLock()
	defer c.lifecycleMu.RUnlock()
	if clientState(c.state.Load()) != clientStateRunning {
		return
	}
	for _, engine := range c.engines {
		engine.CloseAllConnections()
	}
}

// DialEarly starts one CONNECT stream and returns before the response arrives.
//
// The transport follows the client-level QUIC option, as it always has. Callers
// that need to choose the transport per request use DialEarlyWithQUIC.
func (c *NaiveClient) DialEarly(ctx context.Context, destination M.Socksaddr) (NaiveConn, error) {
	return c.dialEarly(ctx, destination, c.quicEnabled)
}

// DialEarlyWithQUIC starts one CONNECT stream and chooses the transport for THIS
// REQUEST, independently of the client-level QUIC option.
//
// # What it changes, and what it does not
//
// The only difference is whether the Naive control header `-force-quic: true`
// is sent. That header is what makes Chromium restrict this request's ALPN set
// to QUIC (net/http/bidirectional_stream.cc reads it into
// HttpRequestInfo::force_quic, and the stream factory then allows QUIC only).
// With forceQUIC=false the request uses Chromium's ordinary stream path, which
// on a server that does not advertise Alt-Svc is HTTP/2.
//
// The ENGINE is untouched: enable_quic and enable_http2 are engine parameters
// and both stay as the client started them. This is why one Engine can carry
// both transports, and why nothing here needs a Chromium patch.
//
// # The limit callers must know
//
// "forceQUIC=false" is not a promise of H2 in every environment. On an engine
// with QUIC enabled, a request can still be sent over QUIC through a cached
// Alt-Svc entry for the origin (this is exactly SagerNet/cronet-go#11, which was
// about the H2 mode silently negotiating QUIC). The Naive server does not
// advertise Alt-Svc, so in practice the request is H2; a caller that needs a
// hard guarantee must disable QUIC at the engine level instead.
func (c *NaiveClient) DialEarlyWithQUIC(ctx context.Context, destination M.Socksaddr, forceQUIC bool) (NaiveConn, error) {
	return c.dialEarly(ctx, destination, forceQUIC)
}

// dialDestination maps the fake address Chromium resolved for the server name
// back to the configured server address. Handing the real address (possibly a
// domain) to the dialer is what lets the host's DNS policy and dual-stack
// scheduling resolve the server, instead of Chromium's single-address answer.
func (c *NaiveClient) dialDestination(address string, port uint16) M.Socksaddr {
	destination := M.ParseSocksaddrHostPort(address, port)
	if slices.Contains(fakeServerAddresses, destination.Addr) {
		destination = c.serverAddress
		destination.Port = port
	}
	return destination
}

func (c *NaiveClient) dialEarly(ctx context.Context, destination M.Socksaddr, forceQUIC bool) (NaiveConn, error) {
dialGate:
	for {
		c.lifecycleMu.RLock()
		switch clientState(c.state.Load()) {
		case clientStateRunning:
			// Keep the read lock through CreateConn, Start and active-connection
			// registration. doClose takes the write lock before it snapshots the
			// engines and waits; an in-flight dial therefore cannot register
			// after Wait has already observed a zero count.
			break dialGate
		case clientStateClosed, clientStateClosing:
			c.lifecycleMu.RUnlock()
			return nil, net.ErrClosed
		default:
			c.lifecycleMu.RUnlock()
			select {
			case <-c.started:
				continue
			case <-c.ctx.Done():
				return nil, c.ctx.Err()
			}
		}
	}
	defer c.lifecycleMu.RUnlock()
	headers := c.dialHeaders(destination, forceQUIC)

	streamEngine := c.streamEngines[0]
	if c.concurrency > 1 {
		concurrencyIndex := int(c.counter.Add(1) % uint64(c.concurrency))
		if len(c.streamEngines) > 1 {
			streamEngine = c.streamEngines[concurrencyIndex]
		} else {
			headers["-network-isolation-key"] = F.ToString("https://pool-", concurrencyIndex, ":443")
		}
	}
	conn := streamEngine.CreateConn(ctx, c.logger, true, false)
	err := conn.Start("CONNECT", c.serverURL, headers, 0, false)
	if err != nil {
		return nil, err
	}
	trackedConn := &trackedNaiveConn{
		NaiveConn: NewNaiveConn(ctx, conn, c.logger),
		client:    c,
	}
	c.activeConnections.Add(1)
	conn.setOnTerminate(trackedConn.release)
	return trackedConn, nil
}

// dialHeaders builds the Naive control headers for one CONNECT. It is a method
// on the client rather than inline so the per-dial transport choice can be
// asserted without a native library, which is the only way the two modes can be
// tested on a machine that cannot start a Cronet engine.
func (c *NaiveClient) dialHeaders(destination M.Socksaddr, forceQUIC bool) map[string]string {
	headers := map[string]string{
		"-connect-authority": destination.String(),
		"Padding":            generatePaddingHeader(),
	}
	if c.authorization != "" {
		headers["proxy-authorization"] = c.authorization
	}
	if forceQUIC {
		headers["-force-quic"] = "true"
	}
	// extraHeaders are user-supplied and must not override the control headers
	// above. NewNaiveClient rejects a colliding configuration up front, so this
	// loop cannot displace a control value; the guard here is defensive in case a
	// caller constructs the client without going through the constructor.
	for key, value := range c.extraHeaders {
		if IsReservedNaiveHeader(key) {
			continue
		}
		headers[key] = value
	}
	return headers
}

func (c *NaiveClient) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkTCP {
		return nil, os.ErrInvalid
	}
	conn, err := c.DialEarly(ctx, destination)
	if err != nil {
		return nil, err
	}
	err = conn.HandshakeContext(ctx)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *NaiveClient) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

func (c *NaiveClient) Close() error {
	for {
		state := clientState(c.state.Load())
		switch state {
		case clientStateCreated:
			if c.state.CompareAndSwap(uint32(clientStateCreated), uint32(clientStateClosed)) {
				c.signalStarted()
				c.signalLifecycleDone()
				return nil
			}

		case clientStateStarting:
			// Close takes ownership of a start in flight by moving Starting to
			// Closing. Start's publication CAS then cannot succeed. This Close
			// (and every other Close while the transition is in progress) waits
			// for Start's single cleanup owner to reach Closed; the client
			// context ending is not permission to return and abandon the engines.
			if c.state.CompareAndSwap(uint32(clientStateStarting), uint32(clientStateClosing)) {
				<-c.lifecycleDone
				return nil
			}

		case clientStateRunning:
			if !c.state.CompareAndSwap(uint32(clientStateRunning), uint32(clientStateClosing)) {
				continue
			}
			return c.doClose()

		case clientStateClosing:
			// A Close already owns the transition. Do not return to the caller
			// while the engine teardown is still in progress.
			<-c.lifecycleDone
			return nil

		case clientStateClosed:
			return net.ErrClosed
		}
	}
}

func (c *NaiveClient) doClose() error {
	// Close has already changed the state to Closing. Taking the write lock
	// waits out every dialEarly that observed Running and is still registering
	// its connection, while new dials can no longer pass the state check.
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()

	if c.proxyCancel != nil {
		c.proxyCancel()
	}

	for _, engine := range c.engines {
		engine.CloseAllConnections()
	}
	// Close has already stored clientStateClosing. Barrier against any dialer
	// that read Running just before that store and is about to register a relay:
	// after relayMu is released no further proxyWaitGroup.Add can happen
	// (beginProxyRelay rechecks the state under relayMu). relayMu is NOT held
	// across Wait/native Shutdown, so a blocking native callback can never wait
	// on a lock owned by the shutdown thread.
	c.relayMu.Lock()
	c.relayMu.Unlock()
	c.proxyWaitGroup.Wait()
	c.activeConnections.Wait()
	for _, engine := range c.engines {
		c.destroyEngine(engine)
	}

	c.state.Store(uint32(clientStateClosed))
	c.signalLifecycleDone()
	return nil
}

// beginProxyRelay admits a Go-level relay goroutine into the close protocol.
// It must be called after a dialer returns a connection but before registering
// that connection in proxyWaitGroup. Close stores clientStateClosing before
// doClose takes the relayMu barrier; beginProxyRelay rechecks the state under
// relayMu before Add, so every Add either happens before the barrier (and is
// waited for) or is rejected. No proxyWaitGroup.Add may happen outside this
// admission check. Do not use lifecycleMu here: legacy native shutdown can
// block waiting for a dialer callback while holding lifecycleMu.
func (c *NaiveClient) beginProxyRelay() bool {
	if clientState(c.state.Load()) != clientStateRunning {
		return false
	}
	c.relayMu.Lock()
	defer c.relayMu.Unlock()
	if clientState(c.state.Load()) != clientStateRunning {
		return false
	}
	c.proxyWaitGroup.Add(1)
	return true
}

func (c *NaiveClient) getECHConfigList() []byte {
	c.echMutex.RLock()
	defer c.echMutex.RUnlock()
	return c.echConfigList
}

type trackedNaiveConn struct {
	NaiveConn
	client    *NaiveClient
	closeOnce sync.Once
}

func (c *trackedNaiveConn) release() {
	c.closeOnce.Do(func() {
		c.client.activeConnections.Done()
	})
}

func (c *trackedNaiveConn) Close() error {
	// Closing the wrapper posts cancellation and may return before the native
	// terminal callback. The active-connection reference is released only by
	// that callback (onTerminate), so doClose cannot destroy the engine while
	// Read/Write are still awaiting the terminal transition.
	return c.NaiveConn.Close()
}

func (c *trackedNaiveConn) Upstream() any {
	return c.NaiveConn
}

func (c *trackedNaiveConn) ReaderReplaceable() bool {
	return true
}

func (c *trackedNaiveConn) WriterReplaceable() bool {
	return true
}

// panicError converts a recovered panic value into an error.
func panicError(recovered any) error {
	if err, isError := recovered.(error); isError {
		return err
	}
	return E.New(F.ToString(recovered))
}
