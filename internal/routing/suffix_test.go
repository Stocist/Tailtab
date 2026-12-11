package routing

import "testing"

func TestRejectPublicSuffixesButKeepTailnetDomains(t *testing.T) {
	for _, suffix := range []string{"com", "co.uk", "github.io", "appspot.com", "ts.net", "", "bad_domain.example", "Co.Uk"} {
		if ValidSuffix(suffix) || CleanSuffix(suffix) != "" {
			t.Errorf("accepted public/malformed suffix %q", suffix)
		}
	}
	for _, suffix := range []string{"tail123.ts.net", "corp.example.com", "headscale.internal", "home.lan", "tenant.github.io", "tail123.example"} {
		if !ValidSuffix(suffix) || CleanSuffix("."+suffix+".") != suffix {
			t.Errorf("rejected custom tailnet suffix %q", suffix)
		}
	}
}
