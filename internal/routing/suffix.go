// Package routing contains host-side validation of control-plane routing data.
package routing

import (
	"regexp"
	"strings"

	"golang.org/x/net/publicsuffix"
)

var suffixRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidSuffix refuses public parents (including multi-label and private PSL
// entries), not just bare TLDs. Custom Headscale domains remain supported.
func ValidSuffix(s string) bool {
	if s == "" || len(s) > 253 || s == "ts.net" || !suffixRE.MatchString(s) {
		return false
	}
	parent, _ := publicsuffix.PublicSuffix(s)
	return parent != s
}

func CleanSuffix(s string) string {
	s = strings.Trim(s, ".")
	if !ValidSuffix(s) {
		return ""
	}
	return s
}
