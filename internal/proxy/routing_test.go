package proxy

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
)

func TestSetRoutingPublishesValidatedIndependentSnapshot(t *testing.T) {
	p := &Server{}
	routes := []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}
	p.SetRouting(".corp.example.com.", true, routes, true)
	routes[0] = netip.MustParsePrefix("10.43.0.0/16")
	if !p.ExitActive() || p.MagicDNSSuffix() != "corp.example.com" ||
		!slices.Equal(p.SubnetRoutes(), []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}) {
		t.Fatal("guard snapshot was not normalized or shared the caller's routes")
	}
	if p.allow("10.42.7.1") != nil || p.allow("10.43.7.1") == nil {
		t.Fatal("caller mutation changed the route boundary")
	}
	p.SetRouting("com", false, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, true)
	if p.ExitActive() || p.MagicDNSSuffix() != "" || p.allow("github.com") == nil || p.allow("127.0.0.1") == nil {
		t.Fatal("replacement guard failed to close exit mode or admitted a hostile suffix/route")
	}
	var absent *Server
	absent.SetRouting("corp.example.com", false, nil, false) // Pre-listener callbacks are safe.
}

func TestUnconfirmedRoutingBlocksEveryNewDial(t *testing.T) {
	p := &Server{}
	p.SetRouting("corp.example.com", true, []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}, false)
	for _, host := range []string{"wiki", "100.64.0.1", "10.42.7.1", "public.example"} {
		if p.allow(host) == nil {
			t.Errorf("unconfirmed routing admitted %s", host)
		}
	}
	if p.ExitActive() {
		t.Fatal("an unconfirmed node retained its active guard")
	}
	p.SetRouting("corp.example.com", true, nil, true)
	if p.allow("public.example") != nil {
		t.Fatal("confirmed routing did not recover")
	}
}

func TestConcurrentRoutingSnapshotsNeverExposeMixedGuardFields(t *testing.T) {
	p := &Server{}
	p.SetRouting("tail0.example.com", false, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16")}, true)
	const count = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			for j := 0; j < 32; j++ {
				p.SetRouting(fmt.Sprintf("tail%d.example.com", i), i%2 != 0, []netip.Prefix{netip.MustParsePrefix(fmt.Sprintf("10.%d.0.0/16", i))}, true)
				p.mu.Lock()
				suffix, active, routes := p.suffix, p.exitActive, p.routes
				p.mu.Unlock()
				var revision int
				if _, err := fmt.Sscanf(suffix, "tail%d.example.com", &revision); err != nil {
					t.Error(err)
					return
				}
				if active != (revision%2 != 0) || len(routes) != 1 || routes[0].String() != fmt.Sprintf("10.%d.0.0/16", revision) {
					t.Errorf("mixed guard snapshot: suffix=%s active=%v routes=%v", suffix, active, routes)
					return
				}
				// Serving code must tolerate concurrent replacement too.
				if p.allow("127.0.0.1") == nil {
					t.Error("a concurrent update admitted loopback")
					return
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
}
