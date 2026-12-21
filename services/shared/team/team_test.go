package team

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for s, ok := range map[string]bool{"acme": true, "a": true, "team42": true, "abcdefghijkl": true,
		"": false, "abcdefghijklm": false, "a-b": false, "Acme": false, "a.b": false, "a b": false, "a\n": false} {
		if _, err := Parse(s); (err == nil) != ok {
			t.Errorf("Parse(%q) err = %v, want ok %v", s, err, ok)
		}
	}
}

func TestUserOf(t *testing.T) {
	long := strings.Repeat("x", MaxUser) + "-9"
	for _, c := range []struct {
		team     ID
		atespace string
		user     string
		ok       bool
	}{
		{"acme", "acme-u-jane", "jane", true},
		{"acme", "acme-u-jane-2", "jane-2", true},
		{"acme", ID("acme").Atespace("u-x"), "u-x", true},
		{"abcdefghijkl", ID("abcdefghijkl").Atespace(long), long, true}, // the longest of each still fits a label
		{"acme", "globex-u-jane", "", false},                            // another team
		{"acme", "acme2-u-jane", "", false},                             // a team whose ID starts with ours
		{"acme", "u-jane", "", false},                                   // from before teams
		{"acme", "acme-u-", "", false},
		{"acme", "acme-jane", "", false},
		{"acme", "acme-u-Jane", "", false},
		{"acme", "acme-u-jane/../x", "", false},
		{"acme", "acme-u-jane-", "", false},
		{"acme", "acme-u-" + strings.Repeat("x", 57), "", false}, // longer than a label
		{"acme", "", "", false},
		{"", "-u-jane", "", false}, // no team configured: nothing is ours
	} {
		if user, ok := c.team.UserOf(c.atespace); user != c.user || ok != c.ok {
			t.Errorf("%q.UserOf(%q) = %q, %v, want %q, %v", c.team, c.atespace, user, ok, c.user, c.ok)
		}
	}
}
