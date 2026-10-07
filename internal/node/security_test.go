package node

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

func awaitSecuritySignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent security regression")
	}
}

func TestStatusRevisionsOrderChangedSnapshotsWithoutNotifyingOnNoOps(t *testing.T) {
	var seen []Status
	n := New(func(st Status) { seen = append(seen, st) })
	if n.update(func(*Status) {}) || n.Status().Revision != 0 {
		t.Fatal("an initial no-op advanced the revision")
	}
	n.update(func(st *Status) { st.State = "Running" })
	if n.update(func(st *Status) { st.State = "Running" }) || n.Status().Revision != 1 {
		t.Fatal("a duplicate status advanced the revision or notified")
	}
	n.update(func(st *Status) { st.ExitNodeActive = true })
	n.update(func(st *Status) { st.ExitNodeActive = false })
	if len(seen) != 3 || n.Status().Revision != 3 {
		t.Fatalf("changed snapshots were not revisioned correctly: %+v", seen)
	}
	for i, st := range seen {
		if st.Revision != uint64(i+1) {
			t.Fatalf("snapshot %d has revision %d", i, st.Revision)
		}
	}
}

func TestDelayedRefreshCannotUndoAccountSwitch(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.hostname = "test-tailtab-edge"
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}, {ID: "pB"}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pB"), "nodeB"); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var statusCalls, profileCalls atomic.Int32
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		if statusCalls.Add(1) == 1 {
			return &ipnstate.Status{BackendState: "Running", MagicDNSSuffix: "old.example.com"}, nil
		}
		return &ipnstate.Status{BackendState: "Running", MagicDNSSuffix: "new.example.com", Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): exitPeer("nodeB", "serverB", true, true),
		}}, nil
	}
	n.readProfiles = func(ctx context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		if profileCalls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
				return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}, {ID: "pB"}}, nil
			case <-ctx.Done():
				return ipn.LoginProfile{}, nil, ctx.Err()
			}
		}
		return ipn.LoginProfile{ID: "pB"}, []ipn.LoginProfile{{ID: "pA"}, {ID: "pB"}}, nil
	}
	n.switchProfile = func(context.Context, ipn.ProfileID) error { return nil }
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	go func() { defer close(done); n.refresh(context.Background()) }()
	awaitSecuritySignal(t, started)
	if err := n.SwitchAccount("pB"); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	awaitSecuritySignal(t, done)
	st := n.Status()
	if activeAccountID(st.Accounts) != "pB" || st.ExitNode != "nodeB" || st.Tailnet != "new.example.com" {
		t.Fatalf("a delayed old-account response overwrote the new routing intent: %+v", st)
	}
}

func TestStalePrefsCannotResurrectAnExplicitlyClearedExit(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	if err := n.SetExitNode(""); err != nil {
		t.Fatal(err)
	}
	old := (&ipn.Prefs{ExitNodeID: "nodeA"}).View()
	n.apply(context.Background(), ipn.Notify{Prefs: &old})
	if st := n.Status(); st.ExitNode != "" || st.ExitNodeActive {
		t.Fatalf("a delayed prefs event resurrected None: %+v", st)
	}
}

func TestStalePrefsCannotReplaceAnExplicitExitSelection(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}}, ExitNodes: []ExitNode{{ID: "nodeB"}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	if err := n.SetExitNode("nodeB"); err != nil {
		t.Fatal(err)
	}
	old := (&ipn.Prefs{ExitNodeID: "nodeA"}).View()
	n.apply(context.Background(), ipn.Notify{Prefs: &old})
	if st := n.Status(); st.ExitNode != "nodeB" || st.ExitNodeActive {
		t.Fatalf("a delayed prefs event replaced the confirmed selection: %+v", st)
	}
}

func TestUnreadableExitSelectionNeverBecomesNone(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st.Accounts = []Account{{ID: "pA", Active: true}}
	path := filepath.Join(n.dir, exitNodeFileFor("pA"))
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return &ipnstate.Status{BackendState: "Running"}, nil }
	n.refresh(context.Background())
	if st := n.Status(); st.State != "Starting" || st.Error != exitStateReadError {
		t.Fatalf("an unreadable exit file was silently interpreted as None: %+v", st)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.refresh(context.Background())
	if st := n.Status(); st.State != "Running" || st.ExitNode != "nodeA" || st.ExitNodeActive || st.Error != "" {
		t.Fatalf("the recovered selection was not reported safely: %+v", st)
	}
}

func TestMissingExitFileRecordsNoneForTheActiveAccount(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pB", Active: true}}}
	n.update(func(*Status) {})
	old := (&ipn.Prefs{ExitNodeID: "nodeA"}).View()
	n.apply(context.Background(), ipn.Notify{Prefs: &old})
	if st := n.Status(); st.ExitNode != "" || st.ExitNodeActive {
		t.Fatalf("another account's old prefs replaced this account's empty intent: %+v", st)
	}
}

func TestConcurrentClearWinsOverQueuedExitRestore(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	started, release, clearDone, restoreDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var edits atomic.Int32
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		edits.Add(1)
		if mp.Prefs.ExitNodeID == "" {
			close(started)
			<-release
		}
		return &mp.Prefs, nil
	}
	var clearErr error
	go func() { defer close(clearDone); clearErr = n.SetExitNode("") }()
	awaitSecuritySignal(t, started)
	go func() { defer close(restoreDone); n.restoreExitNode(context.Background(), "pA", "nodeA") }()
	close(release)
	awaitSecuritySignal(t, clearDone)
	awaitSecuritySignal(t, restoreDone)
	if clearErr != nil || edits.Load() != 1 || n.Status().ExitNode != "" {
		t.Fatalf("queued restore undid the concurrent clear: error=%v, edits=%d, status=%+v", clearErr, edits.Load(), n.Status())
	}
}
