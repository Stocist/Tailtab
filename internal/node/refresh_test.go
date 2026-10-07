package node

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func TestPostSwitchRefreshCannotOverwriteNewerOfflineExitAndRoutes(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.hostname = "test-tailtab-edge"
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}, {ID: "pB"}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pB"), "nodeB"); err != nil {
		t.Fatal(err)
	}
	n.switchProfile = func(context.Context, ipn.ProfileID) error { return nil }
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	captured, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var statusCalls, profileCalls atomic.Int32
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		online := statusCalls.Add(1) == 1
		peers := map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): exitPeer("nodeB", "serverB", online, true),
		}
		if !online {
			routes := views.SliceOf([]netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")})
			peers[key.NewNode().Public()] = &ipnstate.PeerStatus{HostName: "router", Online: true, PrimaryRoutes: &routes}
		}
		return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "nodeB", Online: online}, Peer: peers}, nil
	}
	n.readProfiles = func(ctx context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		if profileCalls.Add(1) == 1 {
			close(captured)
			select {
			case <-release:
			case <-ctx.Done():
				return ipn.LoginProfile{}, nil, ctx.Err()
			}
		}
		return ipn.LoginProfile{ID: "pB"}, []ipn.LoginProfile{{ID: "pA"}, {ID: "pB"}}, nil
	}
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var switchErr error
	go func() { defer close(done); switchErr = n.SwitchAccount("pB") }()
	awaitSecuritySignal(t, captured)
	// The switch's earlier LocalAPI response is online; the newer bus refresh
	// observes an offline exit and a newly approved subnet in the same account.
	n.apply(context.Background(), ipn.Notify{SelfChange: &tailcfg.Node{StableID: "self"}})
	before := n.Status()
	if before.ExitNodeActive || !slices.Equal(before.SubnetRoutes, []string{"10.42.0.0/16"}) {
		t.Fatalf("newer refresh was not applied: %+v", before)
	}
	unblock()
	awaitSecuritySignal(t, done)
	if switchErr != nil {
		t.Fatal(switchErr)
	}
	if after := n.Status(); !after.equal(before) || after.Revision != before.Revision {
		t.Fatalf("older refresh overwrote newer routing or emitted another revision: before=%+v, after=%+v", before, after)
	}
}

func TestNewerFailedRefreshStillSupersedesAnOlderOnlineResponse(t *testing.T) {
	n := New(nil)
	n.st = Status{State: "Running", ExitNode: "exit", Accounts: []Account{{ID: "pA", Active: true}}}
	captured, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		if reads.Add(1) != 1 {
			return nil, context.DeadlineExceeded
		}
		return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "exit", Online: true}}, nil
	}
	n.readProfiles = func(ctx context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		close(captured)
		select {
		case <-release:
			return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}}, nil
		case <-ctx.Done():
			return ipn.LoginProfile{}, nil, ctx.Err()
		}
	}
	go func() { defer close(done); n.refresh(context.Background()) }()
	awaitSecuritySignal(t, captured)
	n.refresh(context.Background()) // Fails; it is not permission to revive an older result.
	close(release)
	awaitSecuritySignal(t, done)
	if st := n.Status(); st.ExitNodeActive || st.Revision != 0 {
		t.Fatalf("a failed newer refresh allowed the older online result to commit: %+v", st)
	}
}

func TestRoutingNotificationInvalidatesARefreshBeforeItsOwnReadStarts(t *testing.T) {
	stopped, releaseNotification := make(chan struct{}), make(chan struct{})
	var once sync.Once
	n := New(func(st Status) {
		if st.State == "Stopped" {
			once.Do(func() { close(stopped); <-releaseNotification })
		}
	})
	n.st = Status{State: "Running", ExitNode: "exit", Accounts: []Account{{ID: "pA", Active: true}}}
	captured, releaseRead, oldDone, notificationDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var statusCalls, profileCalls atomic.Int32
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		if statusCalls.Add(1) == 1 {
			return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "exit", Online: true}}, nil
		}
		return &ipnstate.Status{BackendState: "Stopped"}, nil
	}
	n.readProfiles = func(ctx context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		if profileCalls.Add(1) == 1 {
			close(captured)
			select {
			case <-releaseRead:
			case <-ctx.Done():
				return ipn.LoginProfile{}, nil, ctx.Err()
			}
		}
		return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}}, nil
	}
	var releaseOnce sync.Once
	defer func() { releaseOnce.Do(func() { close(releaseNotification) }) }()
	go func() { defer close(oldDone); n.refresh(context.Background()) }()
	awaitSecuritySignal(t, captured)
	go func() { defer close(notificationDone); n.apply(context.Background(), state(ipn.Stopped)) }()
	awaitSecuritySignal(t, stopped)
	close(releaseRead)
	awaitSecuritySignal(t, oldDone)
	if st := n.Status(); st.State != "Stopped" || st.ExitNodeActive {
		t.Errorf("older read overrode a newer notification while its callback was delayed: %+v", st)
	}
	releaseOnce.Do(func() { close(releaseNotification) })
	awaitSecuritySignal(t, notificationDone)
}

func TestSelectingExitReconcilesAnEarlyOnlineConfirmation(t *testing.T) {
	for _, prior := range []string{"", "old-exit"} {
		name := "from-none"
		if prior != "" {
			name = "from-another-exit"
		}
		t.Run(name, func(t *testing.T) {
			n := New(nil)
			n.dir = t.TempDir()
			n.st = Status{State: "Running", ExitNode: prior, ExitNodeActive: prior != "", Accounts: []Account{{ID: "pA", Active: true}}, ExitNodes: []ExitNode{{ID: "nodeA", Online: true}}}
			if err := writeStateFile(n.dir, exitNodeFileFor("pA"), prior); err != nil {
				t.Fatal(err)
			}
			n.update(func(*Status) {}) // Cache the previous confirmed intent.
			var reads int
			n.readStatus = func(context.Context) (*ipnstate.Status, error) {
				reads++
				if reads == 2 {
					if !n.exitMu.TryLock() {
						t.Fatal("post-commit reconciliation retained exitMu and could deadlock restoration")
					}
					n.exitMu.Unlock()
				}
				return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "nodeA", Online: true}, Peer: map[key.NodePublic]*ipnstate.PeerStatus{
					key.NewNode().Public(): exitPeer("nodeA", "serverA", true, true),
				}}, nil
			}
			n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
				return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}}, nil
			}
			n.editPrefs = func(ctx context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
				prefs := mp.Prefs.View()
				n.apply(ctx, ipn.Notify{Prefs: &prefs}) // Delivered before the edit returns.
				return &mp.Prefs, nil
			}
			if err := n.SetExitNode("nodeA"); err != nil {
				t.Fatal(err)
			}
			if st := n.Status(); st.ExitNode != "nodeA" || !st.ExitNodeActive {
				t.Fatalf("successful selection lost its early authoritative confirmation: %+v", st)
			}
			if reads != 2 {
				t.Fatalf("status reads = %d, want the early bus read and post-commit reconciliation", reads)
			}
		})
	}
}
