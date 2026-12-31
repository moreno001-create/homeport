package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"homeport/internal/auth"
	"homeport/internal/state"
)

func (r *rig) end(name string, at time.Time) {
	_ = r.srv.Store.Update(func(d *state.Data) error { u, _ := d.User(name); u.Ends = at; return nil })
}

func signedIn(r *rig, name, password string) *browser {
	b := r.browser()
	b.do("POST", "https://home.test/login", url.Values{"name": {name}, "password": {password}}, nil)
	return b
}

// A guest only opens the apps chosen for them, and none of it once their time is over.
func TestGuestAccounts(t *testing.T) {
	r := newRig(t)
	mine := r.install("whoami", "who.example.test", &state.Access{Groups: []string{"family"}})
	all := r.install("mealie", "meals.example.test", &state.Access{Groups: []string{"all"}})
	tomorrow := time.Now().AddDate(0, 0, 1).Format(day)
	add := `{"name":"carol","password":"open sesame 1","apps":["whoami"],"ends":"` + tomorrow + `"}`
	if w := r.local(t, "POST", "/api/users", add); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"ends":"`+tomorrow+`"`) {
		t.Fatalf("adding a guest: %d %s", w.Code, w.Body)
	}
	carol := signedIn(r, "carol", "open sesame 1")
	signIn(t, carol, mine)
	if w := carol.verify(mine.ID, mine.Domain, "/"); w.Code != http.StatusOK || w.Header().Get("Remote-User") != "carol" {
		t.Errorf("the guest's own app: %d", w.Code)
	}
	signIn(t, carol, all)
	if w := carol.verify(all.ID, all.Domain, "/"); w.Code != http.StatusForbidden {
		t.Errorf("an app for all users isn't for guests: %d", w.Code)
	}
	if w := carol.do("GET", "https://home.test/", nil, nil); !strings.Contains(w.Body.String(), "who.example.test") || strings.Contains(w.Body.String(), "meals.example.test") || strings.Contains(w.Body.String(), "https://ai.home.test/") {
		t.Errorf("the guest's portal: %s", w.Body)
	}
	if w := carol.do("GET", "https://ai.home.test/api/ai/me", nil, nil); w.Code == http.StatusOK {
		t.Errorf("the AI page's API let a guest in: %s", w.Body)
	}

	// The time is over: every sign-in there was stops at once, and there's no new one.
	r.end("carol", time.Now().Add(-time.Second))
	if w := carol.verify(mine.ID, mine.Domain, "/"); w.Code != http.StatusFound {
		t.Errorf("an ended guest at the app: %d", w.Code)
	}
	if w := carol.do("GET", "https://home.test/", nil, nil); w.Header().Get("Location") != "/login" {
		t.Errorf("an ended guest at the portal: %d", w.Code)
	}
	w := r.browser().do("POST", "https://home.test/login", url.Values{"name": {"carol"}, "password": {"open sesame 1"}}, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "has ended") || len(w.Result().Cookies()) != 0 {
		t.Errorf("an ended guest signing in: %d %s", w.Code, w.Body)
	}
	if w := r.browser().do("POST", "https://home.test/login", url.Values{"name": {"carol"}, "password": {"wrong"}}, nil); strings.Contains(w.Body.String(), "ended") {
		t.Error("someone without the password learns that the account ended")
	}
	if _, err := r.srv.newSession(w, "carol", "home.test", ""); err != errEnded {
		t.Errorf("a session for an ended guest (a passkey, a second step): %v", err)
	}

	// Refusals.
	for body, why := range map[string]string{
		`{"ends":"2020-01-01"}`:                    "the past",
		`{"ends":"soon"}`:                          "not a day",
		`{"apps":["nothing"]}`:                     "no such app",
		`{"admin":true}`:                           "a guest admin",
		`{"admin":true,"ends":"` + tomorrow + `"}`: "a guest admin at once",
	} {
		if w := r.local(t, "PATCH", "/api/users/carol", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", why, w.Code, w.Body)
		}
	}
	if w := r.local(t, "PATCH", "/api/users/alice", `{"ends":"`+tomorrow+`"}`); w.Code != http.StatusBadRequest {
		t.Errorf("an end for an admin: %d", w.Code)
	}
	// More time, and then an ordinary account.
	if w := r.local(t, "PATCH", "/api/users/carol", `{"ends":"`+tomorrow+`"}`); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"ended":true`) {
		t.Errorf("more time: %d %s", w.Code, w.Body)
	}
	if w := r.local(t, "PATCH", "/api/users/carol", `{"ends":"","admin":true}`); w.Code != http.StatusOK {
		t.Errorf("no longer a guest: %d %s", w.Code, w.Body)
	}
}

// An app's own sign-in (OpenID Connect) ends with the guest account too: no new tokens, no refresh, and none that
// outlives it.
func TestGuestsAndOIDC(t *testing.T) {
	r := newRig(t)
	app := r.install("nextcloud", "cloud.example.test", nil)
	secret := app.Secrets["oidc_client_secret"]
	_ = r.srv.Store.Update(func(d *state.Data) error { u, _ := d.User("bob"); u.Apps = []string{app.ID}; return nil })
	soon := time.Now().Add(10 * time.Minute)
	r.end("bob", soon)
	bob := signedIn(r, "bob", "battery staple")
	code := func() string {
		w := bob.do("GET", authorizeURL("nextcloud", ncRedirect, ""), nil, nil)
		loc, _ := url.Parse(w.Header().Get("Location"))
		return loc.Query().Get("code")
	}
	trade := func(code string) (int, map[string]any) {
		return bob.tokenRequest(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {ncRedirect}}, "nextcloud", secret)
	}
	status, tok := trade(code())
	if status != http.StatusOK {
		t.Fatalf("a guest signs in to the app: %d %v", status, tok)
	}
	for _, name := range []string{"id_token", "access_token"} {
		if c, err := r.srv.Signer.Verify(tok[name].(string)); err != nil || int64(c["exp"].(float64)) > soon.Unix() {
			t.Errorf("%s outlives the account: %v %v", name, c["exp"], err)
		}
	}
	r.srv.Store.Read(func(d *state.Data) {
		if _, ok := d.Session(auth.TokenHash(bob.cookies["home.test"])); !ok {
			t.Error("no session")
		}
	})
	unused := code()
	r.end("bob", time.Now().Add(-time.Second))
	if status, _ := trade(unused); status != http.StatusBadRequest {
		t.Errorf("a code from before the end: %d", status)
	}
	if status, _ := bob.tokenRequest(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}}, "nextcloud", secret); status != http.StatusBadRequest {
		t.Errorf("a refresh after the end: %d", status)
	}
	if w := bob.do("GET", "https://home.test/oidc/userinfo", nil, map[string]string{"Authorization": "Bearer " + tok["access_token"].(string)}); w.Code != http.StatusUnauthorized {
		t.Errorf("userinfo after the end: %d", w.Code)
	}
}

func (r *rig) invite(t *testing.T, body string) inviteView {
	t.Helper()
	w := r.local(t, "POST", "/api/invites", body)
	var v inviteView
	if _ = json.Unmarshal(w.Body.Bytes(), &v); w.Code != http.StatusCreated || !strings.HasPrefix(v.Link, "https://home.test/invite/") {
		t.Fatalf("inviting: %d %s", w.Code, w.Body)
	}
	return v
}

func joining(name string, more ...string) url.Values {
	v := url.Values{"name": {name}, "displayName": {"Someone New"}, "password": {"long enough 1"}, "again": {"long enough 1"}}
	for i := 0; i+1 < len(more); i += 2 {
		v.Set(more[i], more[i+1])
	}
	return v
}

func TestInvitations(t *testing.T) {
	r := newRig(t)
	app := r.install("whoami", "who.example.test", &state.Access{Groups: []string{"work"}})
	for body, why := range map[string]string{
		`{"days":7,"groups":["admins"]}`: "an invitation for an admin",
		`{"days":7,"groups":["all"]}`:    "a built-in group",
		`{"days":7,"apps":["nothing"]}`:  "no such app",
		`{"days":0}`:                     "no time",
		`{"days":31}`:                    "too long",
		`{"days":7,"ends":"2020-01-01"}`: "a guest in the past",
	} {
		if w := r.local(t, "POST", "/api/invites", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", why, w.Code, w.Body)
		}
	}
	bob := signedIn(r, "bob", "battery staple")
	if w := bob.do("GET", "https://home.test/api/invites", nil, map[string]string{"X-Homeport": "1"}); w.Code != http.StatusForbidden {
		t.Errorf("only admins see invitations: %d", w.Code)
	}

	v := r.invite(t, `{"days":7,"note":"Dave","groups":["family"],"apps":["whoami"]}`)
	token := strings.TrimPrefix(v.Link, "https://home.test/invite/")
	r.srv.Store.Read(func(d *state.Data) {
		if i := d.Invites(); len(i) != 1 || i[0].Hash != auth.TokenHash(token) || strings.Contains(i[0].Hash+i[0].ID, token) {
			t.Errorf("only a hash is kept: %+v", i)
		}
	})
	if w := r.local(t, "GET", "/api/invites", ""); strings.Contains(w.Body.String(), token) || !strings.Contains(w.Body.String(), "Dave") {
		t.Errorf("the list: %s", w.Body)
	}
	dave := r.browser()
	if w := dave.do("GET", v.Link, nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "You&#39;re invited") && !strings.Contains(w.Body.String(), "You're invited") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("the page: %d %s", w.Code, w.Body)
	}
	_ = r.srv.Store.Update(func(d *state.Data) error { d.AddUser(state.User{Name: "erin"}); d.DeleteUser("erin"); return nil })
	for why, form := range map[string]url.Values{
		"a taken name":            joining("bob"),
		"a deleted person's name": joining("erin"),
		"a reserved name":         joining("admin"),
		"a bad name":              joining("../x"),
		"a short password":        joining("dave", "password", "short", "again", "short"),
		"different passwords":     joining("dave", "again", "something else 1"),
	} {
		if w := dave.do("POST", v.Link, form, nil); w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: %d", why, w.Code)
		}
	}
	// Whatever is sent along, the account is what the admin chose.
	w := dave.do("POST", v.Link, joining("Dave", "admin", "true", "groups", "admins", "apps", "other", "ends", "", "email", "alice@example.test"), nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("joining: %d %s", w.Code, w.Body)
	}
	r.srv.Store.Read(func(d *state.Data) {
		u, ok := d.User("dave")
		if !ok || u.Admin || u.Email != "" || len(u.Groups) != 1 || u.Groups[0] != "family" || len(u.Apps) != 1 || u.Apps[0] != app.ID || u.Guest() {
			t.Errorf("the account: %+v", u)
		}
	})
	signIn(t, dave, app)
	if w := dave.verify(app.ID, app.Domain, "/"); w.Code != http.StatusOK {
		t.Errorf("dave at the chosen app: %d", w.Code)
	}
	if w := dave.do("GET", "https://home.test/admin", nil, nil); w.Code != http.StatusForbidden {
		t.Errorf("dave at the admin panel: %d", w.Code)
	}
	if w := r.browser().do("POST", v.Link, joining("frank"), nil); w.Code != http.StatusNotFound {
		t.Errorf("a link works once: %d", w.Code)
	}

	// Withdrawn, run out, and for a guest.
	v = r.invite(t, `{"days":1}`)
	if w := r.local(t, "DELETE", "/api/invites/"+v.ID, ""); w.Code != http.StatusNoContent {
		t.Errorf("withdrawing: %d", w.Code)
	}
	if w := r.browser().do("POST", v.Link, joining("frank"), nil); w.Code != http.StatusNotFound {
		t.Errorf("a withdrawn link: %d", w.Code)
	}
	r.srv.Store.Update(func(d *state.Data) error {
		d.AddInvite(state.Invite{ID: "old", Hash: auth.TokenHash("late"), Expires: time.Now().Add(-time.Second)})
		return nil
	})
	if w := r.browser().do("POST", "https://home.test/invite/late", joining("frank"), nil); w.Code != http.StatusNotFound {
		t.Errorf("a link that ran out: %d", w.Code)
	}
	last := time.Now().AddDate(0, 0, 3).Format(day)
	v = r.invite(t, `{"days":7,"ends":"`+last+`"}`)
	if w := r.browser().do("POST", v.Link, joining("frank"), nil); w.Code != http.StatusSeeOther {
		t.Errorf("a guest joining: %d", w.Code)
	}
	if w := r.local(t, "GET", "/api/users", ""); !strings.Contains(w.Body.String(), `"ends":"`+last+`"`) {
		t.Errorf("the guest's last day: %s", w.Body)
	}
	if w := r.browser().do("GET", "https://who.example.test/invite/x", nil, nil); w.Code != http.StatusNotFound {
		t.Errorf("on an app's domain: %d", w.Code)
	}
}

func TestInvitationsAtOnceAndGuessing(t *testing.T) {
	r := newRig(t)
	v := r.invite(t, `{"days":7}`)
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for _, name := range []string{"dan", "eve", "fay", "gil"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := r.browser().do("POST", v.Link, joining(name), nil); w.Code == http.StatusSeeOther {
				mu.Lock()
				made++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if made != 1 {
		t.Errorf("%d accounts from one link", made)
	}
	last := 0
	for range 30 {
		last = r.browser().do("GET", "https://home.test/invite/guess", nil, nil).Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("guessing goes on: %d", last)
	}
}

// Another app that gets a removed app's id isn't open to the people chosen for the first one.
func TestRemovedAppsAreForgotten(t *testing.T) {
	r := newRig(t)
	_ = r.srv.Store.Update(func(d *state.Data) error {
		d.AddApp(state.App{ID: "wiki"})
		u, _ := d.User("bob")
		u.Apps = []string{"wiki", "other"}
		d.AddInvite(state.Invite{ID: "i", Apps: []string{"wiki"}, Expires: time.Now().Add(time.Hour)})
		d.DeleteApp("wiki")
		if u, _ := d.User("bob"); len(u.Apps) != 1 || u.Apps[0] != "other" || len(d.Invites()[0].Apps) != 0 {
			t.Errorf("%v %v", u.Apps, d.Invites())
		}
		return nil
	})
}
