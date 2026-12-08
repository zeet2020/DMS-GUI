package main

import (
	"net"
	"testing"
)

func TestMacSharesAllowedIP(t *testing.T) {
	entries := parseIPNeighOutput(`192.168.0.107 dev enp5s0 lladdr aa:bb:cc:dd:ee:ff STALE
fe80::1 dev enp5s0 lladdr aa:bb:cc:dd:ee:ff REACHABLE
fe80::2 dev enp5s0 lladdr 11:22:33:44:55:66 REACHABLE
192.168.0.50 dev enp5s0 lladdr 11:22:33:44:55:66 STALE
`)
	nets := makeIpNets("192.168.0.107")
	if !macSharesAllowedIP(net.ParseIP("fe80::1"), entries, nets) {
		t.Error("IPv6 of allowed device should be admitted")
	}
	if macSharesAllowedIP(net.ParseIP("fe80::2"), entries, nets) {
		t.Error("IPv6 of non-allowed device must be denied")
	}
	if macSharesAllowedIP(net.ParseIP("fe80::9"), entries, nets) {
		t.Error("unknown IPv6 must be denied")
	}
}

func TestLocationOnHost(t *testing.T) {
	ip := net.ParseIP("192.168.0.10")
	for loc, want := range map[string]bool{
		"http://192.168.0.10:8080/desc.xml": true,
		"http://127.0.0.1:631/":             false,
		"http://192.168.0.11/desc.xml":      false,
		"file:///etc/passwd":                false,
		"http://evil.example/":              false,
	} {
		if got := locationOnHost(loc, ip); got != want {
			t.Errorf("locationOnHost(%q) = %v, want %v", loc, got, want)
		}
	}
}

func TestAppVersion(t *testing.T) {
	if appVersion == "dev" || appVersion == "" {
		t.Fatalf("version not parsed from build/config.yml, got %q", appVersion)
	}
}

func TestVersionNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.2.1", "0.2.0", true},
		{"v0.10.0", "0.9.9", true},
		{"v1.0.0", "0.99.0", true},
		{"v0.2.0", "0.2.0", false},
		{"v0.1.9", "0.2.0", false},
		{"v0.3.0-rc1", "0.2.0", true},
		{"garbage", "0.2.0", false},
	} {
		if got := versionNewer(c.a, c.b); got != c.want {
			t.Errorf("versionNewer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
