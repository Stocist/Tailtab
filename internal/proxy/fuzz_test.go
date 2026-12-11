package proxy

import (
	"encoding/base64"
	"net/netip"
	"strings"
	"testing"
)

func FuzzProxyAuthorization(f *testing.F) {
	for _, header := range []string{"", testAuthHeader, "Basic %%%%", "Bearer token", "Basic " + base64.StdEncoding.EncodeToString([]byte("tailtab:wrong")), "basic " + base64.StdEncoding.EncodeToString([]byte("other:"+testToken))} {
		f.Add(header)
	}
	s := &Server{token: testToken}
	f.Fuzz(func(t *testing.T, header string) {
		if len(header) > 4096 {
			t.Skip()
		}
		user, pass, ok := basicProxyAuth(header)
		want := ok && user == User && pass == testToken
		if s.authorized(header) != want {
			t.Fatal("malformed or mismatched credentials crossed the authentication boundary")
		}
	})
}

func FuzzDestinationGuard(f *testing.F) {
	for _, host := range []string{"127.0.0.1", "[::1]", "::ffff:7f00:1", "169.254.169.254", "fe80::1%en0", "100.64.0.1", "fd7a:115c:a1e0::1", "192.168.50.10", "fd00:42::10", "8.8.8.8", "wiki", "evil.ts.net", "2130706433", "0x7f000001"} {
		f.Add(host)
	}
	routes := []netip.Prefix{
		netip.MustParsePrefix("192.168.50.0/24"),
		netip.MustParsePrefix("fd00:42::/64"),
		// Hostile advertisements must never override local-address checks.
		netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("fe80::/10"),
	}
	f.Fuzz(func(t *testing.T, host string) {
		if len(host) > 1024 {
			t.Skip()
		}
		splitErr := allowTailnetHost(host, "corp.example.com", routes)
		exitErr := allowExitHost(host, routes)
		h := strings.ToLower(strings.TrimSuffix(host, "."))
		h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
		ip, err := netip.ParseAddr(h)
		if err != nil {
			return // Name policy is covered by the shared browser/host fixtures.
		}
		if ip.Zone() != "" {
			if splitErr == nil || exitErr == nil {
				t.Fatal("a zoned address bypassed the guard")
			}
			return
		}
		ip = ip.Unmap()
		if isLocalOnly(ip) && (splitErr == nil || exitErr == nil) {
			t.Fatal("a local-only address bypassed the guard through a hostile route")
		}
		inTailnet := tailscaleV4.Contains(ip) || tailscaleV6.Contains(ip) || inRoutes(ip, routes)
		if splitErr == nil && !inTailnet {
			t.Fatal("split mode admitted an address outside the tailnet routes")
		}
		if exitErr == nil && isPrivate(ip) && !inTailnet {
			t.Fatal("exit mode admitted private address space without an approved route")
		}
	})
}
