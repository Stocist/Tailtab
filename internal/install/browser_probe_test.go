package install

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestInstalledBrowserDoesNotNeedAPreexistingNativeHostDirectory(t *testing.T) {
	for _, platform := range []string{"darwin", "linux"} {
		for _, browser := range []string{"Google Chrome", "Chromium", "Brave"} {
			t.Run(platform+"/"+browser, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("XDG_CONFIG_HOME", "")
				opts := Options{GOOS: platform, Home: home, ExePath: "/opt/tailtab", EdgeID: DefaultEdgeID, GeckoID: DefaultGeckoID}
				targets, err := Targets(opts)
				if err != nil {
					t.Fatal(err)
				}
				var target Target
				for _, candidate := range targets {
					if candidate.Browser == browser {
						target = candidate
						break
					}
				}
				if target.Dir == "" {
					t.Fatal("missing browser target")
				}
				// Existing profile, no previous native-messaging extension.
				if err := os.MkdirAll(filepath.Join(filepath.Dir(target.Dir), "Default"), 0o700); err != nil {
					t.Fatal(err)
				}
				written, err := Install(opts)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(written, target.Path()) {
					t.Fatalf("installer silently skipped %s", browser)
				}
				m := decode(t, target.Path())
				if m.Path != opts.ExePath || !slices.Contains(m.AllowedOrigins, "chrome-extension://"+ChromeStoreID+"/") {
					t.Fatalf("wrong native-host registration: %+v", m)
				}
				if _, err := Install(opts); err != nil {
					t.Fatalf("repeat install: %v", err)
				}
			})
		}
	}
}

func TestOptionalBrowserProbeReportsUnexpectedPathTypes(t *testing.T) {
	home := t.TempDir()
	opts := Options{GOOS: "darwin", Home: home, ExePath: "/opt/tailtab", EdgeID: DefaultEdgeID, GeckoID: DefaultGeckoID}
	root := filepath.Join(home, "Library", "Application Support", "Google", "Chrome")
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(opts); err == nil {
		t.Fatal("an invalid browser root was silently treated as absent")
	}
}

func TestLinuxOptionalBrowserRegistrationHonorsXDGConfigHome(t *testing.T) {
	home, config := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	if err := os.MkdirAll(filepath.Join(config, "google-chrome"), 0o700); err != nil {
		t.Fatal(err)
	}
	written, err := Install(Options{GOOS: "linux", Home: home, ExePath: "/opt/tailtab", EdgeID: DefaultEdgeID, GeckoID: DefaultGeckoID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(written, filepath.Join(config, "google-chrome", "NativeMessagingHosts", manifestFile)) {
		t.Fatal("XDG browser root was ignored")
	}
}
