package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tailscale.com/ipn/ipnstate"
)

func TestControlPlanePublicSuffixNeverReachesBrowserRouting(t *testing.T) {
	st := &Status{Tailnet: "corp.example.com"}
	applyIPNStatus(st, &ipnstate.Status{MagicDNSSuffix: "co.uk"})
	if st.Tailnet != "" {
		t.Fatalf("public suffix survived into status: %q", st.Tailnet)
	}
	applyIPNStatus(st, &ipnstate.Status{MagicDNSSuffix: "headscale.internal"})
	if st.Tailnet != "headscale.internal" {
		t.Fatal("valid custom suffix rejected")
	}
}

func TestStateWriteReplacementAndRemoval(t *testing.T) {
	dir := t.TempDir()
	for _, value := range []string{"exitA", "exitB", ""} {
		if err := writeStateFile(dir, exitNodeFileFor("pA"), value); err != nil {
			t.Fatal(err)
		}
		if got := readStateFile(dir, exitNodeFileFor("pA")); got != value {
			t.Fatalf("saved %q, want %q", got, value)
		}
	}
	if err := writeStateFile(dir, exitNodeFileFor("pA"), ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "not-a-file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeStateFile(dir, "not-a-file", "exitA"); err == nil {
		t.Fatal("non-regular target accepted")
	}
}

func TestUnreadablePinOrAccountStateCannotRepointControl(t *testing.T) {
	for _, failure := range []string{"pin-directory", "empty-pin", "state-directory"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			pin := filepath.Join(dir, controlURLFile)
			switch failure {
			case "pin-directory":
				if err := os.Mkdir(pin, 0o700); err != nil {
					t.Fatal(err)
				}
			case "empty-pin":
				if err := os.WriteFile(pin, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "state-directory":
				if err := writeStateFile(dir, controlURLFile, "https://original.example.com"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(dir, "tailscaled.state"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := pinControlURL(dir, "https://different.example.com"); err == nil {
				t.Fatal("unreadable identity state was treated as permission to repoint the server")
			}
			if failure == "state-directory" && readStateFile(dir, controlURLFile) != "https://original.example.com" {
				t.Fatal("existing server pin was changed")
			}
		})
	}
}

func TestEmptyLegacySelectionFailsClosed(t *testing.T) {
	n := New(nil)
	n.dir = t.TempDir()
	n.st.Accounts = []Account{{ID: "pA", Active: true}}
	if err := os.WriteFile(filepath.Join(n.dir, exitNodeFileFor("pA")), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.readStatus = func(context.Context) (*ipnstate.Status, error) { return &ipnstate.Status{BackendState: "Running"}, nil }
	n.refresh(context.Background())
	if st := n.Status(); st.State != "Starting" || st.Error == "" || st.ExitNodeActive {
		t.Fatalf("empty legacy file interpreted as None: %+v", st)
	}
}
