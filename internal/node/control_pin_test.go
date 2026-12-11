package node

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tailscale.com/ipn"
)

func TestAddAccountCannotRepointPinAfterMonitorLoss(t *testing.T) {
	n := New(nil)
	n.dir, n.hostname = t.TempDir(), "test-tailtab-edge"
	original := "https://original.example.com"
	n.controlURL = original
	n.st = Status{State: "Running", Accounts: []Account{{ID: "pA", Active: true}}}
	if err := writeStateFile(n.dir, controlURLFile, original); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.dir, "tailscaled.state"), []byte(`{"_profiles":"eyJwQSI6eyJJRCI6InBBIn19"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	adds := 0
	n.newProfile = func(context.Context) error { adds++; return nil }
	n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
	if err := n.AddAccount("https://different.example.com"); err == nil {
		t.Fatal("existing account did not pin the server")
	}
	n.watch(context.Background(), testWatcher(t, context.Background(), io.NopCloser(strings.NewReader(""))))
	if len(n.Status().Accounts) != 0 {
		t.Fatal("monitor-loss precondition did not clear account metadata")
	}
	if err := n.AddAccount("https://different.example.com"); err == nil {
		t.Error("missing live metadata was treated as an empty account store")
	}
	if adds != 0 || readStateFile(n.dir, controlURLFile) != original {
		t.Fatal("rejected account creation changed the backend or persisted pin")
	}
	// The gate restricts repointing, not adding another account to this server.
	if err := n.AddAccount(original); err != nil {
		t.Fatalf("same-server add was blocked: %v", err)
	}
	if adds != 1 || readStateFile(n.dir, controlURLFile) != original {
		t.Fatal("same-server add changed the pin")
	}
}

func TestAddAccountPinChangeRequiresKnownEmptyState(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		allowed     bool
	}{
		{"persisted-accounts", `{"_profiles":"e30="}`, false},
		{"invalid-state", `{broken`, false},
		{"null-state", `null`, false},
		{"empty-state", ``, false},
		{"fresh-store", `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := New(nil)
			n.dir, n.controlURL = t.TempDir(), "https://original.example.com"
			if err := writeStateFile(n.dir, controlURLFile, n.controlURL); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(n.dir, "tailscaled.state"), []byte(tc.state), 0o600); err != nil {
				t.Fatal(err)
			}
			adds := 0
			n.newProfile = func(context.Context) error { adds++; return nil }
			n.editPrefs = func(_ context.Context, mp *ipn.MaskedPrefs) (*ipn.Prefs, error) { return &mp.Prefs, nil }
			err := n.AddAccount("https://different.example.com")
			if (err == nil) != tc.allowed {
				t.Fatalf("AddAccount error = %v, allowed = %v", err, tc.allowed)
			}
			want, calls := "https://original.example.com", 0
			if tc.allowed {
				want, calls = "https://different.example.com", 1
			}
			if adds != calls || n.controlURL != want || readStateFile(n.dir, controlURLFile) != want {
				t.Fatal("pin/backend did not match the confirmed account state")
			}
		})
	}
}

func TestAddAccountPinChangeRejectsUnreadableState(t *testing.T) {
	n := New(nil)
	n.dir, n.controlURL = t.TempDir(), "https://original.example.com"
	if err := writeStateFile(n.dir, controlURLFile, n.controlURL); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(n.dir, "tailscaled.state"), 0o700); err != nil {
		t.Fatal(err)
	}
	n.newProfile = func(context.Context) error { t.Error("unreadable state allowed backend mutation"); return nil }
	if err := n.AddAccount("https://different.example.com"); err == nil {
		t.Fatal("could not establish an empty store, but repinning was allowed")
	}
	if readStateFile(n.dir, controlURLFile) != "https://original.example.com" {
		t.Fatal("unreadable account state changed the pin")
	}
}

func TestObservedAccountsKeepPinEvenIfStateFileDisappears(t *testing.T) {
	n := New(nil)
	n.dir, n.controlURL = t.TempDir(), "https://original.example.com"
	if err := writeStateFile(n.dir, controlURLFile, n.controlURL); err != nil {
		t.Fatal(err)
	}
	n.st.Accounts = []Account{{ID: "pA", Active: true}}
	n.update(func(st *Status) { st.Accounts = nil })
	n.newProfile = func(context.Context) error { t.Error("attempted to add against another server"); return nil }
	if err := n.AddAccount("https://different.example.com"); err == nil {
		t.Fatal("forgetting status metadata forgot an already-observed account")
	}
}
