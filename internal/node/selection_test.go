package node

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

func selectionTestNode(t *testing.T) *Node {
	t.Helper()
	n := New(nil)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}}, ExitNodes: []ExitNode{{ID: "nodeA", Online: true}}}
	n.update(func(*Status) {})
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}}, nil
	}
	return n
}

func TestSelectionReconciliationFailureKeepsSavedIntentInactive(t *testing.T) {
	n := selectionTestNode(t)
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return nil, context.DeadlineExceeded }
	if err := n.SetExitNode("nodeA"); err != nil {
		t.Fatalf("the selection itself succeeded: %v", err)
	}
	if st := n.Status(); st.ExitNode != "nodeA" || st.ExitNodeActive || readStateFile(n.dir, exitNodeFileFor("pA")) != "nodeA" {
		t.Fatalf("an unconfirmed selection was lost or incorrectly marked active: %+v", st)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "nodeA", Online: true}}, nil
	}
	n.apply(context.Background(), ipn.Notify{SelfChange: &tailcfg.Node{StableID: "self"}})
	if st := n.Status(); st.ExitNode != "nodeA" || !st.ExitNodeActive {
		t.Fatalf("later authoritative confirmation failed to recover routing: %+v", st)
	}
}

func TestSelectionReconciliationRequiresTheSelectedOnlineExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit *ipnstate.ExitNodeStatus
	}{
		{"missing", nil},
		{"offline", &ipnstate.ExitNodeStatus{ID: "nodeA", Online: false}},
		{"other-online-exit", &ipnstate.ExitNodeStatus{ID: "other", Online: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := selectionTestNode(t)
			n.readStatus = func(context.Context) (*ipnstate.Status, error) {
				return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: tc.exit}, nil
			}
			if err := n.SetExitNode("nodeA"); err != nil {
				t.Fatal(err)
			}
			if st := n.Status(); st.ExitNode != "nodeA" || st.ExitNodeActive {
				t.Fatalf("unrelated or inactive backend status widened the selection: %+v", st)
			}
		})
	}
}

func TestFailedSelectionDoesNotRunSuccessReconciliation(t *testing.T) {
	for _, failure := range []string{"edit", "save"} {
		t.Run(failure, func(t *testing.T) {
			n := selectionTestNode(t)
			if failure == "edit" {
				n.editPrefs = func(context.Context, *ipn.MaskedPrefs) (*ipn.Prefs, error) { return nil, context.DeadlineExceeded }
			} else if err := os.Mkdir(filepath.Join(n.dir, exitNodeFileFor("pA")), 0o700); err != nil {
				t.Fatal(err)
			}
			reads := 0
			n.readStatus = func(context.Context) (*ipnstate.Status, error) {
				reads++
				return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "nodeA", Online: true}}, nil
			}
			if err := n.SetExitNode("nodeA"); err == nil {
				t.Fatal("the failed selection was reported as successful")
			}
			if reads != 0 || n.Status().ExitNode != "" || n.Status().ExitNodeActive {
				t.Fatalf("a failed selection was reconciled as success: reads=%d, status=%+v", reads, n.Status())
			}
		})
	}
}

func TestConcurrentClearSupersedesPostSelectionReconciliation(t *testing.T) {
	n := selectionTestNode(t)
	captured, release, selected := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var statusCalls, profileCalls atomic.Int32
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		if statusCalls.Add(1) == 1 {
			return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "nodeA", Online: true}}, nil
		}
		return &ipnstate.Status{BackendState: "Running"}, nil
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
		return ipn.LoginProfile{ID: "pA"}, []ipn.LoginProfile{{ID: "pA"}}, nil
	}
	var selectErr error
	go func() { defer close(selected); selectErr = n.SetExitNode("nodeA") }()
	awaitSecuritySignal(t, captured)
	if err := n.SetExitNode(""); err != nil {
		close(release)
		t.Fatal(err)
	}
	cleared := n.Status()
	close(release)
	awaitSecuritySignal(t, selected)
	if selectErr != nil {
		t.Fatal(selectErr)
	}
	if st := n.Status(); st.ExitNode != "" || st.ExitNodeActive || !st.equal(cleared) || st.Revision != cleared.Revision {
		t.Fatalf("the delayed online selection result undid the newer None: %+v", st)
	}
	if readStateFile(n.dir, exitNodeFileFor("pA")) != "" {
		t.Fatal("the cleared selection was resurrected on disk")
	}
}
