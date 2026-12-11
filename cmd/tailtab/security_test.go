package main

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Stocist/tailtab/internal/node"
	"github.com/Stocist/tailtab/internal/proxy"
)

func TestConcurrentStatusCallbacksKeepNewestGuardRevision(t *testing.T) {
	p := &proxy.Server{}
	b := &nodeBackend{h: &host{}, node: node.New(nil), proxy: p}
	const count = 128
	start := make(chan struct{})
	var wg sync.WaitGroup
	for revision := uint64(1); revision <= count; revision++ {
		wg.Add(1)
		go func(revision uint64) {
			defer wg.Done()
			<-start
			b.statusChanged(node.Status{
				Revision: revision, State: "Running", ExitNodeActive: revision%2 != 0,
				Tailnet:      fmt.Sprintf("tail%d.example.com", revision),
				SubnetRoutes: []string{fmt.Sprintf("10.%d.0.0/16", revision)},
			})
		}(revision)
	}
	close(start)
	wg.Wait()
	if b.appliedStatus.Revision != count || p.ExitActive() || p.MagicDNSSuffix() != "tail128.example.com" ||
		!slices.Equal(p.SubnetRoutes(), []netip.Prefix{netip.MustParsePrefix("10.128.0.0/16")}) {
		t.Fatalf("concurrent callbacks left a stale/mixed guard: revision=%d, exitActive=%v, suffix=%q, routes=%v", b.appliedStatus.Revision, p.ExitActive(), p.MagicDNSSuffix(), p.SubnetRoutes())
	}
}

func TestOlderStatusCallbackCannotRestoreProxyGuard(t *testing.T) {
	// Use the actual callback and guard state, without opening a listener or
	// claiming that traffic leakage has been demonstrated.
	p := &proxy.Server{}
	b := &nodeBackend{h: &host{}, node: node.New(nil), proxy: p}
	older := node.Status{Revision: 1, State: "Running", Tailnet: "old.example.com", ExitNodeActive: true, SubnetRoutes: []string{"10.41.0.0/16"}}
	newer := node.Status{Revision: 2, State: "Running", Tailnet: "new.example.com", ExitNodeActive: false, SubnetRoutes: []string{"10.42.0.0/16"}}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(entered)
		<-release // An older Node.onChange delivery is delayed before the adapter.
		b.statusChanged(older)
	}()
	<-entered
	b.statusChanged(newer)
	if p.ExitActive() {
		close(release)
		t.Fatal("newer inactive status did not close the guard")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delayed callback")
	}
	if p.ExitActive() || p.MagicDNSSuffix() != "new.example.com" || !slices.Equal(p.SubnetRoutes(), []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}) {
		t.Fatalf("older callback restored stale guard state: exitActive=%v, suffix=%q, routes=%v", p.ExitActive(), p.MagicDNSSuffix(), p.SubnetRoutes())
	}
}
