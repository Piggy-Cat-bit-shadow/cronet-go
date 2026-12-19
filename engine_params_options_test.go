package cronet

import (
	"math"
	"strconv"
	"testing"
)

// Cronet parses the receive-window fields into a JSON-backed signed int
// (base::Value::FindInt). Values above MaxInt32 become JSON doubles and are
// silently ignored by the native config, leaving the default in place. The Go
// API must reject them instead of reporting a successful configuration.
func TestQUICAndHTTP2WindowOptionsRejectValuesOutsideNativeInt(t *testing.T) {
	tooLarge := uint64(math.MaxInt32) + 1
	for _, testCase := range []struct {
		name string
		set  func(EngineParams) error
	}{
		{
			name: "QUIC initial stream window",
			set: func(p EngineParams) error {
				return p.SetQUICOptions("", "", tooLarge, 1)
			},
		},
		{
			name: "QUIC initial session window",
			set: func(p EngineParams) error {
				return p.SetQUICOptions("", "", 1, tooLarge)
			},
		},
		{
			name: "HTTP2 session window",
			set: func(p EngineParams) error {
				return p.SetHTTP2Options(tooLarge, 1)
			},
		},
		{
			name: "HTTP2 stream window",
			set: func(p EngineParams) error {
				return p.SetHTTP2Options(1, tooLarge)
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// Validation must happen before ExperimentalOptions reads the native
			// params object, so an invalid call is testable without a library.
			if err := testCase.set(EngineParams{}); err == nil {
				t.Fatalf("Set...Options accepted %d, which native FindInt ignores", tooLarge)
			}
		})
	}
}

func TestSocketPoolOptionsRejectValuesOutsideNativeInt(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("this Go int cannot represent an out-of-int32 value")
	}
	tooHigh := int(int64(math.MaxInt32) + 1)
	tooLow := int(int64(math.MinInt32) - 1)
	for _, testCase := range []struct {
		name string
		set  func(EngineParams) error
	}{
		{
			name: "max per pool high",
			set: func(p EngineParams) error {
				return p.SetSocketPoolOptions(tooHigh, 1, 1)
			},
		},
		{
			name: "max per proxy chain low",
			set: func(p EngineParams) error {
				return p.SetSocketPoolOptions(1, tooLow, 1)
			},
		},
		{
			name: "max per group high",
			set: func(p EngineParams) error {
				return p.SetSocketPoolOptions(1, 1, tooHigh)
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := testCase.set(EngineParams{}); err == nil {
				t.Fatal("SetSocketPoolOptions accepted a value outside Cronet's native int")
			}
		})
	}
}
