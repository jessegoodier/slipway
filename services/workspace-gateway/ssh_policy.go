package main

// Who may SSH to which workspace (AGENTS.md: Security policies in code: optimize for readability). Everything up to the
// store is pure. The settings page shows the decision; ssh_gateway.go enforces it.
//
//   Deployment: SSH_ACCESS is how the SSH gateway is reached: public, vpn, tailscale, or disabled.
//   Group:      admins turn SSH off for an SSO group (ssh_groups_off). Not listed: on.
//   User:       admins set one person on or off (users.ssh_access), which beats their groups. Not set: groups decide.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type sshMode string

const (
	sshDisabled  sshMode = "disabled"
	sshPublic    sshMode = "public"    // internet-facing load balancer
	sshVPN       sshMode = "vpn"       // internal load balancer, VPN addresses only
	sshTailscale sshMode = "tailscale" // a Tailscale node
)

// parseSSHMode reads SSH_ACCESS. Unset is disabled; a typo is an error, never an open door.
func parseSSHMode(v string) (sshMode, error) {
	switch m := sshMode(v); m {
	case "", sshDisabled:
		return sshDisabled, nil
	case sshPublic, sshVPN, sshTailscale:
		return m, nil
	}
	return sshDisabled, fmt.Errorf("SSH_ACCESS %q is not disabled, public, vpn or tailscale", v)
}

// A user's ssh_access.
const (
	sshUserInherit = ""
	sshUserOn      = "on"
	sshUserOff     = "off"
)

// sshAllowed decides whether a person may use SSH at all. "" allows; anything else is why not, for the user to read.
func sshAllowed(mode sshMode, admin bool, user string, groups []string, groupsOff map[string]bool) (denied string) {
	switch mode {
	case sshPublic, sshVPN, sshTailscale:
	default:
		return "SSH is turned off on this quark8s."
	}
	if !admin {
		return "SSH is for admins only."
	}
	switch user {
	case sshUserOn:
		return "" // an admin's explicit yes beats the groups
	case sshUserOff:
		return "An admin turned SSH off for you."
	case sshUserInherit:
	default:
		return "Your SSH setting is not valid. Ask an admin." // fail closed
	}
	for _, g := range groups {
		if groupsOff[g] { // one group that is off is enough: being in another group must not undo it
			return "SSH is turned off for your group " + g + "."
		}
	}
	return ""
}

// sshKeyAllowed: the offered key is one the user saved, or one from their GitHub account while that is switched on.
func sshKeyAllowed(ws *workspace, fingerprint string) bool {
	if slices.Contains(ws.SSHManualFPs, fingerprint) {
		return true
	}
	return ws.SSHGitHubPull && slices.Contains(ws.SSHGitHubFPs, fingerprint)
}

// sshFresh: SSH must not outlive the SSO session. Without this, a connection would resume a workspace the idle
// controller put to sleep because its owner stopped signing in. Never signed in is not fresh.
func sshFresh(ssoSeen, now time.Time, staleAfter time.Duration) bool {
	if staleAfter <= 0 { // SSO_STALE_AFTER=0: the freshness rule is off everywhere
		return true
	}
	return !ssoSeen.IsZero() && !isSSOStale(ssoSeen, now, staleAfter)
}

// sshHostSuffix makes `Host *.quark8s` in ~/.ssh/config match. It is never looked up in DNS.
const sshHostSuffix = ".quark8s"

// sshTarget is the workspace name for the host and port a client asks to be forwarded to: "" for the main one. Only
// the SSH port may be asked for, so the gateway can't be used to reach Quark or the pairing endpoint.
func sshTarget(host string, port uint32) (name string, ok bool) {
	if port != 22 && port != workspaceSSHPort { // 22: what ssh asks for by default
		return "", false
	}
	name = strings.TrimSuffix(strings.ToLower(host), sshHostSuffix)
	if name == actorName {
		return "", true
	}
	return name, validWorkspaceName(name)
}

// --- Where the switches are stored, and the admin form that sets them ---

type sshPolicyStore interface {
	SSHGroupsOff(ctx context.Context) (map[string]bool, error)
	SetSSHGroup(ctx context.Context, group string, on bool) error
	// SetSSHUser saves sshUserOn, sshUserOff or sshUserInherit for a user who has a workspace.
	SetSSHUser(ctx context.Context, user, setting string) error
}

func (d *pgRegistry) SSHGroupsOff(ctx context.Context) (map[string]bool, error) {
	rows, err := d.db.Query(ctx, `SELECT group_name FROM ssh_groups_off`)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var group string
	_, err = pgx.ForEachRow(rows, []any{&group}, func() error { out[group] = true; return nil })
	return out, err
}

func (d *pgRegistry) SetSSHGroup(ctx context.Context, group string, on bool) error {
	sql := `INSERT INTO ssh_groups_off (group_name) VALUES ($1) ON CONFLICT DO NOTHING`
	if on {
		sql = `DELETE FROM ssh_groups_off WHERE group_name = $1`
	}
	_, err := d.db.Exec(ctx, sql, group)
	return err
}

func (d *pgRegistry) SetSSHUser(ctx context.Context, user, setting string) error {
	return one(ctx, d.db, `UPDATE users SET ssh_access = $2 WHERE id = $1`, user, setting)
}

// sshDenied is why email (ws: their workspace, nil before they have one) may not use SSH; "" when they may. An
// unreadable policy denies.
func (g *gateway) sshDenied(ctx context.Context, ws *workspace, groups string) string {
	if g.sshMode == "" || g.sshMode == sshDisabled || g.sshPolicy == nil {
		return sshAllowed(sshDisabled, false, sshUserInherit, nil, nil)
	}
	off, err := g.sshPolicy.SSHGroupsOff(ctx)
	if err != nil {
		slog.Error("ssh policy", "err", err)
		return "Your SSH access could not be checked. Try again in a minute."
	}
	setting := sshUserInherit
	if ws != nil {
		setting = ws.SSHAccess
	}
	return sshAllowed(g.sshMode, g.admins.member([]string{groups}), setting, strings.Split(groups, ","), off)
}

const sshAccessPath = groupsPath + "/ssh" // POST, from the Groups page

// saveSSHAccess is the Groups page's SSH switches: group=<name> or user=<id>, and access=on|off (or "", a user only).
// serveAdmin has checked that the caller is an admin.
func (g *gateway) saveSSHAccess(w http.ResponseWriter, r *http.Request, email string) {
	if r.Method != http.MethodPost || !sameOrigin(r) {
		page(w, http.StatusForbidden, "Cross-origin request refused.")
		return
	}
	group, user, access := r.PostFormValue("group"), r.PostFormValue("user"), r.PostFormValue("access")
	e := requestLog{Email: email, Action: "ssh-access", Result: "ok"}
	var err error
	switch {
	case group != "" && g.recordsGroup(group) && user == "" && (access == sshUserOn || access == sshUserOff):
		e.Detail = "group " + group + ": " + access
		err = g.sshPolicy.SetSSHGroup(r.Context(), group, access == sshUserOn)
	case group == "" && dnsLabel.MatchString(user) && (access == sshUserOn || access == sshUserOff || access == sshUserInherit):
		e.User, e.Detail = user, "user "+user+": "+access
		err = g.sshPolicy.SetSSHUser(r.Context(), user, access)
	default:
		page(w, http.StatusBadRequest, "Not a valid SSH setting.")
		return
	}
	if err != nil {
		slog.Error("ssh access", "detail", e.Detail, "err", err)
		page(w, http.StatusServiceUnavailable, "Saving failed. Try again.")
		return
	}
	slog.Info("ssh access changed", "by", email, "detail", e.Detail)
	g.log(e)
	g.admin.forget()
	http.Redirect(w, r, groupsPath, http.StatusSeeOther)
}
