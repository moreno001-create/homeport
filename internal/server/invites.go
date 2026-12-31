package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"homeport/internal/auth"
	"homeport/internal/state"
)

// MARK: Guests and invitations
//
// A guest account ends on a date the admin sets, and only opens the apps chosen for it. An invitation is a link that
// works once: whoever has it picks their own user name and password, and the account may open what the admin chose
// when making the link. It never makes an admin.

var errEnded = errors.New("this guest account has ended")

const day = "2006-01-02"

// endOf reads a guest account's last day ("2026-10-31") as the moment it ends: the end of that day, here. "" is no end.
func endOf(last string) (time.Time, error) {
	if last == "" {
		return time.Time{}, nil
	}
	t, err := time.ParseInLocation(day, last, time.Local)
	if err != nil {
		return time.Time{}, errors.New(`the last day looks like "2026-10-31"`)
	}
	t = t.AddDate(0, 0, 1)
	if !t.After(time.Now()) {
		return time.Time{}, errors.New("the last day can't be in the past")
	}
	return t, nil
}

// lastDay is the day a guest account that ends at t works last ("" for no end).
func lastDay(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Add(-time.Second).Format(day)
}

// knownApps checks the apps chosen for someone (called inside Update).
func knownApps(d *state.Data, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if _, ok := d.App(id); !ok {
			return nil, fmt.Errorf("there's no app %q", id)
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Server) inviteRoutes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/invites", guard(s.listInvites))
	mux.HandleFunc("POST /api/invites", guard(s.addInvite))
	mux.HandleFunc("DELETE /api/invites/{id}", guard(s.deleteInvite))
}

func (s *Server) invitePages(mux *http.ServeMux) {
	mux.HandleFunc("GET /invite/{token}", s.invitePage)
	mux.HandleFunc("POST /invite/{token}", s.acceptInvite)
}

type inviteView struct {
	ID      string    `json:"id"`
	Note    string    `json:"note"`
	Groups  []string  `json:"groups"`
	Apps    []string  `json:"apps"`
	Ends    string    `json:"ends,omitempty"`
	By      string    `json:"by"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	Link    string    `json:"link,omitempty"` // only when it's made: it isn't kept
}

func viewInvite(i state.Invite) inviteView {
	return inviteView{ID: i.ID, Note: i.Note, Groups: append([]string{}, i.Groups...), Apps: append([]string{}, i.Apps...),
		Ends: lastDay(i.Ends), By: i.By, Created: i.Created, Expires: i.Expires}
}

func (s *Server) listInvites(w http.ResponseWriter, r *http.Request) {
	out := []inviteView{}
	s.Store.Read(func(d *state.Data) {
		for _, i := range d.Invites() {
			out = append(out, viewInvite(i))
		}
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) addInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Note   string   `json:"note"`
		Groups []string `json:"groups"`
		Apps   []string `json:"apps"`
		Ends   string   `json:"ends"`
		Days   int      `json:"days"` // how long the link works
	}
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if in.Days < 1 || in.Days > 30 {
		writeError(w, http.StatusBadRequest, errors.New("the link can work for 1 to 30 days"))
		return
	}
	groups, err := cleanGroups(in.Groups)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ends, err := endOf(in.Ends)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if len(in.Note) > 100 {
		writeError(w, http.StatusBadRequest, errors.New("the note can be at most 100 characters"))
		return
	}
	token := auth.NewToken()
	now := time.Now()
	i := state.Invite{ID: auth.NewToken()[:12], Hash: auth.TokenHash(token), Note: in.Note, Groups: groups, Ends: ends,
		By: actor(r).Name, Created: now, Expires: now.AddDate(0, 0, in.Days)}
	err = s.Store.Update(func(d *state.Data) error {
		if d.Settings().MainDomain == "" {
			return errors.New("set the server up first")
		}
		if len(d.Invites()) >= 50 {
			return errors.New("50 invitations are waiting: withdraw some first")
		}
		if i.Apps, err = knownApps(d, in.Apps); err != nil {
			return err
		}
		d.AddInvite(i)
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	v := viewInvite(i)
	v.Link = "https://" + s.address(s.settings().MainDomain) + "/invite/" + token
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) deleteInvite(w http.ResponseWriter, r *http.Request) {
	err := s.Store.Update(func(d *state.Data) error {
		if !d.DeleteInvite(r.PathValue("id")) {
			return state.ErrNotFound
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusNotFound, errors.New("that invitation was used, withdrawn or ran out already"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// invited finds the invitation a link is for, or shows that it doesn't work (any more). Guessing counts as wrong
// passwords do.
func (s *Server) invited(w http.ResponseWriter, r *http.Request) (state.Invite, bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer") // the address is the secret
	ip := clientIP(r)
	if s.tooManyBadLogins(ip) {
		w.WriteHeader(http.StatusTooManyRequests)
		renderPage(w, "invite", pageData{Title: "Invitation", Main: s.settings().MainDomain, Error: "Too many tries from this address. Wait a few minutes and try again."})
		return state.Invite{}, false
	}
	var i state.Invite
	var ok bool
	s.Store.Read(func(d *state.Data) { i, ok = d.Invite(auth.TokenHash(r.PathValue("token"))) })
	if !ok {
		s.noteBadLogin(ip)
		s.inviteGone(w)
	}
	return i, ok
}

func (s *Server) inviteGone(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	renderPage(w, "invite", pageData{Title: "Invitation", Main: s.settings().MainDomain,
		Error: "This invitation doesn't work any more: it was used, withdrawn or ran out. Ask for a new one."})
}

func (s *Server) invitePage(w http.ResponseWriter, r *http.Request) {
	if !s.onMain(w, r) {
		return
	}
	if i, ok := s.invited(w, r); ok {
		renderPage(w, "invite", pageData{Title: "Invitation", Main: s.settings().MainDomain, Invite: true, Until: untilText(i.Ends)})
	}
}

func untilText(ends time.Time) string {
	if ends.IsZero() {
		return ""
	}
	return ends.Local().Add(-time.Second).Format("Monday 2 January 2006")
}

// reservedNames could be taken for Homeport itself or an app's own admin.
var reservedNames = []string{"root", "admin", "administrator", "homeport", "assistant", "system", "guest", "owner", "support"}

var errInviteGone = errors.New("no such invitation")

// acceptInvite makes the account. What it may open comes from the invitation alone, whatever is sent with it.
func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	if !s.onMain(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	i, ok := s.invited(w, r)
	if !ok {
		return
	}
	in := newUser{Name: r.PostFormValue("name"), DisplayName: r.PostFormValue("displayName"), Password: r.PostFormValue("password")}
	fail := func(err error) {
		w.WriteHeader(http.StatusBadRequest)
		renderPage(w, "invite", pageData{Title: "Invitation", Main: s.settings().MainDomain, Invite: true, Until: untilText(i.Ends),
			Error: strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + ".", Name: in.Name, DisplayName: in.DisplayName})
	}
	if len(in.DisplayName) > 100 {
		fail(errors.New("that name is too long"))
		return
	}
	if in.Password != r.PostFormValue("again") {
		fail(errors.New("the two passwords aren't the same"))
		return
	}
	u, err := in.build()
	if err != nil {
		fail(err)
		return
	}
	err = s.Store.Update(func(d *state.Data) error {
		// Looked up again: of two people pressing the button at once, one gets the account.
		i, ok := d.Invite(i.Hash)
		if !ok {
			return errInviteGone
		}
		if _, taken := d.User(u.Name); taken || d.WasUser(u.Name) || slices.Contains(reservedNames, u.Name) {
			return fmt.Errorf("the user name %s is taken: pick another one", u.Name)
		}
		u.Groups, u.Apps, u.Ends, u.Admin = i.Groups, i.Apps, i.Ends, false
		d.DeleteInvite(i.ID)
		d.AddUser(u)
		return nil
	})
	if errors.Is(err, errInviteGone) {
		s.inviteGone(w)
		return
	}
	if err != nil {
		fail(err)
		return
	}
	log.Printf("%s joined with an invitation from %s", u.Name, i.By)
	if _, err := s.newSession(w, u.Name, host(r), ""); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
