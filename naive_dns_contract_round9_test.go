package cronet

import (
	"testing"

	M "github.com/sagernet/sing/common/metadata"
)

// A bare NaiveClient has no usable DNS policy: Chromium's custom DNS sockets
// always call the configured resolver. The public constructor must report that
// prerequisite consistently before attempting to load native code (and the
// pure-Go constructor used by the lifecycle tests must say the same thing).
func TestNaiveClientRejectsMissingDNSResolverConsistently(t *testing.T) {
	config := NaiveClientOptions{ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", 443)}
	if _, err := NewNaiveClient(config); err == nil || err.Error() != "DNSResolver is required" {
		t.Fatalf("NewNaiveClient with nil DNSResolver = %v, want DNSResolver is required", err)
	}
	if _, err := newNaiveClientWithoutLibraryCheck(config); err == nil || err.Error() != "DNSResolver is required" {
		t.Fatalf("newNaiveClientWithoutLibraryCheck with nil DNSResolver = %v, want DNSResolver is required", err)
	}
}
