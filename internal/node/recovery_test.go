package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

func TestSwitchCannotReuseIdentityLearnedDuringTransition(t *testing.T) {
	for _, failSwitch := range []bool{false, true} {
		n := New(nil)
		n.dir, n.hostname = t.TempDir(), "test-tailtab-edge"
		n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}, {ID: "pB"}}}
		if err := writeStateFile(n.dir, exitNodeFileFor("pB"), "exitB"); err != nil {
			t.Fatal(err)
		}
		current, failRead := ipn.ProfileID("pA"), false
		n.readStatus = func(context.Context) (*ipnstate.Status, error) { return &ipnstate.Status{BackendState: "Running"}, nil }
		n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
			if failRead {
				return ipn.LoginProfile{}, nil, context.DeadlineExceeded
			}
			return ipn.LoginProfile{ID: current}, []ipn.LoginProfile{{ID: "pA"}, {ID: "pB"}}, nil
		}
		n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
		n.switchProfile = func(ctx context.Context, id ipn.ProfileID) error {
			n.apply(ctx, state(ipn.Running)) // Old profile answers during the call.
			failRead = true
			if failSwitch {
				return context.DeadlineExceeded
			}
			current = id
			return nil
		}
		err := n.SwitchAccount("pB")
		if (err != nil) != failSwitch {
			t.Fatalf("switch error = %v", err)
		}
		n.apply(context.Background(), state(ipn.Running))
		if st := n.Status(); st.State != "Starting" || activeAccountID(st.Accounts) != "" || st.ExitNodeActive {
			t.Fatalf("unconfirmed identity escaped after switch: %+v", st)
		}
		failRead = false
		n.RefreshStatus() // Same recovery path as the browser heartbeat.
		wantExit := "exitB"
		if failSwitch {
			wantExit = ""
		}
		if st := n.Status(); st.State != "Running" || activeAccountID(st.Accounts) != string(current) || st.ExitNode != wantExit || st.ExitNodeActive {
			t.Fatalf("fresh identity did not recover safely: %+v", st)
		}
	}
}

type watchTestTransport func(*http.Request) (*http.Response, error)

func (f watchTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testWatcher(t *testing.T, ctx context.Context, body io.ReadCloser) *local.IPNBusWatcher {
	t.Helper()
	lc := &local.Client{OmitAuth: true, Transport: watchTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body, Request: r}, nil
	})}
	w, err := lc.WatchIPNBus(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestMonitorLossBlocksRefreshesUntilFreshWatchState(t *testing.T) {
	n := New(nil)
	n.st = Status{State: "Running", ExitNode: "exitA", ExitNodeActive: true, Accounts: []Account{{ID: "pA", Active: true}}}
	n.watch(context.Background(), testWatcher(t, context.Background(), io.NopCloser(strings.NewReader(""))))
	if st := n.Status(); st.State != "Disconnected" || st.ExitNodeActive || st.Error == "" {
		t.Fatalf("monitor loss retained routing: %+v", st)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", ExitNodeStatus: &ipnstate.ExitNodeStatus{ID: "exitA", Online: true}}, nil
	}
	n.refresh(context.Background())
	if n.Status().State != "Disconnected" || n.Status().ExitNodeActive {
		t.Fatal("a command refresh reopened routing without monitoring")
	}
}

func TestMonitorRetriesClosesStreamsAndCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recovered := make(chan struct{})
	var once sync.Once
	n := New(func(st Status) {
		if st.State == "NeedsLogin" {
			once.Do(func() { close(recovered) })
		}
	})
	n.st = Status{State: "Running", ExitNode: "exitA", ExitNodeActive: true}
	n.watchRetry = time.Millisecond
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	var attempts atomic.Int32
	n.openWatch = func(ctx context.Context) (*local.IPNBusWatcher, error) {
		if attempts.Add(1) == 1 {
			return nil, context.DeadlineExceeded
		}
		return testWatcher(t, ctx, reader), nil
	}
	done := make(chan struct{})
	go func() { defer close(done); n.watch(ctx, testWatcher(t, ctx, io.NopCloser(strings.NewReader("")))) }()
	needsLogin := ipn.NeedsLogin
	if err := json.NewEncoder(writer).Encode(ipn.Notify{State: &needsLogin}); err != nil {
		t.Fatal(err)
	}
	awaitSecuritySignal(t, recovered)
	if attempts.Load() != 2 || n.Status().Error != "" || n.Status().ExitNodeActive {
		t.Fatalf("watch recovery = %+v, attempts=%d", n.Status(), attempts.Load())
	}
	cancel()
	writer.Close()
	awaitSecuritySignal(t, done)
}

func TestWatchRetryWaitIsCancelledPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	n := New(nil)
	n.watchRetry = time.Hour
	n.openWatch = func(context.Context) (*local.IPNBusWatcher, error) {
		t.Error("cancelled retry contacted LocalAPI")
		return nil, context.Canceled
	}
	n.onChange = func(Status) { cancel() }
	done := make(chan struct{})
	go func() { defer close(done); n.watch(ctx, testWatcher(t, ctx, io.NopCloser(strings.NewReader("")))) }()
	awaitSecuritySignal(t, done)
}
