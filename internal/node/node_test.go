package node

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"tailscale.com/health"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsconst"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

func newTestNode(t *testing.T) (*Node, *int, *[]Status) {
	t.Helper()
	var mu sync.Mutex
	logins := 0
	var seen []Status
	n := New(func(st Status) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, st)
	})
	n.startLogin = func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		logins++
		return nil
	}
	return n, &logins, &seen
}

func state(s ipn.State) ipn.Notify { return ipn.Notify{State: &s} }

func TestLoginIsRequestedOncePerEpisode(t *testing.T) {
	n, logins, _ := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	if *logins != 1 {
		t.Fatalf("NeedsLogin asked for %d login URLs, want 1", *logins)
	}

	// Unrate-limited duplicate notifications must not create login sessions.
	for i := 0; i < 5; i++ {
		n.apply(ctx, state(ipn.NeedsLogin))
		n.apply(ctx, ipn.Notify{})
	}
	if *logins != 1 {
		t.Errorf("repeated notifications asked for %d login URLs, want 1", *logins)
	}

	url := "https://login.tailscale.com/a/deadbeef"
	n.apply(ctx, ipn.Notify{BrowseToURL: &url})
	if got := n.Status().AuthURL; got != url {
		t.Errorf("AuthURL = %q, want %q", got, url)
	}
	n.apply(ctx, state(ipn.NeedsLogin))
	if *logins != 1 {
		t.Errorf("after the URL arrived, %d login URLs were requested, want 1", *logins)
	}
}

func TestLoginIsRequestedAgainForANewEpisode(t *testing.T) {
	n, logins, _ := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	url := "https://login.tailscale.com/a/first"
	n.apply(ctx, ipn.Notify{BrowseToURL: &url})

	n.apply(ctx, state(ipn.Running))
	if got := n.Status().AuthURL; got != "" {
		t.Errorf("AuthURL = %q after Running, want it cleared", got)
	}
	n.apply(ctx, state(ipn.NeedsLogin))
	if *logins != 2 {
		t.Errorf("the second episode asked for %d login URLs in total, want 2", *logins)
	}
}

func TestFailedLoginRequestIsRetried(t *testing.T) {
	n, _, _ := newTestNode(t)
	calls := 0
	n.startLogin = func(context.Context) error {
		calls++
		if calls == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	// A failed request must not latch the per-episode guard.
	n.apply(ctx, state(ipn.Starting))
	n.apply(ctx, state(ipn.NeedsLogin))
	if calls != 2 {
		t.Errorf("login was attempted %d times, want 2", calls)
	}
}

func TestStatusIsPushedOnlyWhenItChanges(t *testing.T) {
	n, _, seen := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	n.apply(ctx, state(ipn.NeedsLogin))
	n.apply(ctx, ipn.Notify{})
	if len(*seen) != 1 {
		t.Errorf("pushed %d status events, want 1", len(*seen))
	}
	if (*seen)[0].State != "NeedsLogin" {
		t.Errorf("state = %q, want NeedsLogin", (*seen)[0].State)
	}
}

func TestApplyIPNStatusUsesTheMagicDNSName(t *testing.T) {
	var st Status
	applyIPNStatus(&st, &ipnstate.Status{
		BackendState:   ipn.Running.String(),
		MagicDNSSuffix: "legacy.ts.net",
		CurrentTailnet: &ipnstate.TailnetStatus{Name: "display name", MagicDNSSuffix: "tail4d5e6f.ts.net"},
		Self: &ipnstate.PeerStatus{
			HostName: "Laptop.local",
			DNSName:  "laptop-tailtab-zen.tail4d5e6f.ts.net.",
		},
	})
	if st.Tailnet != "tail4d5e6f.ts.net" {
		t.Errorf("Tailnet = %q, want the current tailnet's MagicDNS suffix", st.Tailnet)
	}
	if st.Hostname != "laptop-tailtab-zen" {
		t.Errorf("Hostname = %q, want laptop-tailtab-zen", st.Hostname)
	}
	if st.State != "Running" {
		t.Errorf("State = %q, want Running", st.State)
	}
}

// Self changes can alter routing data without a state transition and must refresh.
func TestSelfChangeRefreshesTheStatus(t *testing.T) {
	n, _, seen := newTestNode(t)
	ctx := context.Background()

	reads := 0
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		reads++
		return &ipnstate.Status{
			BackendState:   ipn.Running.String(),
			CurrentTailnet: &ipnstate.TailnetStatus{Name: "display name", MagicDNSSuffix: "my-tailnet.example.com"},
			Self: &ipnstate.PeerStatus{
				DNSName:      "laptop-tailtab-zen.my-tailnet.example.com.",
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.9")},
			},
		}, nil
	}

	n.apply(ctx, ipn.Notify{SelfChange: &tailcfg.Node{StableID: "nodeid-1"}})
	if reads != 1 {
		t.Fatalf("SelfChange caused %d status reads, want 1", reads)
	}
	st := n.Status()
	if st.Tailnet != "my-tailnet.example.com" {
		t.Errorf("Tailnet = %q, want the suffix from the refreshed status", st.Tailnet)
	}
	if st.SelfIP != "100.64.0.9" {
		t.Errorf("SelfIP = %q, want 100.64.0.9", st.SelfIP)
	}
	if st.Hostname != "laptop-tailtab-zen" {
		t.Errorf("Hostname = %q, want laptop-tailtab-zen", st.Hostname)
	}
	if len(*seen) == 0 {
		t.Fatal("the refreshed status was never pushed to the extension")
	}
	if last := (*seen)[len(*seen)-1]; last.Tailnet != "my-tailnet.example.com" {
		t.Errorf("the extension was pushed Tailnet %q", last.Tailnet)
	}

	pushes := len(*seen)
	n.apply(ctx, ipn.Notify{SelfChange: &tailcfg.Node{StableID: "nodeid-1"}})
	if reads != 2 {
		t.Errorf("the second SelfChange caused %d status reads in total, want 2", reads)
	}
	if len(*seen) != pushes {
		t.Errorf("an unchanged status was pushed to the extension again")
	}
}

func TestHostnameForIsSanitised(t *testing.T) {
	got := HostnameFor("zen")
	if !strings.HasSuffix(got, "-tailtab-zen") {
		t.Errorf("HostnameFor(zen) = %q, want a -tailtab-zen suffix", got)
	}
	for _, r := range got {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			t.Errorf("HostnameFor(zen) = %q contains %q, which is not safe for a machine name", got, r)
		}
	}
}

func TestStateDirIsPerProfile(t *testing.T) {
	a, err := StateDir("0f8fad5b-d9cb-469f-a165-70867728950e")
	if err != nil {
		t.Fatal(err)
	}
	b, err := StateDir("11111111-2222-4333-8444-555555555555")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two profiles resolved to one state directory; tsnet does not lock it")
	}
	if !strings.HasSuffix(a, filepath.Join("tailtab", "0f8fad5b-d9cb-469f-a165-70867728950e")) {
		t.Errorf("StateDir = %q, want it under tailtab/<profile>", a)
	}
}

func unhealthy(pairs ...string) *health.State {
	hs := &health.State{Warnings: map[health.WarnableCode]health.UnhealthyState{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		code := health.WarnableCode(pairs[i])
		hs.Warnings[code] = health.UnhealthyState{WarnableCode: code, Text: pairs[i+1]}
	}
	return hs
}

func TestHealthWarningsReachTheStatus(t *testing.T) {
	n, _, _ := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	n.apply(ctx, ipn.Notify{Health: unhealthy(
		tsconst.HealthWarnableLoginState, "You are logged out. The last login error was: register request: all connection attempts failed",
		"not-in-map-poll", "Cannot reach the coordination server",
	)})

	st := n.Status()
	want := []string{
		"You are logged out. The last login error was: register request: all connection attempts failed",
		"Cannot reach the coordination server",
	}
	if !slices.Equal(st.Warnings, want) {
		t.Errorf("Warnings = %q, want %q", st.Warnings, want)
	}
	// Surface control failures distinctly from an ordinary logged-out state.
	if !strings.Contains(st.Error, "all connection attempts failed") {
		t.Errorf("Error = %q, want the login-state warnable's text", st.Error)
	}
}

func TestHealthChangesCountAsAChange(t *testing.T) {
	n, _, seen := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	pushes := len(*seen)

	n.apply(ctx, ipn.Notify{Health: unhealthy("not-in-map-poll", "Cannot reach the coordination server")})
	if len(*seen) != pushes+1 {
		t.Fatalf("a new warning pushed %d events, want 1", len(*seen)-pushes)
	}
	n.apply(ctx, ipn.Notify{Health: unhealthy("not-in-map-poll", "Cannot reach the coordination server")})
	if len(*seen) != pushes+1 {
		t.Errorf("an unchanged warning pushed another event")
	}
	n.apply(ctx, ipn.Notify{Health: &health.State{}})
	if len(*seen) != pushes+2 {
		t.Fatalf("clearing the warnings pushed %d events, want 1", len(*seen)-pushes-1)
	}
	if got := n.Status().Warnings; len(got) != 0 {
		t.Errorf("Warnings = %q after recovery, want none", got)
	}
}

func TestLoginWarningIsReappliedAndCleared(t *testing.T) {
	n, _, _ := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, ipn.Notify{Health: unhealthy(tsconst.HealthWarnableLoginState, "You are logged out.")})
	n.apply(ctx, state(ipn.NeedsLogin))
	if got := n.Status().Error; got != "You are logged out." {
		t.Errorf("Error = %q, want the login warning applied when the state arrives after it", got)
	}
	n.apply(ctx, ipn.Notify{Health: &health.State{}})
	n.apply(ctx, state(ipn.Starting))
	n.apply(ctx, state(ipn.NeedsLogin))
	if got := n.Status().Error; got != "" {
		t.Errorf("Error = %q after the warning cleared, want empty", got)
	}
}

func TestAnAuthURLIsNeverClearedByAStatusRefresh(t *testing.T) {
	st := Status{State: "NeedsLogin", AuthURL: "https://login.tailscale.com/a/live"}
	applyIPNStatus(&st, &ipnstate.Status{BackendState: "NeedsLogin"})
	if st.AuthURL != "https://login.tailscale.com/a/live" {
		t.Errorf("AuthURL = %q, want the live URL kept", st.AuthURL)
	}
	empty := Status{State: "NeedsLogin"}
	applyIPNStatus(&empty, &ipnstate.Status{BackendState: "NeedsLogin", AuthURL: "https://login.tailscale.com/a/fresh"})
	if empty.AuthURL != "https://login.tailscale.com/a/fresh" {
		t.Errorf("AuthURL = %q, want the snapshot's URL", empty.AuthURL)
	}
	running := Status{State: "Running"}
	applyIPNStatus(&running, &ipnstate.Status{BackendState: "Running", AuthURL: "https://login.tailscale.com/a/spent"})
	if running.AuthURL != "" {
		t.Errorf("AuthURL = %q while Running, want empty", running.AuthURL)
	}
}

func TestHealthDoesNotClearAnAuthURL(t *testing.T) {
	n, _, _ := newTestNode(t)
	ctx := context.Background()

	n.apply(ctx, state(ipn.NeedsLogin))
	url := "https://login.tailscale.com/a/deadbeef"
	n.apply(ctx, ipn.Notify{BrowseToURL: &url})
	n.apply(ctx, ipn.Notify{Health: unhealthy("not-in-map-poll", "Cannot reach the coordination server")})
	if got := n.Status().AuthURL; got != url {
		t.Errorf("AuthURL = %q after a health notification, want it untouched", got)
	}
}

func exitPeer(id, host string, online, offer bool) *ipnstate.PeerStatus {
	return &ipnstate.PeerStatus{
		ID:             tailcfg.StableNodeID(id),
		HostName:       host,
		DNSName:        host + ".tail1a2b3c.ts.net.",
		OS:             "linux",
		Online:         online,
		ExitNodeOption: offer,
	}
}

func TestExitNodeOffersReachTheStatus(t *testing.T) {
	var st Status
	applyIPNStatus(&st, &ipnstate.Status{
		BackendState: ipn.Running.String(),
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): exitPeer("nodeid-server", "server", true, true),
			key.NewNode().Public(): exitPeer("nodeid-laptop", "laptop", true, false),
			key.NewNode().Public(): exitPeer("nodeid-attic", "attic", false, true),
		},
	})

	want := []ExitNode{
		{ID: "nodeid-attic", Name: "attic", DNSName: "attic.tail1a2b3c.ts.net", Online: false, OS: "linux"},
		{ID: "nodeid-server", Name: "server", DNSName: "server.tail1a2b3c.ts.net", Online: true, OS: "linux"},
	}
	if !slices.Equal(st.ExitNodes, want) {
		t.Errorf("ExitNodes = %+v, want %+v", st.ExitNodes, want)
	}
	if st.ExitNodeActive {
		t.Error("ExitNodeActive is true with nothing selected")
	}
}

func TestExitNodeLocationsReachTheStatusAndSortAfterOwnMachines(t *testing.T) {
	located := func(id, host, country, city string) *ipnstate.PeerStatus {
		p := exitPeer(id, host, true, true)
		p.Location = &tailcfg.Location{Country: country, City: city}
		return p
	}
	var st Status
	applyIPNStatus(&st, &ipnstate.Status{
		BackendState: ipn.Running.String(),
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): located("nodeid-se", "se-sto-wg-001", "Sweden", "Stockholm"),
			key.NewNode().Public(): located("nodeid-cz", "cz-prg-wg-001", "Czechia", "Prague"),
			key.NewNode().Public(): exitPeer("nodeid-server", "server", true, true),
		},
	})

	// A hostname like "cz-prg-wg-001" is unreadable on its own, so the country
	// and city have to survive the trip to the popup.
	want := []ExitNode{
		{ID: "nodeid-server", Name: "server", DNSName: "server.tail1a2b3c.ts.net", Online: true, OS: "linux"},
		{ID: "nodeid-cz", Name: "cz-prg-wg-001", DNSName: "cz-prg-wg-001.tail1a2b3c.ts.net", Online: true, OS: "linux", Country: "Czechia", City: "Prague"},
		{ID: "nodeid-se", Name: "se-sto-wg-001", DNSName: "se-sto-wg-001.tail1a2b3c.ts.net", Online: true, OS: "linux", Country: "Sweden", City: "Stockholm"},
	}
	if !slices.Equal(st.ExitNodes, want) {
		t.Errorf("ExitNodes = %+v, want %+v", st.ExitNodes, want)
	}
}

func TestExitNodeIsActiveOnlyWhenOnline(t *testing.T) {
	base := func(exit *ipnstate.ExitNodeStatus) *ipnstate.Status {
		return &ipnstate.Status{
			BackendState:   ipn.Running.String(),
			ExitNodeStatus: exit,
			Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): exitPeer("nodeid-server", "server", true, true),
			},
		}
	}
	var st Status
	applyIPNStatus(&st, base(&ipnstate.ExitNodeStatus{ID: "nodeid-server", Online: true}))
	if !st.ExitNodeActive {
		t.Error("ExitNodeActive is false for an online exit node in use")
	}
	applyIPNStatus(&st, base(&ipnstate.ExitNodeStatus{ID: "nodeid-server", Online: false}))
	if st.ExitNodeActive {
		t.Error("ExitNodeActive is true for an offline exit node; browsing must be blocked, not rerouted")
	}
	applyIPNStatus(&st, base(nil))
	if st.ExitNodeActive {
		t.Error("ExitNodeActive is true with no exit node in the netmap")
	}
}

func TestExitNodeSelectionComesFromThePrefs(t *testing.T) {
	n, _, seen := newTestNode(t)
	ctx := context.Background()
	reads := 0
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		reads++
		return &ipnstate.Status{
			BackendState: ipn.Running.String(),
			Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): exitPeer("nodeid-server", "server", true, true),
			},
		}, nil
	}

	prefs := (&ipn.Prefs{ExitNodeID: "nodeid-gone"}).View()
	n.apply(ctx, ipn.Notify{Prefs: &prefs})
	if got := n.Status().ExitNode; got != "nodeid-gone" {
		t.Errorf("ExitNode = %q, want the id from the prefs", got)
	}
	if n.Status().ExitNodeActive {
		t.Error("ExitNodeActive is true for a node that is not in the netmap")
	}
	if reads != 1 {
		t.Errorf("a prefs notification caused %d status reads, want 1", reads)
	}
	if len(*seen) == 0 {
		t.Fatal("the new selection never reached the extension")
	}

	none := (&ipn.Prefs{}).View()
	n.apply(ctx, ipn.Notify{Prefs: &none})
	if got := n.Status().ExitNode; got != "" {
		t.Errorf("ExitNode = %q after clearing the selection, want empty", got)
	}
}

func TestSetExitNodeRefusesAnUnknownID(t *testing.T) {
	n, _, _ := newTestNode(t)
	var edited []string
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		if !mp.ExitNodeIDSet {
			t.Error("EditPrefs was called without ExitNodeIDSet, so nothing would change")
		}
		edited = append(edited, string(mp.Prefs.ExitNodeID))
		return &ipn.Prefs{}, nil
	}
	n.st.ExitNodes = []ExitNode{{ID: "nodeid-server", Name: "server", Online: true}}

	if err := n.SetExitNode("nodeid-nope"); err == nil {
		t.Error("an unknown exit node id was accepted")
	}
	if len(edited) != 0 {
		t.Errorf("an unknown id reached EditPrefs: %q", edited)
	}
	if err := n.SetExitNode("nodeid-server"); err != nil {
		t.Errorf("a known exit node was refused: %v", err)
	}
	if err := n.SetExitNode(""); err != nil {
		t.Errorf("clearing the exit node failed: %v", err)
	}
	if want := []string{"nodeid-server", ""}; !slices.Equal(edited, want) {
		t.Errorf("EditPrefs saw %q, want %q", edited, want)
	}
}

func TestExitNodeChangesCountAsAChange(t *testing.T) {
	a := Status{State: "Running", ExitNodes: []ExitNode{{ID: "n1", Name: "server", Online: true}}}
	b := a
	b.ExitNodes = []ExitNode{{ID: "n1", Name: "server", Online: false}}
	if a.equal(b) {
		t.Error("an exit node going offline compares equal, so the popup would never hear about it")
	}
	c := a
	c.ExitNode = "n1"
	if a.equal(c) {
		t.Error("selecting an exit node compares equal")
	}
	d := a
	d.ExitNodeActive = true
	if a.equal(d) {
		t.Error("an exit node becoming active compares equal")
	}
}

// Logout resets the hostname preference, which must be restored before login.
func TestLoginRestoresTheHostnameAfterALogout(t *testing.T) {
	n, logins, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	var order []string
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		order = append(order, "prefs")
		if !mp.HostnameSet || mp.Prefs.Hostname != "mac-tailtab-edge" {
			t.Errorf("hostname not restored: %+v", mp)
		}
		if !mp.WantRunningSet || !mp.Prefs.WantRunning {
			t.Errorf("WantRunning not restored: %+v", mp)
		}
		return &mp.Prefs, nil
	}
	login := n.startLogin
	n.startLogin = func(ctx context.Context) error {
		order = append(order, "login")
		return login(ctx)
	}
	if err := n.requestLogin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(order, ","), "prefs,login"; got != want {
		t.Fatalf("call order %q, want %q", got, want)
	}
	if *logins != 1 {
		t.Fatalf("logins = %d, want 1", *logins)
	}
}

func TestLoginWithoutAClientStillWorksInTests(t *testing.T) {
	n, logins, _ := newTestNode(t)
	if err := n.requestLogin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *logins != 1 {
		t.Fatalf("logins = %d, want 1", *logins)
	}
}

func TestAccountsComeFromTheLoginProfiles(t *testing.T) {
	current := ipn.LoginProfile{ID: "p1", Name: "stocist@github", NetworkProfile: ipn.NetworkProfile{MagicDNSName: "tail1a2b3c.ts.net."},
		UserProfile: tailcfg.UserProfile{LoginName: "stocist@github", DisplayName: "Alice", ProfilePicURL: "https://example.com/a.png"}}
	all := []ipn.LoginProfile{
		{ID: "p2", Name: "bob@example.com", NetworkProfile: ipn.NetworkProfile{MagicDNSName: "tail4d5e6f.ts.net"}},
		current,
	}
	got := accountsFrom(current, all)
	want := []Account{
		{ID: "p2", Name: "bob@example.com", Tailnet: "tail4d5e6f.ts.net"},
		{ID: "p1", Name: "stocist@github", DisplayName: "Alice", Picture: "https://example.com/a.png", Tailnet: "tail1a2b3c.ts.net", Active: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("accounts = %+v, want %+v", got, want)
	}
	if got := accountsFrom(ipn.LoginProfile{}, nil); len(got) != 0 {
		t.Fatalf("accounts before any login = %+v, want none", got)
	}
}

func TestSwitchAccountValidatesAndRestoresPrefs(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	n.st.Accounts = []Account{{ID: "p1", Name: "a", Active: true}, {ID: "p2", Name: "b"}}
	var order []string
	n.switchProfile = func(_ context.Context, id ipn.ProfileID) error {
		order = append(order, "switch:"+string(id))
		return nil
	}
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		if mp.HostnameSet && mp.Prefs.Hostname == "mac-tailtab-edge" && mp.WantRunningSet && mp.Prefs.WantRunning {
			order = append(order, "prefs")
		} else {
			order = append(order, "prefs:wrong")
		}
		return &mp.Prefs, nil
	}
	if err := n.SwitchAccount("nope"); err == nil {
		t.Fatal("an unknown profile id was accepted")
	}
	if err := n.SwitchAccount(""); err == nil {
		t.Fatal("an empty profile id was accepted")
	}
	if len(order) != 0 {
		t.Fatalf("a refused switch still called the backend: %v", order)
	}
	if err := n.SwitchAccount("p2"); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(order, ","), "switch:p2,prefs"; got != want {
		t.Fatalf("call order %q, want %q", got, want)
	}
}

func TestAddAccountStartsAFreshProfileAndRestoresPrefs(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	var order []string
	n.newProfile = func(context.Context) error {
		order = append(order, "new")
		return nil
	}
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		order = append(order, "prefs")
		return &mp.Prefs, nil
	}
	n.st.AuthURL = "https://login.tailscale.com/a/stale"
	n.st.Tailnet = "tail1a2b3c.ts.net"
	n.st.Hostname = "mac-tailtab-edge"
	n.st.Peers = []Peer{{Name: "server"}}
	if err := n.AddAccount(""); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(order, ","), "new,prefs"; got != want {
		t.Fatalf("call order %q, want %q", got, want)
	}
	st := n.Status()
	if st.AuthURL != "" || st.Tailnet != "" || len(st.Peers) != 0 || st.ControlURL != "" || len(st.SubnetRoutes) != 0 {
		t.Fatalf("the old account's state survived into the new profile: %+v", st)
	}
	if st.Hostname != "mac-tailtab-edge" {
		t.Fatalf("hostname = %q; our own name must stay through a switch, never the OS hostname", st.Hostname)
	}
}

func TestPeersComeFromTheStatus(t *testing.T) {
	st := &Status{}
	s := &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): {HostName: "PC", DNSName: "pc.tail1a2b3c.ts.net.", Online: false, OS: "windows", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.80.1.94")}},
		key.NewNode().Public(): {HostName: "server", DNSName: "server.tail1a2b3c.ts.net.", Online: true, OS: "linux", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.80.1.7")}},
	}}
	applyPeers(st, s)
	want := []Peer{
		{Name: "pc", DNSName: "pc.tail1a2b3c.ts.net", IP: "100.80.1.94", OS: "windows"},
		{Name: "server", DNSName: "server.tail1a2b3c.ts.net", IP: "100.80.1.7", Online: true, OS: "linux"},
	}
	if !slices.Equal(st.Peers, want) {
		t.Fatalf("peers = %+v, want %+v", st.Peers, want)
	}
}

func TestSubnetRoutesComeFromPrimaryRoutes(t *testing.T) {
	mk := func(cidrs ...string) *views.Slice[netip.Prefix] {
		var ps []netip.Prefix
		for _, c := range cidrs {
			ps = append(ps, netip.MustParsePrefix(c))
		}
		v := views.SliceOf(ps)
		return &v
	}
	st := &Status{}
	s := &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): {HostName: "router", PrimaryRoutes: mk("192.168.1.0/24", "10.0.0.0/8")},
		key.NewNode().Public(): {HostName: "exit", PrimaryRoutes: mk("0.0.0.0/0", "::/0")},
		key.NewNode().Public(): {HostName: "dup", PrimaryRoutes: mk("192.168.1.7/24", "fd00:1:2::/64", "100.64.0.0/10")},
		key.NewNode().Public(): {HostName: "plain"},
	}}
	applySubnetRoutes(st, s)
	want := []string{"10.0.0.0/8", "192.168.1.0/24", "fd00:1:2::/64"}
	if !slices.Equal(st.SubnetRoutes, want) {
		t.Fatalf("routes = %v, want %v (default routes, tailnet ranges and duplicates dropped, masked and sorted)", st.SubnetRoutes, want)
	}
}

func TestLoginRestoresRouteAcceptance(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	var got *ipn.MaskedPrefs
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { got = mp; return &mp.Prefs, nil }
	if err := n.requestLogin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got == nil || !got.RouteAllSet || !got.Prefs.RouteAll {
		t.Fatalf("RouteAll not restored with the other prefs: %+v", got)
	}
}

func TestAddAccountSetsTheControlServerBeforeLogin(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	var order []string
	n.newProfile = func(context.Context) error { order = append(order, "new"); return nil }
	n.dir = t.TempDir()
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		if mp.HostnameSet {
			order = append(order, "prefs:"+mp.Prefs.ControlURL)
		} else if mp.ControlURLSet {
			order = append(order, "control:"+mp.Prefs.ControlURL)
		}
		return &mp.Prefs, nil
	}
	if err := n.AddAccount("https://headscale.example.com"); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(order, ","), "new,control:https://headscale.example.com,prefs:https://headscale.example.com"; got != want {
		t.Fatalf("call order %q, want %q", got, want)
	}
	if readStateFile(n.dir, controlURLFile) != "https://headscale.example.com" {
		t.Fatal("the coordination server was not pinned")
	}
	n.st.Accounts = []Account{{ID: "p1", Name: "a", Active: true}}
	order = nil
	if err := n.AddAccount("https://other.example.com"); err == nil {
		t.Fatal("a different server was accepted for a profile that already has accounts")
	}
	if len(order) != 0 {
		t.Fatalf("a refused add still touched the backend: %v", order)
	}
	if err := n.AddAccount(""); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(order, ","), "new,control:https://headscale.example.com,prefs:https://headscale.example.com"; got != want {
		t.Fatalf("with the pin: %q, want %q", got, want)
	}
}

func TestPinControlURL(t *testing.T) {
	loggedIn := func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "tailscaled.state"), []byte(`{"_profiles":"e30=","_current-profile":"cA=="}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	eff, note, err := pinControlURL(dir, "")
	if err != nil || eff != "" || note != "" {
		t.Fatalf("first start, no setting: %q %q %v", eff, note, err)
	}
	if readStateFile(dir, controlURLFile) != defaultPin {
		t.Fatal("Tailscale's server was not pinned explicitly")
	}
	loggedIn(dir)
	eff, note, err = pinControlURL(dir, "https://hs.example.com")
	if err != nil || eff != "" || note == "" {
		t.Fatalf("a setting after login must be reported, not applied: %q %q %v", eff, note, err)
	}

	dir = t.TempDir()
	if _, _, err := pinControlURL(dir, ""); err != nil {
		t.Fatal(err)
	}
	eff, note, err = pinControlURL(dir, "https://hs.example.com")
	if err != nil || eff != "https://hs.example.com" || note != "" {
		t.Fatalf("re-pin before login: %q %q %v", eff, note, err)
	}
	loggedIn(dir)
	eff, note, err = pinControlURL(dir, "")
	if err != nil || eff != "https://hs.example.com" || note != "" {
		t.Fatalf("cleared setting keeps the pin: %q %q %v", eff, note, err)
	}
	eff, note, err = pinControlURL(dir, "https://other.example.com")
	if err != nil || eff != "https://hs.example.com" || note == "" {
		t.Fatalf("different setting: %q %q %v", eff, note, err)
	}
}

func TestHostnameForUsesTheFirstLabel(t *testing.T) {
	got := sanitiseHostname("laptop.tail1a2b3c.ts.net") + "-tailtab-edge"
	if got != "laptop-tailtab-edge" {
		t.Fatalf("got %q; the tailnet ID leaked into the node name", got)
	}
	if sanitiseHostname("My Mac.local") != "my-mac" {
		t.Fatalf("sanitise: %q", sanitiseHostname("My Mac.local"))
	}
}

func TestSwitchKeepsOurHostname(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.hostname = "laptop-tailtab-edge"
	n.st.Hostname = "laptop-tailtab-edge"
	n.st.Accounts = []Account{{ID: "p1", Active: true}, {ID: "p2"}}
	n.switchProfile = func(context.Context, ipn.ProfileID) error { return nil }
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	if err := n.SwitchAccount("p2"); err != nil {
		t.Fatal(err)
	}
	if n.Status().Hostname != "laptop-tailtab-edge" {
		t.Fatalf("hostname after switch = %q", n.Status().Hostname)
	}
}

func TestUsableRoute(t *testing.T) {
	ok := []string{"192.168.1.0/24", "10.0.0.0/8", "8.0.0.0/8", "fd00:1:2::/64", "2001:db8::/32", "192.168.1.7/32"}
	bad := []string{"0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1", "127.0.0.0/8", "127.0.0.0/24", "169.254.0.0/16", "224.0.0.0/8", "0.0.0.0/8", "::/0", "::/1", "::1/128", "fe80::/10", "fe80::/64", "ff00::/8", "fd00::/8"}
	for _, c := range ok {
		if !UsableRoute(netip.MustParsePrefix(c)) {
			t.Errorf("UsableRoute(%s) = false, want true", c)
		}
	}
	for _, c := range bad {
		if UsableRoute(netip.MustParsePrefix(c)) {
			t.Errorf("UsableRoute(%s) = true, want false", c)
		}
	}
}

func TestExitNodeSelectionIsRememberedPerAccount(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.dir = t.TempDir()
	n.st.Accounts = []Account{{ID: "pA", Active: true}, {ID: "pB"}}
	n.st.ExitNodes = []ExitNode{{ID: "nodeA", Name: "server", Online: true}}
	var set []string
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		if mp.ExitNodeIDSet {
			set = append(set, string(mp.Prefs.ExitNodeID))
		}
		return &mp.Prefs, nil
	}
	if err := n.SetExitNode("nodeA"); err != nil {
		t.Fatal(err)
	}
	if readStateFile(n.dir, exitNodeFileFor("pA")) != "nodeA" {
		t.Fatal("the selection was not written down for account pA")
	}

	n.st.ExitNode = ""
	n.exitRestored = nil
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running"}, nil
	}
	n.refresh(context.Background())
	if strings.Join(set, ",") != "nodeA" {
		t.Fatalf("prefs edits = %v, nothing should be restored before the node is offered", set)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {ID: "nodeA", HostName: "server", ExitNodeOption: true, Online: true},
		}}, nil
	}
	n.refresh(context.Background())
	if strings.Join(set, ",") != "nodeA,nodeA" {
		t.Fatalf("prefs edits = %v, want the selection restored once", set)
	}
	n.refresh(context.Background())
	if strings.Join(set, ",") != "nodeA,nodeA" {
		t.Fatalf("prefs edits = %v, restored more than once", set)
	}

	set = nil
	n.st.ExitNode = ""
	n.st.Accounts = []Account{{ID: "pA"}, {ID: "pB", Active: true}}
	n.exitRestored = nil
	if err := writeStateFile(n.dir, exitNodeFileFor("pB"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {ID: "nodeB", HostName: "other", ExitNodeOption: true, Online: true},
		}}, nil
	}
	n.refresh(context.Background())
	if len(set) != 0 {
		t.Fatalf("a foreign node ID was pushed into the prefs: %v", set)
	}

	if err := n.SetExitNode(""); err != nil {
		t.Fatal(err)
	}
	if readStateFile(n.dir, exitNodeFileFor("pB")) != "" {
		t.Fatal("clearing the selection left the file behind")
	}
}

func TestSavedExitIntentIsPublishedBeforeRunning(t *testing.T) {
	for _, offered := range []bool{false, true} {
		name := "absent"
		if offered {
			name = "offered"
		}
		t.Run(name, func(t *testing.T) {
			n, _, seen := newTestNode(t)
			n.dir = t.TempDir()
			if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
				t.Fatal(err)
			}
			n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
				p := ipn.LoginProfile{ID: "pA"}
				return p, []ipn.LoginProfile{p}, nil
			}
			s := &ipnstate.Status{BackendState: "Running"}
			if offered {
				s.Peer = map[key.NodePublic]*ipnstate.PeerStatus{
					key.NewNode().Public(): exitPeer("nodeA", "server", true, true),
				}
			}
			n.readStatus = func(context.Context) (*ipnstate.Status, error) { return s, nil }
			edits := 0
			n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
				edits++
				if st := n.Status(); st.ExitNode != "nodeA" || st.ExitNodeActive {
					t.Fatalf("before prefs restoration, status = %+v; saved intent must already be selected but inactive", st)
				}
				return &mp.Prefs, nil
			}
			// State arrives before LocalAPI has reported the active account.
			n.apply(context.Background(), state(ipn.Running))
			for _, st := range *seen {
				if st.State == "Running" && st.ExitNode != "nodeA" {
					t.Fatalf("published Running without the saved exit intent: %+v", st)
				}
			}
			st := n.Status()
			if st.State != "Running" || st.ExitNode != "nodeA" || st.ExitNodeActive {
				t.Fatalf("status = %+v; a missing or not-yet-restored node must stay selected and inactive", st)
			}
			wantEdits := 0
			if offered {
				wantEdits = 1
			}
			if edits != wantEdits {
				t.Fatalf("prefs edits = %d, want %d; restore only a node this tailnet offers", edits, wantEdits)
			}
		})
	}
}

func TestUnknownActiveAccountKeepsRunningParked(t *testing.T) {
	n, _, seen := newTestNode(t)
	n.dir = t.TempDir()
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running"}, nil
	}
	n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		return ipn.LoginProfile{}, nil, context.DeadlineExceeded
	}
	n.apply(context.Background(), state(ipn.Running))
	if st := n.Status(); st.State != "Starting" {
		t.Fatalf("status = %+v; an unknown account must not disable the inherited kill switch", st)
	}
	for _, st := range *seen {
		if st.State == "Running" {
			t.Fatalf("published Running before identifying the account: %+v", st)
		}
	}
	n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		p := ipn.LoginProfile{ID: "pA"}
		return p, []ipn.LoginProfile{p}, nil
	}
	n.refresh(context.Background())
	if st := n.Status(); st.State != "Running" || st.ExitNode != "nodeA" || st.ExitNodeActive {
		t.Fatalf("after identifying the account: %+v", st)
	}
}

func TestSavedExitIntentSurvivesEmptyPrefsUntilConfirmedActive(t *testing.T) {
	n, _, seen := newTestNode(t)
	n.dir = t.TempDir()
	n.st.Accounts = []Account{{ID: "pA", Active: true}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	s := &ipnstate.Status{BackendState: "Running"}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return s, nil }
	edits := 0
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		edits++
		return &mp.Prefs, nil
	}
	n.refresh(context.Background())
	if edits != 0 || n.Status().ExitNode != "nodeA" {
		t.Fatal("a missing offer must remain selected without touching the backend")
	}
	s.Peer = map[key.NodePublic]*ipnstate.PeerStatus{key.NewNode().Public(): exitPeer("nodeA", "server", true, true)}
	n.refresh(context.Background())
	if edits != 1 {
		t.Fatalf("edits = %d after the offer arrived, want 1", edits)
	}
	empty := (&ipn.Prefs{}).View()
	n.apply(context.Background(), ipn.Notify{Prefs: &empty})
	if st := n.Status(); st.ExitNode != "nodeA" || st.ExitNodeActive {
		t.Fatalf("empty prefs erased the pending selection: %+v", st)
	}
	for _, st := range *seen {
		if st.State == "Running" && st.ExitNode != "nodeA" {
			t.Fatalf("a transient status opened direct traffic: %+v", st)
		}
	}
	// A different online exit node does not confirm this selected node.
	s.ExitNodeStatus = &ipnstate.ExitNodeStatus{ID: "nodeB", Online: true}
	n.refresh(context.Background())
	if n.Status().ExitNodeActive {
		t.Fatal("another node's online status widened the proxy guard")
	}
	s.ExitNodeStatus = &ipnstate.ExitNodeStatus{ID: "nodeA", Online: true}
	selected := (&ipn.Prefs{ExitNodeID: "nodeA"}).View()
	n.apply(context.Background(), ipn.Notify{Prefs: &selected})
	if st := n.Status(); st.ExitNode != "nodeA" || !st.ExitNodeActive {
		t.Fatalf("confirmed exit-node status was not applied: %+v", st)
	}
}

func TestFailedExitRestorationRetriesWithoutDroppingIntent(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.dir = t.TempDir()
	n.st.Accounts = []Account{{ID: "pA", Active: true}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): exitPeer("nodeA", "server", true, true),
		}}, nil
	}
	edits := 0
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		edits++
		if edits == 1 {
			return nil, context.DeadlineExceeded
		}
		return &mp.Prefs, nil
	}
	n.refresh(context.Background())
	if n.exitRestored["pA"] || n.Status().ExitNode != "nodeA" || n.Status().ExitNodeActive {
		t.Fatal("a failed restore was consumed or lost its fail-closed intent")
	}
	n.refresh(context.Background())
	n.refresh(context.Background())
	if edits != 2 || !n.exitRestored["pA"] {
		t.Fatalf("edits = %d, restored = %v; retry once successfully, then stop", edits, n.exitRestored)
	}
}

func TestClearingSavedExitIntentCannotBeUndoneByDelayedRestore(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	var edits []string
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		edits = append(edits, string(mp.Prefs.ExitNodeID))
		// Simulate the empty preference event arriving before persistence.
		n.update(func(st *Status) { st.ExitNode = "" })
		if n.Status().ExitNode != "nodeA" {
			t.Fatal("an unconfirmed persistence transition dropped the old selection")
		}
		return &mp.Prefs, nil
	}
	if err := n.SetExitNode(""); err != nil {
		t.Fatal(err)
	}
	// This restore was queued before the user chose None.
	n.restoreExitNode(context.Background(), "pA", "nodeA")
	n.update(func(st *Status) { st.ExitNode = "" })
	if n.Status().ExitNode != "" || readStateFile(n.dir, exitNodeFileFor("pA")) != "" || len(edits) != 1 {
		t.Fatalf("None was undone: status = %+v, edits = %v", n.Status(), edits)
	}
}

func TestFailedClearKeepsSavedExitIntent(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.dir = t.TempDir()
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}}}
	if err := writeStateFile(n.dir, exitNodeFileFor("pA"), "nodeA"); err != nil {
		t.Fatal(err)
	}
	n.editPrefs = func(context.Context, *ipn.MaskedPrefs) (*ipn.Prefs, error) { return nil, context.DeadlineExceeded }
	if err := n.SetExitNode(""); err == nil {
		t.Fatal("a failed prefs edit was reported as success")
	}
	n.update(func(st *Status) { st.ExitNode = "" })
	if n.Status().ExitNode != "nodeA" || readStateFile(n.dir, exitNodeFileFor("pA")) != "nodeA" {
		t.Fatal("a failed clear disabled the saved kill switch")
	}
}

func TestAddAccountRequestsLoginAfterInFlightNeedsLogin(t *testing.T) {
	n, logins, _ := newTestNode(t)
	n.hostname = "mac-tailtab-edge"
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}}}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "NeedsLogin"}, nil
	}
	n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		return ipn.LoginProfile{}, []ipn.LoginProfile{{ID: "pA"}}, nil
	}
	n.newProfile = func(ctx context.Context) error {
		n.apply(ctx, state(ipn.NeedsLogin))
		if n.Status().State != "Starting" || *logins != 0 {
			t.Fatal("the new profile began routing or logging in before its prefs were restored")
		}
		return nil
	}
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	if err := n.AddAccount(""); err != nil {
		t.Fatal(err)
	}
	if n.Status().State != "NeedsLogin" || *logins != 1 {
		t.Fatalf("state = %s, logins = %d; login must begin without waiting for another bus event", n.Status().State, *logins)
	}
}

func TestExitIntentIsRestoredOnEveryAccountActivation(t *testing.T) {
	n, _, seen := newTestNode(t)
	n.dir = t.TempDir()
	n.hostname = "mac-tailtab-edge"
	n.st = Status{State: "Running", ExitNode: "nodeA", Accounts: []Account{{ID: "pA", Active: true}, {ID: "pB"}}}
	for account, id := range map[string]string{"pA": "nodeA", "pB": "nodeB"} {
		if err := writeStateFile(n.dir, exitNodeFileFor(account), id); err != nil {
			t.Fatal(err)
		}
	}
	current := ipn.ProfileID("pA")
	n.readProfiles = func(context.Context) (ipn.LoginProfile, []ipn.LoginProfile, error) {
		return ipn.LoginProfile{ID: current}, []ipn.LoginProfile{{ID: "pA"}, {ID: "pB"}}, nil
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: "Running", Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): exitPeer("nodeA", "serverA", true, true),
			key.NewNode().Public(): exitPeer("nodeB", "serverB", true, true),
		}}, nil
	}
	n.switchProfile = func(ctx context.Context, id ipn.ProfileID) error {
		current = id
		n.apply(ctx, state(ipn.Running)) // Bus activity while the switch is in flight.
		if n.Status().State != "Starting" {
			t.Fatal("in-flight account change prematurely reopened routing")
		}
		return nil
	}
	var restored []string
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) {
		if mp.ExitNodeIDSet {
			restored = append(restored, string(mp.Prefs.ExitNodeID))
		}
		return &mp.Prefs, nil
	}
	for _, id := range []string{"pB", "pA", "pB"} {
		if err := n.SwitchAccount(id); err != nil {
			t.Fatal(err)
		}
		want := "nodeA"
		if id == "pB" {
			want = "nodeB"
		}
		if st := n.Status(); st.State != "Running" || st.ExitNode != want {
			t.Fatalf("after switch to %s: %+v", id, st)
		}
	}
	if !slices.Equal(restored, []string{"nodeB", "nodeA", "nodeB"}) {
		t.Fatalf("restored = %v; preferences reset on every activation, not only once per process", restored)
	}
	for _, st := range *seen {
		if st.State == "Running" && st.ExitNode == "" {
			t.Fatalf("account switch published an empty Running selection: %+v", st)
		}
	}
}

func TestStatusKeepsOurHostnameBeforeLogin(t *testing.T) {
	st := &Status{Hostname: "laptop-tailtab-edge"}
	applyIPNStatus(st, &ipnstate.Status{BackendState: "NeedsLogin", Self: &ipnstate.PeerStatus{HostName: "Laptop.local"}})
	if st.Hostname != "laptop-tailtab-edge" {
		t.Fatalf("hostname = %q, the OS name leaked through before login", st.Hostname)
	}
	applyIPNStatus(st, &ipnstate.Status{BackendState: "Running", Self: &ipnstate.PeerStatus{HostName: "Laptop.local", DNSName: "laptop-tailtab-edge.tail1a2b3c.ts.net."}})
	if st.Hostname != "laptop-tailtab-edge" {
		t.Fatalf("hostname = %q after login", st.Hostname)
	}
}

func TestALoginURLOffTheCoordinationServerIsRefused(t *testing.T) {
	n, logins, _ := newTestNode(t)
	ctx := context.Background()
	n.apply(ctx, state(ipn.NeedsLogin))

	bad := []string{
		"https://evil.example/login",
		"http://login.tailscale.com/a/x",
		"javascript:alert(1)",
		"https://user@login.tailscale.com/a/x",
		"https://login.tailscale.com.evil.example/a/x",
	}
	for _, u := range bad {
		n.apply(ctx, ipn.Notify{BrowseToURL: &u})
		if got := n.Status().AuthURL; got != "" {
			t.Errorf("AuthURL = %q after %q, want it dropped", got, u)
		}
	}
	if got := n.Status().Error; got != refusedLoginError {
		t.Errorf("Error = %q, want the refusal", got)
	}
	n.apply(ctx, state(ipn.NeedsLogin))
	if *logins != 1 {
		t.Errorf("%d login requests after refused links, want 1: a refusal must not loop", *logins)
	}

	good := "https://login.tailscale.com/a/deadbeef"
	n.apply(ctx, ipn.Notify{BrowseToURL: &good})
	if st := n.Status(); st.AuthURL != good || st.Error != "" {
		t.Errorf("after a good link AuthURL = %q, Error = %q", st.AuthURL, st.Error)
	}
}

func TestALoginURLMustBeOnThePinnedServer(t *testing.T) {
	n, _, _ := newTestNode(t)
	n.controlURL = "https://headscale.example.com:8443"
	ctx := context.Background()
	n.apply(ctx, state(ipn.NeedsLogin))

	tailscale := "https://login.tailscale.com/a/x"
	n.apply(ctx, ipn.Notify{BrowseToURL: &tailscale})
	if got := n.Status().AuthURL; got != "" {
		t.Errorf("AuthURL = %q, want Tailscale's login host refused for a pinned Headscale", got)
	}
	own := "https://headscale.example.com:8443/register/abc"
	n.apply(ctx, ipn.Notify{BrowseToURL: &own})
	if got := n.Status().AuthURL; got != own {
		t.Errorf("AuthURL = %q, want %q", got, own)
	}
}

func TestAnInitialStatusLoginURLIsVettedToo(t *testing.T) {
	n, _, _ := newTestNode(t)
	ctx := context.Background()
	n.apply(ctx, ipn.Notify{InitialStatus: &ipnstate.Status{BackendState: "NeedsLogin", AuthURL: "https://evil.example/a"}})
	if got := n.Status().AuthURL; got != "" {
		t.Errorf("AuthURL = %q from the initial status, want it dropped", got)
	}
}

func TestExitNodeFileRefusesAnUnsafeAccountID(t *testing.T) {
	for _, id := range []string{"", "../x", "a/b", "a b", "."} {
		if got := exitNodeFileFor(id); got != "" {
			t.Errorf("exitNodeFileFor(%q) = %q, want none", id, got)
		}
	}
	if got := exitNodeFileFor("1a2b3c4d"); got != "exit-node.1a2b3c4d" {
		t.Errorf("exitNodeFileFor(hex) = %q", got)
	}
	dir := t.TempDir()
	if err := writeStateFile(dir, exitNodeFileFor("../x"), "node"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d files written for an unsafe id, want none", len(entries))
	}
	if got := readStateFile(dir, exitNodeFileFor("../x")); got != "" {
		t.Errorf("read %q for an unsafe id", got)
	}
}

// A new profile's prefs arrive before its state, so the status refresh is what
// first reports NeedsLogin and the State notification that follows changes
// nothing.
func TestLoginIsRequestedWhenARefreshBringsNeedsLogin(t *testing.T) {
	n, logins, _ := newTestNode(t)
	ctx := context.Background()
	backend := ipn.Running.String()
	n.readStatus = func(context.Context) (*ipnstate.Status, error) {
		return &ipnstate.Status{BackendState: backend}, nil
	}
	n.apply(ctx, state(ipn.Running))

	backend = ipn.NeedsLogin.String()
	prefs := (&ipn.Prefs{ControlURL: "https://controlplane.tailscale.com"}).View()
	n.apply(ctx, ipn.Notify{Prefs: &prefs})
	if *logins != 1 {
		t.Fatalf("%d login requests after the refresh reported NeedsLogin, want 1", *logins)
	}
	n.apply(ctx, state(ipn.NeedsLogin))
	n.apply(ctx, ipn.Notify{Prefs: &prefs})
	if *logins != 1 {
		t.Errorf("%d login requests after the state notification, want still 1", *logins)
	}
}

// Since Tailscale 1.106 the initial status of a bus subscription carries peers
// only for peer-delta subscribers. Its missing peer map must not be published
// as a tailnet without exit nodes, peers or subnet routes.
func TestAPeerlessInitialStatusKeepsWhatTheFullReadLearned(t *testing.T) {
	n, _, seen := newTestNode(t)
	ctx := context.Background()
	router := exitPeer("n1", "router", true, true)
	routes := []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}
	router.PrimaryRoutes = new(views.SliceOf(routes))
	full := &ipnstate.Status{
		BackendState: "Running",
		Peer:         map[key.NodePublic]*ipnstate.PeerStatus{key.NewNode().Public(): router},
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return full, nil }
	n.RefreshStatus()
	before := n.Status()
	if len(before.ExitNodes) != 1 || len(before.Peers) != 1 || !slices.Equal(before.SubnetRoutes, []string{"10.42.0.0/16"}) {
		t.Fatalf("the full read did not populate the status: %+v", before)
	}

	// The full read fails this time, so only the initial status applies.
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return nil, context.DeadlineExceeded }
	*seen = nil
	n.apply(ctx, ipn.Notify{InitialStatus: &ipnstate.Status{BackendState: "Running"}})
	after := n.Status()
	if len(after.ExitNodes) != 1 || len(after.Peers) != 1 || !slices.Equal(after.SubnetRoutes, []string{"10.42.0.0/16"}) {
		t.Errorf("a peerless initial status erased peer-derived state: %+v", after)
	}
	for _, st := range *seen {
		if len(st.SubnetRoutes) == 0 || len(st.ExitNodes) == 0 {
			t.Errorf("a status without routes or exit nodes was published: %+v", st)
		}
	}
}
