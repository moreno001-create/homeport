package state

import (
	"slices"
	"time"
)

// Guest says whether this is a guest account: one with an end date, that only opens the apps chosen for it (not those
// for all users).
func (u User) Guest() bool { return !u.Ends.IsZero() }

// Ended says whether a guest account's time is over: it can't sign in, and what it was signed in to stops.
func (u User) Ended() bool { return u.Guest() && !time.Now().Before(u.Ends) }

// Until is when something given to this user runs out: at t, or when their account ends if that's sooner.
func (u User) Until(t time.Time) time.Time {
	if u.Guest() && u.Ends.Before(t) {
		return u.Ends
	}
	return t
}

// Invite is a link that lets someone make their own account, once. What the account may open is decided when the link is
// made; it's never an admin. Only a hash of the link's secret is kept.
type Invite struct {
	ID      string    `json:"id"` // to list and withdraw it by
	Hash    string    `json:"hash"`
	Note    string    `json:"note,omitempty"` // who it's for, for the admins
	Groups  []string  `json:"groups,omitempty"`
	Apps    []string  `json:"apps,omitempty"`
	Ends    time.Time `json:"ends,omitzero"` // for a guest account: when it ends
	By      string    `json:"by"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
}

// Invites are the links that can still be used.
func (v *Data) Invites() []Invite {
	var out []Invite
	for _, i := range v.d.Invites {
		if i.usable() {
			out = append(out, i)
		}
	}
	return out
}

func (i Invite) usable() bool {
	now := time.Now()
	return now.Before(i.Expires) && (i.Ends.IsZero() || now.Before(i.Ends))
}

func (v *Data) AddInvite(i Invite) {
	v.d.Invites = append(filter(v.d.Invites, Invite.usable), i)
}

// Invite is the link with this hash, if it can still be used.
func (v *Data) Invite(hash string) (Invite, bool) {
	for _, i := range v.d.Invites {
		if i.Hash == hash && i.usable() {
			return i, true
		}
	}
	return Invite{}, false
}

// DeleteInvite withdraws a link, or uses it up.
func (v *Data) DeleteInvite(id string) bool {
	n := len(v.d.Invites)
	v.d.Invites = filter(v.d.Invites, func(i Invite) bool { return i.ID != id })
	return len(v.d.Invites) != n
}

// WasUser says whether there was once a user with this name. Apps may still have their things, so nobody can pick the
// name for themselves.
func (v *Data) WasUser(name string) bool { return slices.Contains(v.d.Gone, name) }

// dropApp forgets an app that was removed wherever it was chosen for someone: another app may get its id later.
func (v *Data) dropApp(id string) {
	other := func(x string) bool { return x != id }
	for i := range v.d.Users {
		v.d.Users[i].Apps = filter(slices.Clone(v.d.Users[i].Apps), other)
	}
	for i := range v.d.Invites {
		v.d.Invites[i].Apps = filter(slices.Clone(v.d.Invites[i].Apps), other)
	}
}

// Alerts is who's told when something is wrong, and what they've been told.
type Alerts struct {
	Devices []AlertDevice `json:"devices,omitempty"`
	// Ntfy is a topic's address on an ntfy server (https://ntfy.sh/something), which gets the alerts too.
	Ntfy string `json:"ntfy,omitempty"`
	// Open is what's wrong now, by what it's about: told once, and once more when it's over.
	Open map[string]Alert `json:"open,omitempty"`
}

// AlertDevice is an admin's browser that shows alerts (Web Push).
type AlertDevice struct {
	User     string    `json:"user"`
	Name     string    `json:"name"` // "Safari on iPhone"
	Endpoint string    `json:"endpoint"`
	Key      string    `json:"p256dh"`
	Auth     string    `json:"auth"`
	Added    time.Time `json:"added"`
}

// Alert is one thing that's wrong.
type Alert struct {
	Title  string    `json:"title"`
	Detail string    `json:"detail,omitempty"`
	Over   string    `json:"over,omitempty"` // what's said when it's over
	Since  time.Time `json:"since"`
}

// Alerts is the alerts' settings.
func (v *Data) Alerts() *Alerts { return &v.d.Alerts }

// ForgetDevice stops alerts to a browser.
func (a *Alerts) ForgetDevice(endpoint string) {
	a.Devices = slices.DeleteFunc(slices.Clone(a.Devices), func(d AlertDevice) bool { return d.Endpoint == endpoint })
}

// AutoUpdate is updating apps by themselves at night.
type AutoUpdate struct {
	// Time is when ("04:00", this server's time; "" for never).
	Time string   `json:"time,omitempty"`
	Skip []string `json:"skip,omitempty"` // apps left alone
	// LastDay is the day it last ran ("2026-10-12").
	LastDay string `json:"lastDay,omitempty"`
	// Refused is the version of an app that didn't start here, so it isn't tried again every night.
	Refused map[string]string `json:"refused,omitempty"`
	// Results are the last updates, newest first.
	Results []AutoResult `json:"results,omitempty"`
}

// AutoResult is how one app's update at night went.
type AutoResult struct {
	App     string    `json:"app"`
	Name    string    `json:"name"`
	When    time.Time `json:"when"`
	Outcome string    `json:"outcome"` // "updated", "back" (it didn't start: back on the version before), "failed" or "skipped"
	Detail  string    `json:"detail,omitempty"`
}

func (v *Data) AutoUpdate() *AutoUpdate { return &v.d.AutoUpdate }
