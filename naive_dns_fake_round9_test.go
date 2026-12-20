package cronet

import (
	"testing"

	M "github.com/sagernet/sing/common/metadata"
)

func TestRound9DialDestinationMapsEveryFakeFamily(t *testing.T) {
	client := &NaiveClient{serverAddress: M.ParseSocksaddrHostPort("proxy.example.com", 443)}
	for _, fake := range fakeServerAddresses {
		got := client.dialDestination(fake.String(), 8443)
		if got.AddrString() != "proxy.example.com" || got.Port != 8443 {
			t.Errorf("dialDestination(%s, 8443) = %s, want proxy.example.com:8443", fake, got)
		}
	}
	if got := client.dialDestination("203.0.113.9", 443); got.String() != "203.0.113.9:443" {
		t.Errorf("a non-fake address was rewritten: %s", got)
	}
}
