// Package team names everything that belongs to one slipway install. Several installs (one per team) share a cluster and
// its Substrate, so a team's ID is in every name that Substrate sees:
//
//	atespace          <team>-u-<user>            one per user
//	credential host   <team>.quark8s.internal    the team's github-credential-provider in ate-secret:// URIs
//
// An ID has no hyphen, so "a-u-b" can only be team "a", user "b": no team's prefix can match another team's atespace.
// Never reuse a retired team's ID: Substrate must not see an atespace name twice.
package team

import (
	"errors"
	"regexp"
	"strings"
)

// ID is a valid team ID. Get one from Parse.
type ID string

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9]{1,12}$`)
	userPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// MaxUser is the longest user id: 12 (team) + 3 ("-u-") + 45 + room for a "-9" suffix stays inside a 63-character label.
const MaxUser = 45

var ErrID = errors.New("a team ID is 1 to 12 lowercase letters and digits, without hyphens")

// Parse checks a team ID (the TEAM environment variable).
func Parse(s string) (ID, error) {
	if !idPattern.MatchString(s) {
		return "", ErrID
	}
	return ID(s), nil
}

func (t ID) prefix() string { return string(t) + "-u-" }

// Atespace is the Substrate atespace of one of the team's users.
func (t ID) Atespace(user string) string { return t.prefix() + user }

// UserOf is the user an atespace belongs to. Not ok: it is another team's, or not a user's atespace at all. Every
// service checks this before it acts on an atespace it was told about.
func (t ID) UserOf(atespace string) (user string, ok bool) {
	if !idPattern.MatchString(string(t)) { // the zero ID owns nothing
		return "", false
	}
	user, ok = strings.CutPrefix(atespace, t.prefix())
	if !ok || len(atespace) > 63 || !userPattern.MatchString(user) {
		return "", false
	}
	return user, true
}

// CredentialHost is the host of the team's ate-secret:// URIs, and its provider's name in atenet-egress's
// --credential-provider list.
func (t ID) CredentialHost() string { return string(t) + ".quark8s.internal" }
