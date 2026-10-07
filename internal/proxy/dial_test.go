package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/net/tsdial"
)

func TestRealTailscalePlannerCannotFallBackToSystemAfterRouteLoss(t *testing.T) {
	var routePresent atomic.Bool
	routePresent.Store(true)
	d := &tsdial.Dialer{}
	d.SetRoutes(nil, []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")})
	d.UseNetstackForIP = func(netip.Addr) bool { return routePresent.Swap(false) }
	var systemCalls, stackCalls atomic.Int32
	d.SetSystemDialerForTest(func(context.Context, string, string) (net.Conn, error) { systemCalls.Add(1); return nil, net.ErrClosed })
	d.NetstackDialTCP = func(_ context.Context, dst netip.AddrPort) (net.Conn, error) {
		stackCalls.Add(1)
		if dst.String() != "100.64.0.1:443" {
			t.Errorf("unverified stack destination: %v", dst)
		}
		return nil, net.ErrClosed // No route remains, so the stack fails closed.
	}
	s := &Server{}
	_, err := dialThroughNetstack(context.Background(), d, "tcp", "100.64.0.1:443", s.allow)
	if !errors.Is(err, net.ErrClosed) || stackCalls.Load() != 1 || systemCalls.Load() != 0 {
		t.Fatalf("route loss escaped the netstack: err=%v stack=%d system=%d", err, stackCalls.Load(), systemCalls.Load())
	}
	// Control: the upstream general-purpose dialer would now use its system
	// path. The trap proves this without opening an actual OS connection.
	_, _ = d.UserDial(context.Background(), "tcp", "100.64.0.1:443")
	if systemCalls.Load() != 1 {
		t.Fatal("system fallback trap was not armed")
	}
}

func TestVerifiedDialRejectsSystemFallbackAndResolvedPrivateAddresses(t *testing.T) {
	for _, tc := range []struct {
		name, ip string
		via      bool
	}{
		{"no-tailnet-route", "203.0.113.1:443", false},
		{"DNS-to-loopback", "127.0.0.1:443", true},
		{"DNS-to-private-LAN", "192.168.1.1:443", true},
		{"DNS-to-metadata", "169.254.169.254:80", true},
		{"mapped-loopback", "[::ffff:127.0.0.1]:443", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{exitActive: true}
			plan := func(context.Context, string, string) (netip.AddrPort, bool, error) {
				return netip.MustParseAddrPort(tc.ip), tc.via, nil
			}
			_, err := verifiedDial(context.Background(), "tcp", "public.example:443", plan, s.allow, func(context.Context, string, netip.AddrPort) (net.Conn, error) {
				t.Error("forbidden resolved destination reached a dialer")
				return nil, errors.New("unexpected dial")
			})
			if !errors.Is(err, ErrNotTailnet) {
				t.Fatalf("error = %v, want a guard refusal", err)
			}
		})
	}
}

func TestVerifiedDialPinsTheResolvedAddressAndRechecksPolicy(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		s := &Server{exitActive: true}
		calls := 0
		plan := func(_ context.Context, _, addr string) (netip.AddrPort, bool, error) {
			if addr != "public.example:443" {
				t.Errorf("plan address = %q", addr)
			}
			if revoke {
				s.SetExitActive(false)
			}
			return netip.MustParseAddrPort("203.0.113.1:443"), true, nil
		}
		_, err := verifiedDial(context.Background(), "tcp4", "public.example:443", plan, s.allow, func(_ context.Context, _ string, dst netip.AddrPort) (net.Conn, error) {
			calls++
			if dst.String() != "203.0.113.1:443" {
				t.Errorf("unpinned destination: %v", dst)
			}
			return nil, net.ErrClosed
		})
		if revoke && (calls != 0 || !errors.Is(err, ErrNotTailnet)) {
			t.Fatalf("policy changed during DNS, but dial continued: %v, calls=%d", err, calls)
		}
		if !revoke && (calls != 1 || !errors.Is(err, net.ErrClosed)) {
			t.Fatalf("verified destination was not dialed: %v, calls=%d", err, calls)
		}
	}
}

func TestVerifiedDialAllowsRoutedPrivateDestination(t *testing.T) {
	s := &Server{routes: []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}}
	plan := func(context.Context, string, string) (netip.AddrPort, bool, error) {
		return netip.MustParseAddrPort("10.42.7.1:80"), true, nil
	}
	called := false
	_, err := verifiedDial(context.Background(), "tcp4", "wiki:80", plan, s.allow, func(context.Context, string, netip.AddrPort) (net.Conn, error) {
		called = true
		return nil, net.ErrClosed
	})
	if !called || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("approved subnet refused: %v", err)
	}
}

func TestVerifiedDialPreservesDualStackFallbackAndCancelsLoser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := &Server{exitActive: true}
	plan := func(_ context.Context, network, _ string) (netip.AddrPort, bool, error) {
		if network == "tcp4" {
			return netip.MustParseAddrPort("203.0.113.1:443"), true, nil
		}
		return netip.MustParseAddrPort("[2001:db8::1]:443"), true, nil
	}
	closed := make(chan struct{})
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	conn, err := verifiedDial(ctx, "tcp", "public.example:443", plan, s.allow, func(ctx context.Context, network string, _ netip.AddrPort) (net.Conn, error) {
		if network == "tcp4" {
			<-ctx.Done()
			close(closed)
			return nil, ctx.Err()
		}
		return a, nil
	})
	if err != nil || conn != a {
		t.Fatalf("v6 fallback failed: %v", err)
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("loser did not cancel")
	}
}

type trackedDialConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *trackedDialConn) Close() error { c.once.Do(func() { close(c.closed) }); return c.Conn.Close() }

func TestVerifiedDialClosesALateSuccessfulLoser(t *testing.T) {
	s := &Server{exitActive: true}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v4, peer4 := net.Pipe()
	defer peer4.Close()
	v6, peer6 := net.Pipe()
	defer peer6.Close()
	defer v6.Close()
	loser := &trackedDialConn{Conn: v4, closed: make(chan struct{})}
	defer loser.Close()
	plan := func(_ context.Context, network, _ string) (netip.AddrPort, bool, error) {
		if network == "tcp4" {
			return netip.MustParseAddrPort("203.0.113.1:443"), true, nil
		}
		return netip.MustParseAddrPort("[2001:db8::1]:443"), true, nil
	}
	got, err := verifiedDial(ctx, "tcp", "public.example:443", plan, s.allow, func(ctx context.Context, network string, _ netip.AddrPort) (net.Conn, error) {
		if network == "tcp4" {
			<-ctx.Done()
			return loser, nil
		}
		return v6, nil
	})
	if err != nil || got != v6 {
		t.Fatalf("winner = %v, error = %v", got, err)
	}
	select {
	case <-loser.closed:
	case <-ctx.Done():
		t.Fatal("late successful loser leaked a connection")
	}
}

func TestVerifiedDialEarlyFailureStartsOtherFamily(t *testing.T) {
	s := &Server{exitActive: true}
	var attempts atomic.Int32
	plan := func(_ context.Context, network, _ string) (netip.AddrPort, bool, error) {
		attempts.Add(1)
		if network == "tcp4" {
			return netip.AddrPort{}, false, errors.New("no IPv4 result")
		}
		return netip.MustParseAddrPort("[2001:db8::1]:443"), true, nil
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	conn, err := verifiedDial(context.Background(), "tcp", "public.example:443", plan, s.allow, func(context.Context, string, netip.AddrPort) (net.Conn, error) { return a, nil })
	if err != nil || conn != a || attempts.Load() != 2 {
		t.Fatalf("single-family fallback failed: %v", err)
	}
}
