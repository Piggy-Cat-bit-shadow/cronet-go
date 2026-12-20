package cronet

import "testing"

// Round26 protocol audit: the client chooses payload framing from the CONNECT
// response headers. padding-type-reply (when present) wins over the legacy
// presence-of-Padding rule, exactly like the reference client's
// NaiveProxyDelegate::ParsePaddingHeaders.
func TestRound26PaddingNegotiationFromResponseHeaders(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		headers        map[string]string
		wantPaddingOff bool
		wantError      bool
	}{
		{
			name:           "plain proxy 200 without Padding",
			headers:        map[string]string{":status": "200"},
			wantPaddingOff: true,
		},
		{
			name:           "legacy Padding response header",
			headers:        map[string]string{":status": "200", "padding": "~~~~~~~~~~~~"},
			wantPaddingOff: false,
		},
		{
			name:           "Padding header with unusual case",
			headers:        map[string]string{":status": "200", "PADDING": "x"},
			wantPaddingOff: false,
		},
		{
			name:           "reply 1 without legacy header still enables padding",
			headers:        map[string]string{":status": "200", "padding-type-reply": "1"},
			wantPaddingOff: false,
		},
		{
			name:           "reply 0 wins over a Padding header",
			headers:        map[string]string{":status": "200", "padding": "x", "padding-type-reply": "0"},
			wantPaddingOff: true,
		},
		{
			name:      "invalid reply is rejected",
			headers:   map[string]string{":status": "200", "padding-type-reply": "2"},
			wantError: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			conn := &naiveConn{}
			err := conn.applyPaddingNegotiation(testCase.headers)
			if testCase.wantError {
				if err == nil {
					t.Fatal("expected an invalid padding-type-reply to be rejected")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := conn.paddingDisabled.Load(); got != testCase.wantPaddingOff {
				t.Fatalf("paddingDisabled = %v, want %v", got, testCase.wantPaddingOff)
			}
		})
	}
}
