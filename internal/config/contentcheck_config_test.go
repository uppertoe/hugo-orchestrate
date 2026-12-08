package config

import (
	"strings"
	"testing"
)

// build.content_check takes enforce or warn, and a site that leaves it out
// is enforced. These tests assume BuildSpec.ContentCheck (string), filled in
// by ParseSites.
func TestContentCheckSetting(t *testing.T) {
	cases := map[string]string{
		"": "enforce",
		"    build:\n      content_check: enforce\n": "enforce",
		"    build:\n      content_check: warn\n":    "warn",
	}
	for extra, want := range cases {
		yaml := "sites:\n  - slug: a\n    repo: https://github.com/org/a.git\n" + extra
		sites, err := ParseSites([]byte(yaml), envMap(nil))
		if err != nil {
			t.Fatalf("%q: %v", extra, err)
		}
		if got := sites[0].Build.ContentCheck; got != want {
			t.Errorf("%q: content_check = %q, want %q", extra, got, want)
		}
	}
}

// Anything else is refused at load, so a typo can never switch the check off.
func TestContentCheckSettingRefusesOtherValues(t *testing.T) {
	for _, v := range []string{"off", "false", "none", "Warn", "ENFORCE", "'warn '", "disabled"} {
		yaml := "sites:\n  - slug: a\n    repo: https://github.com/org/a.git\n    build:\n      content_check: " + v + "\n"
		_, err := ParseSites([]byte(yaml), envMap(nil))
		if err == nil {
			t.Errorf("content_check %q was accepted", v)
			continue
		}
		if !strings.Contains(err.Error(), "content_check") {
			t.Errorf("content_check %q: error %q does not name the setting", v, err)
		}
	}
}
