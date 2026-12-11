package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"tailscale.com/net/tsdial"
)

func dialThroughNetstack(ctx context.Context, d *tsdial.Dialer, network, addr string, allow func(string) error) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return verifiedDial(ctx, network, addr, d.UserDialPlan, allow, func(ctx context.Context, network string, dst netip.AddrPort) (net.Conn, error) {
		if strings.HasPrefix(network, "tcp") && d.NetstackDialTCP != nil {
			return d.NetstackDialTCP(ctx, dst)
		}
		if strings.HasPrefix(network, "udp") && d.NetstackDialUDP != nil {
			return d.NetstackDialUDP(ctx, dst)
		}
		return nil, errors.New("tailtab: the node has no userspace dialer")
	})
}

type routePlan func(context.Context, string, string) (netip.AddrPort, bool, error)
type stackDial func(context.Context, string, netip.AddrPort) (net.Conn, error)

// verifiedDial never passes a name to the final network boundary. Each family
// is resolved and checked independently; a private/rebound or non-tailnet IP
// cannot borrow a public hostname's permission. TCP races v4/v6 so restricting
// dialing to verified IPs does not break single-family exit-node egress.
func verifiedDial(ctx context.Context, network, addr string, plan routePlan, allow func(string) error, dial stackDial) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6", "udp", "udp4", "udp6":
	default:
		return nil, fmt.Errorf("tailtab: unsupported proxy network %q", network)
	}
	if err := allow(hostOnly(addr)); err != nil {
		return nil, err
	}
	// Keep the original-host guard (especially its zone/local-address checks),
	// then normalize mapped literals so the planner sees the IPv4 route table.
	// Names are untouched, and the verified result is still checked below.
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if ip, err := netip.ParseAddr(host); err == nil && ip.Is4In6() {
			addr = net.JoinHostPort(ip.Unmap().String(), port)
		}
	}
	attempt := func(ctx context.Context, family string) (net.Conn, error) {
		ipp, via, err := plan(ctx, family, addr)
		if err != nil {
			return nil, err
		}
		if !ipp.IsValid() || !via {
			return nil, fmt.Errorf("%w: destination has no Tailscale route", ErrNotTailnet)
		}
		if err := allow(ipp.Addr().String()); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return dial(ctx, family, ipp)
	}
	if _, err := netip.ParseAddr(strings.Trim(hostOnly(addr), "[]")); err == nil || network != "tcp" {
		return attempt(ctx, network)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, 2)
	startFallback := make(chan struct{})
	go func() {
		c, err := attempt(ctx, "tcp4")
		if err != nil {
			close(startFallback)
		}
		results <- result{c, err}
	}()
	go func() {
		timer := time.NewTimer(300 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-startFallback:
		case <-timer.C:
		case <-ctx.Done():
			results <- result{err: ctx.Err()}
			return
		}
		c, err := attempt(ctx, "tcp6")
		results <- result{c, err}
	}()
	remaining := 2
	// Cancel and close every losing connection, including a simultaneous win.
	defer func() {
		cancel()
		if remaining > 0 {
			go func(count int) {
				for i := 0; i < count; i++ {
					r := <-results
					if r.conn != nil {
						r.conn.Close()
					}
				}
			}(remaining)
		}
	}()
	var failures []error
	for remaining > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-results:
			remaining--
			if r.err == nil {
				return r.conn, nil
			}
			if r.conn != nil {
				r.conn.Close()
			}
			failures = append(failures, r.err)
		}
	}
	return nil, errors.Join(failures...)
}
