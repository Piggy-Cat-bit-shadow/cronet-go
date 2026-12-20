package cronet

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSocketPoolOptionsRejectNativeSemanticBounds(t *testing.T) {
	invalid := []struct {
		name                  string
		pool, proxy, perGroup int
	}{
		{"pool zero", 0, 6, 1},
		{"pool negative", -1, 6, 1},
		// Native applies the pool setter before the group setter; the pool
		// setter checks against the default group limit of 6.
		{"pool below setter precondition", 5, 6, 1},
		{"proxy chain zero", 6, 0, 1},
		{"proxy chain negative", 6, -1, 1},
		{"proxy chain below hard CHECK", 6, 5, 1},
		{"group zero", 6, 6, 0},
		{"group negative", 6, 6, -1},
		{"group exceeds pool", 12, 20, 13},
		{"group exceeds proxy chain", 20, 12, 13},
	}
	for _, testCase := range invalid {
		t.Run(testCase.name, func(t *testing.T) {
			if err := (EngineParams{}).SetSocketPoolOptions(testCase.pool, testCase.proxy, testCase.perGroup); err == nil {
				t.Fatalf("SetSocketPoolOptions(%d,%d,%d) accepted a combination invalid for native setters", testCase.pool, testCase.proxy, testCase.perGroup)
			}
		})
	}
}

func TestSocketPoolOptionsRemainUsableForCompatibleConfigurations(t *testing.T) {
	params := NewEngineParams()
	defer params.Destroy()
	valid := []struct {
		name                  string
		pool, proxy, perGroup int
	}{
		{"production default", 2048, 2048, 2040},
		{"native defaults-ish", 256, 128, 6},
		{"minimum pool and proxy", 6, 6, 1},
		{"minimum pool and proxy with six per group", 6, 6, 6},
		{"group below both caps", 8, 6, 4},
	}
	for _, testCase := range valid {
		t.Run(testCase.name, func(t *testing.T) {
			if err := params.SetSocketPoolOptions(testCase.pool, testCase.proxy, testCase.perGroup); err != nil {
				t.Fatalf("SetSocketPoolOptions(%d,%d,%d): %v", testCase.pool, testCase.proxy, testCase.perGroup, err)
			}
			options := params.ExperimentalOptions()
			var decoded map[string]any
			if err := json.Unmarshal([]byte(options), &decoded); err != nil {
				t.Fatalf("ExperimentalOptions is not JSON: %v", err)
			}
			poolOptions, ok := decoded["SocketPoolOptions"].(map[string]any)
			if !ok {
				t.Fatalf("SocketPoolOptions missing from %s", options)
			}
			for key, want := range map[string]float64{
				"max_sockets_per_pool":        float64(testCase.pool),
				"max_sockets_per_proxy_chain": float64(testCase.proxy),
				"max_sockets_per_group":       float64(testCase.perGroup),
			} {
				if got, ok := poolOptions[key].(float64); !ok || got != want {
					t.Fatalf("%s = %v, want %v (options %s)", key, poolOptions[key], want, options)
				}
			}
		})
	}

	before := params.ExperimentalOptions()
	if err := params.SetSocketPoolOptions(2048, 5, 1); err == nil {
		t.Fatal("invalid SetSocketPoolOptions was accepted")
	}
	if after := params.ExperimentalOptions(); after != before {
		t.Fatalf("invalid SetSocketPoolOptions modified existing options:\nbefore %s\nafter  %s", before, after)
	}
}

func TestGenericExperimentalQUICAndSocketPoolPathsCannotBypassBounds(t *testing.T) {
	params := NewEngineParams()
	defer params.Destroy()

	invalid := []struct {
		name  string
		key   string
		value any
	}{
		{"generic QUIC negative stream window", "QUIC", map[string]any{"initial_stream_recv_window_size": -1}},
		{"generic QUIC zero session window", "QUIC", map[string]any{"initial_session_recv_window_size": 0}},
		{"generic QUIC above int32 stream window", "QUIC", map[string]any{"initial_stream_recv_window_size": int64(1) << 32}},
		{"generic socket pool chain below CHECK", "SocketPoolOptions", map[string]any{
			"max_sockets_per_pool": 2048, "max_sockets_per_proxy_chain": 5, "max_sockets_per_group": 1,
		}},
		{"generic socket pool zero pool", "SocketPoolOptions", map[string]any{"max_sockets_per_pool": 0}},
		{"generic socket pool group exceeds chain", "SocketPoolOptions", map[string]any{
			"max_sockets_per_pool": 100, "max_sockets_per_proxy_chain": 6, "max_sockets_per_group": 7,
		}},
	}
	for _, testCase := range invalid {
		t.Run(testCase.name, func(t *testing.T) {
			if err := params.SetExperimentalOption(testCase.key, testCase.value); err == nil {
				t.Fatalf("SetExperimentalOption(%q, %#v) accepted a value native setters reject", testCase.key, testCase.value)
			}
		})
	}

	// Compatible raw calls remain possible for callers using the generic API.
	if err := params.SetExperimentalOption("QUIC", map[string]any{
		"connection_options":               "ECN",
		"initial_stream_recv_window_size":  65536,
		"initial_session_recv_window_size": 1048576,
	}); err != nil {
		t.Fatalf("valid generic QUIC options refused: %v", err)
	}
	if err := params.SetExperimentalOption("SocketPoolOptions", map[string]any{
		"max_sockets_per_pool": 2048, "max_sockets_per_proxy_chain": 2048, "max_sockets_per_group": 2040,
	}); err != nil {
		t.Fatalf("valid generic socket pool options refused: %v", err)
	}
	options := params.ExperimentalOptions()
	if !strings.Contains(options, `"initial_stream_recv_window_size":65536`) || !strings.Contains(options, `"max_sockets_per_proxy_chain":2048`) {
		t.Fatalf("valid generic options did not survive serialization: %s", options)
	}
}
