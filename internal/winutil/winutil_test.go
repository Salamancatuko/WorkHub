//go:build windows

package winutil

import (
	"net"
	"strings"
	"testing"
)

func TestGetLocalLANIP(t *testing.T) {
	ipStr := GetLocalLANIP()
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.To4() == nil {
		t.Fatalf("expected valid IPv4 address, got %q", ipStr)
	}
}

func TestBuildConnectURL(t *testing.T) {
	lanIP := GetLocalLANIP()

	cases := []struct {
		listen string
		want   string
	}{
		{"0.0.0.0:9090", "http://" + lanIP + ":9090/mcp"},
		{":9090", "http://" + lanIP + ":9090/mcp"},
		{"[::]:9090", "http://" + lanIP + ":9090/mcp"},
		{"127.0.0.1:8080", "http://127.0.0.1:8080/mcp"},
		{"192.168.1.50:9095", "http://192.168.1.50:9095/mcp"},
	}
	for _, tc := range cases {
		got := BuildConnectURL(tc.listen)
		if got != tc.want {
			t.Errorf("BuildConnectURL(%q) = %q, want %q", tc.listen, got, tc.want)
		}
		if !strings.HasSuffix(got, "/mcp") {
			t.Errorf("BuildConnectURL(%q) missing /mcp suffix: %q", tc.listen, got)
		}
	}
}
