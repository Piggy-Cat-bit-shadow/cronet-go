package cronet

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

func validateCronetIntOption(name string, value uint64) error {
	if value > math.MaxInt32 {
		return fmt.Errorf("%s %d exceeds Cronet's signed 32-bit option range (max %d)", name, value, int64(math.MaxInt32))
	}
	return nil
}

func validateCronetSignedIntOption(name string, value int) error {
	if int64(value) < math.MinInt32 || int64(value) > math.MaxInt32 {
		return fmt.Errorf("%s %d exceeds Cronet's signed 32-bit option range", name, value)
	}
	return nil
}

const (
	// Native ClientSocketPoolManager::set_max_sockets_per_proxy_chain has a
	// hard CHECK_GE(socket_count, 6u).
	minCronetSocketsPerProxyChain = 6
	// The per-pool setter is applied before the per-group setter and checks
	// against the default per-group limit of 6. A per-group setter requires at
	// least one socket. These are the native setter preconditions, including
	// the ones enforced by DCHECK in debug builds.
	minCronetSocketPoolSoftCap = 6
	minCronetSocketsPerGroup   = 1
)

// SetExperimentalOption sets a raw native experimental option. The typed
// setters validate their known numeric fields before reaching this function;
// raw calls for the two fields whose native setters have hard semantic
// preconditions ("SocketPoolOptions" and the QUIC receive windows) are checked
// here too. Other experimental keys remain a raw escape hatch and are not
// claimed to be validated by the typed option API.
func (p EngineParams) SetExperimentalOption(key string, value any) error {
	options := strings.TrimSpace(p.ExperimentalOptions())

	experimentalOptions := make(map[string]any)
	if options != "" {
		if err := json.Unmarshal([]byte(options), &experimentalOptions); err != nil {
			return err
		}
		if experimentalOptions == nil {
			// A raw "null" document unmarshals into a nil map. Treat it as an
			// empty option object instead of panicking on the next assignment.
			experimentalOptions = make(map[string]any)
		}
	}

	if value == nil {
		delete(experimentalOptions, key)
	} else {
		if err := validateKnownExperimentalOption(key, value); err != nil {
			return err
		}
		experimentalOptions[key] = value
	}

	encoded, err := json.Marshal(experimentalOptions)
	if err != nil {
		return err
	}
	p.SetExperimentalOptions(string(encoded))
	return nil
}

func validateKnownExperimentalOption(key string, value any) error {
	switch key {
	case "SocketPoolOptions":
		return validateRawSocketPoolOptions(value)
	case "QUIC":
		return validateRawQUICOptions(value)
	default:
		return nil
	}
}

func rawOptionFields(value any) map[string]json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(encoded, &fields); err != nil {
		return nil
	}
	return fields
}

func rawInteger(raw json.RawMessage) (int64, bool) {
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func validateRawQUICOptions(value any) error {
	fields := rawOptionFields(value)
	if fields == nil {
		return nil
	}
	for _, key := range []string{"initial_stream_recv_window_size", "initial_session_recv_window_size"} {
		raw, present := fields[key]
		if !present {
			continue
		}
		number, isInteger := rawInteger(raw)
		if !isInteger {
			continue // native FindInt ignores non-integers rather than storing them
		}
		if number <= 0 || number > math.MaxInt32 {
			return fmt.Errorf("%s %d is outside Cronet's effective native range [1, %d]", key, number, int64(math.MaxInt32))
		}
	}
	return nil
}

func validateRawSocketPoolOptions(value any) error {
	fields := rawOptionFields(value)
	if fields == nil {
		return nil
	}
	keys := []string{"max_sockets_per_pool", "max_sockets_per_proxy_chain", "max_sockets_per_group"}
	numbers := [3]int64{}
	present := [3]bool{}
	for index, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		number, isInteger := rawInteger(raw)
		if !isInteger {
			continue
		}
		numbers[index] = number
		present[index] = true
	}
	if present[0] && present[1] && present[2] {
		return validateCronetSocketPoolOptions(numbers[0], numbers[1], numbers[2])
	}
	if present[0] {
		if numbers[0] < minCronetSocketPoolSoftCap || numbers[0] > math.MaxInt32 {
			return fmt.Errorf("max_sockets_per_pool %d is outside Cronet's effective native range [%d, %d]", numbers[0], minCronetSocketPoolSoftCap, int64(math.MaxInt32))
		}
	}
	if present[1] {
		if numbers[1] < minCronetSocketsPerProxyChain || numbers[1] > math.MaxInt32 {
			return fmt.Errorf("max_sockets_per_proxy_chain %d is outside Cronet's effective native range [%d, %d]", numbers[1], minCronetSocketsPerProxyChain, int64(math.MaxInt32))
		}
	}
	if present[2] {
		if numbers[2] < minCronetSocketsPerGroup || numbers[2] > math.MaxInt32 {
			return fmt.Errorf("max_sockets_per_group %d is outside Cronet's effective native range [%d, %d]", numbers[2], minCronetSocketsPerGroup, int64(math.MaxInt32))
		}
	}
	if present[0] && present[2] && numbers[2] > numbers[0] {
		return fmt.Errorf("max_sockets_per_group %d must not exceed max_sockets_per_pool %d", numbers[2], numbers[0])
	}
	if present[1] && present[2] && numbers[2] > numbers[1] {
		return fmt.Errorf("max_sockets_per_group %d must not exceed max_sockets_per_proxy_chain %d", numbers[2], numbers[1])
	}
	return nil
}

func validateCronetSocketPoolOptions(maxPerPool, maxPerProxyChain, maxPerGroup int64) error {
	if maxPerPool < minCronetSocketPoolSoftCap || maxPerPool > math.MaxInt32 {
		return fmt.Errorf("max_sockets_per_pool %d is outside Cronet's effective native range [%d, %d]", maxPerPool, minCronetSocketPoolSoftCap, int64(math.MaxInt32))
	}
	if maxPerProxyChain < minCronetSocketsPerProxyChain || maxPerProxyChain > math.MaxInt32 {
		return fmt.Errorf("max_sockets_per_proxy_chain %d is outside Cronet's effective native range [%d, %d]", maxPerProxyChain, minCronetSocketsPerProxyChain, int64(math.MaxInt32))
	}
	if maxPerGroup < minCronetSocketsPerGroup || maxPerGroup > math.MaxInt32 {
		return fmt.Errorf("max_sockets_per_group %d is outside Cronet's effective native range [%d, %d]", maxPerGroup, minCronetSocketsPerGroup, int64(math.MaxInt32))
	}
	if maxPerGroup > maxPerPool {
		return fmt.Errorf("max_sockets_per_group %d must not exceed max_sockets_per_pool %d", maxPerGroup, maxPerPool)
	}
	if maxPerGroup > maxPerProxyChain {
		return fmt.Errorf("max_sockets_per_group %d must not exceed max_sockets_per_proxy_chain %d", maxPerGroup, maxPerProxyChain)
	}
	return nil
}

func (p EngineParams) SetAsyncDNS(enable bool) error {
	if !enable {
		return p.SetExperimentalOption("AsyncDNS", nil)
	}
	return p.SetExperimentalOption("AsyncDNS", map[string]any{
		"enable": true,
	})
}

// SetDNSServerOverride configures Cronet's built-in DNS client to exclusively use the
// provided nameserver addresses.
//
// The nameserver entries must be IP literals, in "ip:port" form (IPv6 in "[ip]:port"
// form). Passing an empty slice disables the override.
func (p EngineParams) SetDNSServerOverride(nameservers []string) error {
	if len(nameservers) == 0 {
		return p.SetExperimentalOption("DnsServerOverride", nil)
	}
	return p.SetExperimentalOption("DnsServerOverride", map[string]any{
		"nameservers": nameservers,
	})
}

// SetHostResolverRules sets rules to override DNS resolution.
// Format: "MAP hostname ip" or "MAP *.example.com ip" or "EXCLUDE hostname".
// Multiple rules can be separated by commas: "MAP foo 1.2.3.4, MAP bar 5.6.7.8".
// See net/dns/mapped_host_resolver.h for full format.
func (p EngineParams) SetHostResolverRules(rules string) error {
	if rules == "" {
		return p.SetExperimentalOption("HostResolverRules", nil)
	}
	return p.SetExperimentalOption("HostResolverRules", map[string]any{
		"host_resolver_rules": rules,
	})
}

// SetUseDnsHttpsSvcb enables or disables DNS HTTPS SVCB record lookups.
// When enabled, Chromium will query DNS for HTTPS records (type 65) which can
// contain ECH (Encrypted Client Hello) configurations and ALPN hints.
// This is required for ECH support.
func (p EngineParams) SetUseDnsHttpsSvcb(enable bool) error {
	return p.SetExperimentalOption("UseDnsHttpsSvcb", map[string]any{
		"enable": enable,
	})
}

func (p EngineParams) SetHTTP2Options(sessionMaxReceiveWindowSize, initialWindowSize uint64) error {
	if err := validateCronetIntOption("session_max_recv_window_size", sessionMaxReceiveWindowSize); err != nil {
		return err
	}
	if err := validateCronetIntOption("initial_window_size", initialWindowSize); err != nil {
		return err
	}
	return p.SetExperimentalOption("HTTP2Options", map[string]any{
		"session_max_recv_window_size": sessionMaxReceiveWindowSize,
		"initial_window_size":          initialWindowSize,
	})
}

// SetQUICOptions configures Cronet's QUIC parameters.
//
// connectionOptions is advertised to the server as the QUIC COPT tag list and only
// selects behavior on the peer; client_connection_options is never serialized and is
// the only tag list QUICHE consults for local client behavior, including the send-side
// congestion control algorithm (QuicConfig::HasClientRequestedIndependentOption reads
// client_connection_options_ when the perspective is client).
func (p EngineParams) SetQUICOptions(connectionOptions string, clientConnectionOptions string, initialStreamRecvWindowSize, initialSessionRecvWindowSize uint64) error {
	// These fields are parsed by base::DictValue::FindInt in
	// components/cronet/url_request_context_config.cc. Values outside int32 are
	// parsed as JSON doubles, make FindInt return nullopt, and silently leave
	// the previous/default window in place. Reject them before touching JSON.
	if err := validateCronetIntOption("initial_stream_recv_window_size", initialStreamRecvWindowSize); err != nil {
		return err
	}
	if err := validateCronetIntOption("initial_session_recv_window_size", initialSessionRecvWindowSize); err != nil {
		return err
	}
	options := map[string]any{}
	if connectionOptions != "" {
		options["connection_options"] = connectionOptions
	}
	if clientConnectionOptions != "" {
		options["client_connection_options"] = clientConnectionOptions
	}
	if initialStreamRecvWindowSize > 0 {
		options["initial_stream_recv_window_size"] = initialStreamRecvWindowSize
	}
	if initialSessionRecvWindowSize > 0 {
		options["initial_session_recv_window_size"] = initialSessionRecvWindowSize
	}
	if len(options) == 0 {
		return p.SetExperimentalOption("QUIC", nil)
	}
	return p.SetExperimentalOption("QUIC", options)
}

// SetSocketPoolOptions sets Cronet's socket-pool limits. These limits are
// process-global native settings, not scoped to one Engine; a later call can
// change the limits used by subsequently-created pools.
//
// Native applies the three setters in pool, proxy-chain, group order. The
// per-proxy-chain setter has a hard CHECK_GE(limit, 6); the pool and group
// setters require a positive value, and the group limit must not exceed either
// the pool or proxy-chain limit. The pool setter runs before the group setter
// and sees the default group limit of 6, so a pool value below 6 violates the
// native debug precondition as well. These checks reject values native would
// reject/assert on (or convert from a negative int to a huge size_t).
func (p EngineParams) SetSocketPoolOptions(maxPerPool, maxPerProxyChain, maxPerGroup int) error {
	if err := validateCronetSignedIntOption("max_sockets_per_pool", maxPerPool); err != nil {
		return err
	}
	if err := validateCronetSignedIntOption("max_sockets_per_proxy_chain", maxPerProxyChain); err != nil {
		return err
	}
	if err := validateCronetSignedIntOption("max_sockets_per_group", maxPerGroup); err != nil {
		return err
	}
	if err := validateCronetSocketPoolOptions(int64(maxPerPool), int64(maxPerProxyChain), int64(maxPerGroup)); err != nil {
		return err
	}
	return p.SetExperimentalOption("SocketPoolOptions", map[string]any{
		"max_sockets_per_pool":        maxPerPool,
		"max_sockets_per_proxy_chain": maxPerProxyChain,
		"max_sockets_per_group":       maxPerGroup,
	})
}

func (p EngineParams) SetNaivePreambleOptions(enable bool, tunnelTimeout time.Duration, preambleTimeout time.Duration) error {
	if !enable {
		return p.SetExperimentalOption("NaivePreamble", nil)
	}
	if err := validateCronetMillisecondsOption("tunnel_timeout_ms", tunnelTimeout); err != nil {
		return err
	}
	if err := validateCronetMillisecondsOption("preamble_timeout_ms", preambleTimeout); err != nil {
		return err
	}
	options := map[string]any{
		"enable": true,
	}
	if tunnelTimeout > 0 {
		options["tunnel_timeout_ms"] = tunnelTimeout.Milliseconds()
	}
	if preambleTimeout > 0 {
		options["preamble_timeout_ms"] = preambleTimeout.Milliseconds()
	}
	return p.SetExperimentalOption("NaivePreamble", options)
}

// Native reads these timeout fields through base::DictValue::FindInt. A JSON
// integer outside the signed 32-bit range is decoded as a double and ignored,
// silently leaving the default timeout in place, and positive sub-millisecond
// durations truncate to the same "unset" representation.
func validateCronetMillisecondsOption(name string, value time.Duration) error {
	if value <= 0 {
		return nil
	}
	milliseconds := value.Milliseconds()
	if milliseconds == 0 {
		return fmt.Errorf("%s %s is below Cronet's one-millisecond option resolution", name, value)
	}
	if milliseconds > math.MaxInt32 {
		return fmt.Errorf("%s %d exceeds Cronet's signed 32-bit option range (max %d)", name, milliseconds, int64(math.MaxInt32))
	}
	return nil
}
