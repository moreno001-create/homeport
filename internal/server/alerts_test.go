package server

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"homeport/internal/certs"
	"homeport/internal/state"
	"homeport/internal/storage"
)

// mailbox stands in for the push services and ntfy.
type mailbox struct {
	mu     sync.Mutex
	got    []string // "host title"
	status int
	down   bool
}

func (m *mailbox) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return nil, errors.New("no internet")
	}
	what := r.Header.Get("Title")
	if r.Header.Get("Content-Encoding") == "aes128gcm" {
		what = fmt.Sprintf("sealed %d", len(body))
	}
	m.got = append(m.got, r.URL.Host+" "+what)
	return &http.Response{StatusCode: m.status, Body: http.NoBody, Header: http.Header{}}, nil
}

func (m *mailbox) all() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.got...)
}

// await waits for n messages, and a moment longer for ones that shouldn't come.
func (m *mailbox) await(t *testing.T, n int) []string {
	t.Helper()
	for range 200 {
		if len(m.all()) >= n {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	got := m.all()
	if len(got) != n {
		t.Errorf("%d messages instead of %d: %q", len(got), n, got)
	}
	return got
}

func catchAlerts(t *testing.T, r *rig) *mailbox {
	m := &mailbox{status: 200}
	old, again := alertClient.Transport, alertAgain
	alertClient.Transport, alertAgain = m, []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
	t.Cleanup(func() { r.srv.telling.Wait(); alertClient.Transport, alertAgain = old, again })
	return m
}

func deviceJSON(t *testing.T, endpoint string) string {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"endpoint": endpoint, "p256dh": url64.EncodeToString(k.PublicKey().Bytes()), "auth": url64.EncodeToString(make([]byte, 16)), "name": "Safari on iPhone"})
	return string(b)
}

func TestSeal(t *testing.T) { // the example of RFC 8291
	d := func(s string) []byte {
		b, err := url64.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	mine, err := ecdh.P256().NewPrivateKey(d("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := seal([]byte("When I grow up, I want to be a watermelon"), d("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"), d("BTBZMqHH6r4Tts7J_aSIgg"), mine, d("DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"; url64.EncodeToString(got) != want {
		t.Errorf("%s", url64.EncodeToString(got))
	}
}

func TestPushTicketAndPlaces(t *testing.T) {
	r := newRig(t)
	key, err := r.srv.signingKey()
	if err != nil {
		t.Fatal(err)
	}
	x, err := ticket(key, "https://fcm.googleapis.com/fcm/send/abc")
	if err != nil {
		t.Fatal(err)
	}
	jwt, _, _ := strings.Cut(strings.TrimPrefix(x, "vapid t="), ",")
	parts := strings.Split(jwt, ".")
	sig, _ := url64.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the ticket's signature is wrong")
	}
	again := &Server{Store: r.srv.Store, Apps: r.srv.Apps}
	if k, err := again.signingKey(); err != nil || pushPublic(k) != pushPublic(key) {
		t.Error("the key changed", err)
	}
	for u, want := range map[string]bool{"https://fcm.googleapis.com/x": true, "https://web.push.apple.com/x": true, "http://fcm.googleapis.com/x": false, "https://127.0.0.1/x": false,
		"https://fcm.googleapis.com.evil.test/x": false, "https://evilpush.apple.com/x": false, "https://fcm.googleapis.com:8443/x": false, "https://a@fcm.googleapis.com/x": false} {
		if pushable(u) != want {
			t.Error(u)
		}
	}
}

func TestAlertDevices(t *testing.T) {
	r := newRig(t)
	box := catchAlerts(t, r)
	alice, bob := signedIn(r, "alice", "correct horse"), signedIn(r, "bob", "battery staple")
	post := func(b *browser, method, path, body string) (int, string) {
		w := b.send(method, "https://home.test"+path, body)
		return w.Code, w.Body.String()
	}
	good := deviceJSON(t, "https://web.push.apple.com/abc")
	if code, _ := post(bob, "POST", "/api/alerts/device", good); code != http.StatusForbidden {
		t.Errorf("someone who isn't an admin gets alerts: %d", code)
	}
	for _, bad := range []string{deviceJSON(t, "https://192.168.1.1/abc"), deviceJSON(t, "http://web.push.apple.com/abc"), `{"endpoint":"https://web.push.apple.com/abc","p256dh":"AAAA","auth":"AAAA"}`} {
		if code, _ := post(alice, "POST", "/api/alerts/device", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	if len(box.all()) != 0 {
		t.Errorf("something was sent: %q", box.all())
	}
	box.status = http.StatusGone
	if code, _ := post(alice, "POST", "/api/alerts/device", good); code != http.StatusGone || len(box.await(t, 1)) != 1 {
		t.Errorf("a device that isn't there: %d", code)
	}
	r.srv.Store.Read(func(d *state.Data) {
		if len(d.Alerts().Devices) != 0 {
			t.Error("a device that can't be reached is kept")
		}
	})
	box.status, box.got = 200, nil
	if code, body := post(alice, "POST", "/api/alerts/device", good); code != http.StatusCreated {
		t.Fatalf("turning alerts on: %d %s", code, body)
	}
	box.await(t, 1)
	_, list := post(alice, "GET", "/api/alerts", "")
	if !strings.Contains(list, "Safari on iPhone") || strings.Contains(list, "web.push.apple.com") {
		t.Errorf("the list (without addresses): %s", list)
	}

	// No longer an admin: no alerts. Deleted: forgotten.
	_ = r.srv.Store.Update(func(d *state.Data) error {
		d.AddUser(state.User{Name: "carol", Admin: true})
		u, _ := d.User("alice")
		u.Admin = false
		return nil
	})
	if sent, errs := r.srv.sendAlert(context.Background(), alertMessage{Title: "x"}, nil); sent != 0 || len(errs) != 0 {
		t.Errorf("sent to someone who's no admin now: %d %v", sent, errs)
	}
	_ = r.srv.Store.Update(func(d *state.Data) error { u, _ := d.User("alice"); u.Admin = true; return nil })
	box.mu.Lock()
	box.status = http.StatusGone
	box.mu.Unlock()
	r.srv.sendAlert(context.Background(), alertMessage{Title: "x"}, nil)
	r.srv.Store.Read(func(d *state.Data) {
		if len(d.Alerts().Devices) != 0 {
			t.Error("a device that turned them off is still kept")
		}
	})
	_ = r.srv.Store.Update(func(d *state.Data) error {
		d.Alerts().Devices = []state.AlertDevice{{User: "alice"}, {User: "carol"}}
		d.DeleteUser("alice")
		if n := len(d.Alerts().Devices); n != 1 {
			t.Errorf("%d devices after deleting alice", n)
		}
		return nil
	})
}

func TestNtfy(t *testing.T) {
	r := newRig(t)
	box := catchAlerts(t, r)
	for _, bad := range []string{"ntfy.sh/x", "ftp://ntfy.sh/x", "https://ntfy.sh/", "https://ntfy.sh/a/b", "https://a:b@ntfy.sh/x", "https://ntfy.sh/x?y=1"} {
		if w := r.local(t, "PUT", "/api/alerts/ntfy", `{"address":"`+bad+`"}`); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	if w := r.local(t, "POST", "/api/alerts/test", ""); w.Code != http.StatusBadRequest {
		t.Errorf("a test to nobody: %d", w.Code)
	}
	box.status = 403
	if w := r.local(t, "PUT", "/api/alerts/ntfy", `{"address":"https://ntfy.example.test/home"}`); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "403") {
		t.Errorf("a topic that refuses: %d %s", w.Code, w.Body)
	}
	box.status = 200
	if w := r.local(t, "PUT", "/api/alerts/ntfy", `{"address":"https://ntfy.example.test/home"}`); w.Code != http.StatusNoContent {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := r.local(t, "POST", "/api/alerts/test", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sent":1`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func withNtfy(r *rig) {
	_ = r.srv.Store.Update(func(d *state.Data) error { d.Alerts().Ntfy = "https://ntfy.example.test/home"; return nil })
}

func TestToldOncePerProblem(t *testing.T) {
	r := newRig(t)
	withNtfy(r)
	box := catchAlerts(t, r)
	what := fate(over)
	gone := func(string) fate { return what }
	bad := map[string]state.Alert{"x": {Title: "X is broken", Over: "X works again"}}
	for range 3 {
		r.srv.report("thing", bad, gone)
	}
	if got := box.await(t, 1); got[0] != "ntfy.example.test X is broken" {
		t.Errorf("%q", got)
	}
	// After a restart it still knows.
	store, err := state.Open(r.srv.Store.Path())
	if err != nil {
		t.Fatal(err)
	}
	(&Server{Store: store, Apps: r.srv.Apps}).report("thing", bad, gone)
	// Another area's report, or a look that couldn't tell, changes nothing.
	r.srv.report("other", nil, gone)
	what = unsure
	r.srv.report("thing", nil, gone)
	box.await(t, 1)
	what = over
	for range 3 {
		r.srv.report("thing", nil, gone)
	}
	if got := box.await(t, 2); got[1] != "ntfy.example.test X works again" {
		t.Errorf("%q", got)
	}
	// Not a problem any more, but not over either: nothing is said.
	r.srv.report("thing", bad, gone)
	box.await(t, 3)
	what = moot
	r.srv.report("thing", nil, gone)
	box.await(t, 3)
	r.srv.Store.Read(func(d *state.Data) {
		if len(d.Alerts().Open) != 0 {
			t.Errorf("%v", d.Alerts().Open)
		}
	})
}

// Without the internet an alert is sent again later, unless it's over by then.
func TestAlertsAreSentAgain(t *testing.T) {
	r := newRig(t)
	withNtfy(r)
	box := catchAlerts(t, r)
	alertAgain = []time.Duration{100 * time.Millisecond, 100 * time.Millisecond}
	set := func(down bool) { box.mu.Lock(); box.down = down; box.mu.Unlock() }
	set(true)
	r.srv.report("thing", map[string]state.Alert{"x": {Title: "X"}, "y": {Title: "Y"}}, nil)
	time.Sleep(20 * time.Millisecond)
	r.srv.report("thing", map[string]state.Alert{"x": {Title: "X"}}, func(string) fate { return moot })
	set(false)
	if got := box.await(t, 1); got[0] != "ntfy.example.test X" {
		t.Errorf("%q", got)
	}
	time.Sleep(150 * time.Millisecond)
	box.await(t, 1)
}

func TestWhatAlertsWatch(t *testing.T) {
	r := newRig(t)
	withNtfy(r)
	box := catchAlerts(t, r)
	titles := func(n int) string {
		return strings.ReplaceAll(strings.Join(box.await(t, n), "|"), "ntfy.example.test ", "")
	}

	// A drive.
	free := int64(5 << 30)
	r.srv.drives = func(context.Context) ([]storage.Drive, error) {
		return []storage.Drive{{Mount: "/", Mounted: true, System: true, Size: 100 << 30, Free: free}, {Mount: "/media/films", Mounted: true, Size: 100 << 30, Free: 0}}, nil
	}
	r.srv.watchDrives(context.Background())
	free = 11 << 30 // a bit more than the limit isn't over yet
	r.srv.watchDrives(context.Background())
	box.await(t, 1)
	free = 40 << 30
	r.srv.watchDrives(context.Background())
	if got := titles(2); got != "The server's own drive is nearly full|There's room again on the server's own drive" {
		t.Error(got) // and nothing about a drive Homeport doesn't use
	}

	// Backups, and their test.
	set := func(ok, testOK bool) {
		_ = r.srv.Store.Update(func(d *state.Data) error {
			d.Backup().Destinations = []state.BackupDestination{{ID: "n", Name: "NAS", LastRun: time.Now(), LastOK: ok, LastTest: time.Now(), TestOK: testOK}}
			return nil
		})
		r.srv.watchBackups()
	}
	set(false, true)
	set(false, true)
	box.await(t, 3)
	set(true, false)
	if got := titles(5); !strings.Contains(got, "The backup to NAS didn't work") || !strings.Contains(got, "Backups to NAS work again") || !strings.Contains(got, "didn't pass the test") {
		t.Error(got)
	}
	_ = r.srv.Store.Update(func(d *state.Data) error { d.Backup().Destinations = nil; return nil })
	r.srv.watchBackups()
	box.await(t, 5)

	// Certificates: one problem for all the names on one, none for Caddy's own.
	until := time.Now().Add(5 * 24 * time.Hour)
	r.srv.liveCert = func(context.Context, string) certs.Status { return certs.Status{Info: certs.Info{NotAfter: until}} }
	r.srv.watchCerts(context.Background())
	box.await(t, 5)
	_ = r.srv.Store.Update(func(d *state.Data) error {
		d.Settings().TLS, d.Settings().MainDomain = state.TLSLetsEncrypt, "example.org"
		d.AddDomain(state.Domain{Name: "example.org"})
		return nil
	})
	r.install("whoami", "who.example.org", nil)
	r.srv.watchCerts(context.Background())
	r.srv.watchCerts(context.Background())
	box.await(t, 6)
	until = time.Time{} // Caddy didn't answer
	r.srv.watchCerts(context.Background())
	box.await(t, 6)
	until = time.Now().Add(80 * 24 * time.Hour)
	r.srv.watchCerts(context.Background())
	if got := titles(7); !strings.Contains(got, "runs out soon") || !strings.HasSuffix(got, "was renewed") {
		t.Error(got)
	}
}
