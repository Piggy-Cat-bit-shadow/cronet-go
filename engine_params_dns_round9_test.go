package cronet

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRound9DNSServerOverrideRejectsEntriesNativeSilentlyDrops(t *testing.T) {
	for _, entry := range []string{
		"",
		"not-an-ip",
		"dns.google:53",
		"127.0.0.1:notaport",
		"127.0.0.1:65536",
		"127.0.0.1:",
		"[::1",
		"[::1]junk",
		"[::1]:",
		"fe80::1%eth0",
		"127.0.0.1:53:54",
	} {
		params := NewEngineParams()
		before := params.ExperimentalOptions()
		err := params.SetDNSServerOverride([]string{entry})
		after := params.ExperimentalOptions()
		params.Destroy()
		if err == nil {
			t.Errorf("SetDNSServerOverride(%q) accepted an entry the native parser silently skips", entry)
		}
		if after != before {
			t.Errorf("SetDNSServerOverride(%q) modified the options on error: before %s after %s", entry, before, after)
		}
	}

	params := NewEngineParams()
	defer params.Destroy()
	if err := params.SetDNSServerOverride([]string{"127.0.0.1:53", "not-an-ip"}); err == nil {
		t.Fatal("a list mixing a valid and an invalid nameserver must be rejected as a whole")
	}
}

func TestRound9DNSServerOverrideAcceptsNativeSpellings(t *testing.T) {
	nameservers := []string{
		"127.0.0.1",
		"127.0.0.1:53",
		"::1",
		"[::1]",
		"[::1]:5353",
		"2001:db8::1",
	}
	params := NewEngineParams()
	defer params.Destroy()
	if err := params.SetDNSServerOverride(nameservers); err != nil {
		t.Fatalf("SetDNSServerOverride(%v): %v", nameservers, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(params.ExperimentalOptions()), &decoded); err != nil {
		t.Fatalf("ExperimentalOptions is not JSON: %v", err)
	}
	override, ok := decoded["DnsServerOverride"].(map[string]any)
	if !ok {
		t.Fatalf("DnsServerOverride missing from %s", params.ExperimentalOptions())
	}
	got, ok := override["nameservers"].([]any)
	if !ok || len(got) != len(nameservers) {
		t.Fatalf("nameservers = %v", override["nameservers"])
	}
	for index, want := range nameservers {
		if got[index] != want {
			t.Errorf("nameservers[%d] = %v, want %s", index, got[index], want)
		}
	}
	if err := params.SetDNSServerOverride(nil); err != nil {
		t.Fatalf("clearing the override failed: %v", err)
	}
	if strings.Contains(params.ExperimentalOptions(), "DnsServerOverride") {
		t.Fatalf("an empty nameserver list must remove the override: %s", params.ExperimentalOptions())
	}
}

// SetExperimentalOption re-reads the current JSON and merges one key into it.
// json.Unmarshal("null", &map) succeeds but leaves the map nil, so the next
// assignment panicked before this guard. A raw engine parameter is documented as
// JSON text; hitting a typed DNS setter after setting it must return an error or
// work, not crash the process.
func TestRound9ExperimentalOptionSurvivesJSONNull(t *testing.T) {
	params := NewEngineParams()
	defer params.Destroy()
	params.SetExperimentalOptions("null")
	if err := params.SetAsyncDNS(true); err != nil {
		t.Fatalf("SetAsyncDNS after JSON null: %v", err)
	}
	options := params.ExperimentalOptions()
	if !strings.Contains(options, `"AsyncDNS"`) || !strings.Contains(options, `"enable":true`) {
		t.Fatalf("AsyncDNS was not applied after JSON null: %s", options)
	}
	if err := params.SetUseDnsHttpsSvcb(false); err != nil {
		t.Fatalf("SetUseDnsHttpsSvcb after JSON null: %v", err)
	}
	if err := params.SetDNSServerOverride([]string{"127.0.0.1:53"}); err != nil {
		t.Fatalf("SetDNSServerOverride after JSON null: %v", err)
	}
	if strings.Count(params.ExperimentalOptions(), `"AsyncDNS"`) != 1 {
		t.Fatalf("options lost a previously merged DNS option: %s", params.ExperimentalOptions())
	}

	params.SetExperimentalOptions("{")
	if err := params.SetAsyncDNS(true); err == nil {
		t.Fatal("invalid existing experimental JSON must be reported as an error")
	}
}
