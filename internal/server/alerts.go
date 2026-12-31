package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"homeport/internal/certs"
	"homeport/internal/state"
	"homeport/internal/storage"
)

// MARK: Alerts
//
// Admins are told when an app stops, a drive fills up, a backup fails, an update at night doesn't work or a certificate
// is about to run out: on the devices they turned alerts on for (Web Push, push.go), and on an ntfy topic if there's
// one. Each problem is told once, and once more when it's over. What's wrong now is kept with the settings, so a restart
// doesn't tell it again.

func (s *Server) alertRoutes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/alerts", guard(s.alertsView))
	mux.HandleFunc("POST /api/alerts/device", guard(s.addAlertDevice))
	mux.HandleFunc("DELETE /api/alerts/device/{id}", guard(s.dropAlertDevice))
	mux.HandleFunc("PUT /api/alerts/ntfy", guard(s.setNtfy))
	mux.HandleFunc("POST /api/alerts/test", guard(s.testAlerts))
}

// worker is the page's helper in the browser that shows alerts, also when the page is closed. It's served from the
// top, since a worker only looks after pages below its own address.
func (s *Server) worker(w http.ResponseWriter, r *http.Request) {
	b, err := webFiles.ReadFile("web/worker.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

// deviceID names a device without its address, which is what lets others send to it.
func deviceID(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:8])
}

func (s *Server) alertsView(w http.ResponseWriter, r *http.Request) {
	key, err := s.signingKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	type device struct {
		ID    string    `json:"id"`
		User  string    `json:"user"`
		Name  string    `json:"name"`
		Added time.Time `json:"added"`
	}
	devices, open := []device{}, []state.Alert{}
	var ntfy string
	s.Store.Read(func(d *state.Data) {
		a := d.Alerts()
		ntfy = a.Ntfy
		for _, x := range a.Devices {
			devices = append(devices, device{deviceID(x.Endpoint), x.User, x.Name, x.Added})
		}
		for _, x := range a.Open {
			open = append(open, x)
		}
	})
	slices.SortFunc(open, func(a, b state.Alert) int { return cmp.Or(b.Since.Compare(a.Since), strings.Compare(a.Title, b.Title)) })
	writeJSON(w, http.StatusOK, map[string]any{"key": pushPublic(key), "devices": devices, "ntfy": ntfy, "open": open})
}

func (s *Server) addAlertDevice(w http.ResponseWriter, r *http.Request) {
	var in struct{ Endpoint, P256dh, Auth, Name string }
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(headerSafe(in.Name))
	x := state.AlertDevice{User: actor(r).Name, Name: cmp.Or(name[:min(len(name), 60)], "A browser"), Endpoint: in.Endpoint, Key: in.P256dh, Auth: in.Auth, Added: time.Now()}
	if err := checkDevice(x); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// The first message shows whether it works; a device that can't be reached isn't kept.
	text := "You'll hear about problems here."
	s.Store.Read(func(d *state.Data) {
		if n := len(d.Alerts().Open); n > 0 {
			text += fmt.Sprintf(" There's something wrong now: the admin panel says what (%d).", n)
		}
	})
	err := s.pushTo(r.Context(), x, alertMessage{Title: "Alerts are on for this device", Text: text, Tag: "on"}.json())
	if errors.Is(err, errDeviceGone) {
		writeError(w, http.StatusGone, err) // the page asks its browser for a new address then
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	err = s.Store.Update(func(d *state.Data) error {
		if u, ok := d.User(x.User); !ok || !u.Admin {
			return errors.New("alerts are for this server's admins")
		}
		a := d.Alerts()
		a.ForgetDevice(x.Endpoint) // also another admin's, who used this browser before
		if len(a.Devices) >= 50 {
			return errors.New("50 devices get alerts already: remove some first")
		}
		a.Devices = append(a.Devices, x)
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": deviceID(x.Endpoint)})
}

func (s *Server) dropAlertDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = s.Store.Update(func(d *state.Data) error {
		a := d.Alerts()
		for _, x := range slices.Clone(a.Devices) {
			if deviceID(x.Endpoint) == id {
				a.ForgetDevice(x.Endpoint)
			}
		}
		return nil
	})
	w.WriteHeader(http.StatusNoContent)
}

var topicRe = regexp.MustCompile(`^/[-_A-Za-z0-9]{1,64}$`)

func ntfyAddress(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !topicRe.MatchString(u.Path) {
		return "", errors.New("the ntfy address looks like https://ntfy.sh/your-topic")
	}
	return u.String(), nil
}

func (s *Server) setNtfy(w http.ResponseWriter, r *http.Request) {
	var in struct{ Address string }
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	to, err := ntfyAddress(in.Address)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if to != "" {
		if err := sendNtfy(r.Context(), to, alertMessage{Title: "Alerts are on for this topic", Text: "You'll hear about problems with " + s.settings().MainDomain + " here."}); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
	}
	if err := s.Store.Update(func(d *state.Data) error { d.Alerts().Ntfy = to; return nil }); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) testAlerts(w http.ResponseWriter, r *http.Request) {
	sent, errs := s.sendAlert(r.Context(), alertMessage{Title: "Test", Text: "Alerts from " + s.settings().MainDomain + " arrive here.", Tag: "test"}, nil)
	if sent+len(errs) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("no device or ntfy address gets alerts yet"))
		return
	}
	var bad []string
	for to, err := range errs {
		bad = append(bad, to+": "+err.Error())
	}
	slices.Sort(bad)
	writeJSON(w, http.StatusOK, map[string]any{"sent": sent, "failed": append([]string{}, bad...)})
}

// --- sending

type alertMessage struct {
	Title  string `json:"title"`
	Text   string `json:"text"`
	Tag    string `json:"tag"` // a later message about the same thing takes the place of the earlier one
	urgent bool
}

func (m alertMessage) json() []byte {
	if r := []rune(m.Text); len(r) > 400 {
		m.Text = string(r[:399]) + "…"
	}
	b, _ := json.Marshal(m)
	return b
}

func sendNtfy(ctx context.Context, to string, m alertMessage) error {
	req, err := http.NewRequestWithContext(ctx, "POST", to, strings.NewReader(m.Text))
	if err != nil {
		return err
	}
	req.Header.Set("Title", mime.QEncoding.Encode("utf-8", m.Title))
	req.Header.Set("Tags", map[bool]string{true: "warning", false: "white_check_mark"}[m.urgent])
	if m.urgent {
		req.Header.Set("Priority", "high")
	}
	res, err := alertClient.Do(req)
	if err != nil {
		return errors.New("the ntfy server can't be reached")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("the ntfy server answered %d", res.StatusCode)
	}
	return nil
}

// sendAlert sends a message to every admin's devices and the ntfy topic (or only to those in to, by id), and says what
// didn't work.
func (s *Server) sendAlert(ctx context.Context, m alertMessage, to []string) (sent int, errs map[string]error) {
	var devices []state.AlertDevice
	var ntfy string
	s.Store.Read(func(d *state.Data) {
		for _, x := range d.Alerts().Devices {
			if u, ok := d.User(x.User); ok && u.Admin && (to == nil || slices.Contains(to, x.Endpoint)) {
				devices = append(devices, x)
			}
		}
		if ntfy = d.Alerts().Ntfy; to != nil && !slices.Contains(to, ntfy) {
			ntfy = ""
		}
	})
	errs = map[string]error{}
	for _, x := range devices {
		err := s.pushTo(ctx, x, m.json())
		if errors.Is(err, errDeviceGone) {
			_ = s.Store.Update(func(d *state.Data) error { d.Alerts().ForgetDevice(x.Endpoint); return nil })
		}
		if err != nil {
			errs[x.Name+" ("+x.User+")"] = err
			continue
		}
		sent++
	}
	if ntfy != "" {
		if err := sendNtfy(ctx, ntfy, m); err != nil {
			errs["ntfy"] = err
		} else {
			sent++
		}
	}
	return sent, errs
}

// alertAgain is how long to wait before sending an alert again when nothing took it (the internet was down, say).
var alertAgain = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// tell sends an alert in the background. When nobody at all could be reached it tries again later, as long as wanted
// says that it still matters.
func (s *Server) tell(m alertMessage, wanted func() bool) {
	again := alertAgain
	s.telling.Go(func() {
		for i := 0; ; i++ {
			sent, errs := s.sendAlert(context.Background(), m, nil)
			for to, err := range errs {
				log.Printf("The alert %q didn't reach %s: %v", m.Title, to, err)
			}
			if sent > 0 || len(errs) == 0 || i == len(again) {
				return
			}
			time.Sleep(again[i])
			if !wanted() {
				return
			}
		}
	})
}

// fate is what becomes of a problem that isn't seen now.
type fate int

const (
	over   fate = iota // it's over: say so
	unsure             // it couldn't be checked: leave it
	moot               // it doesn't matter any more (the app was removed or stopped on purpose): forget it quietly
)

// report takes what's wrong now in one area ("app", "drive"…, by what it's about), tells what's new and what's over, and
// says nothing about the rest. gone decides about problems that aren't there any more.
func (s *Server) report(area string, now map[string]state.Alert, gone func(about string) fate) {
	prefix := area + ":"
	var fresh, ended []string
	var ends []state.Alert
	s.Store.Read(func(d *state.Data) {
		open := d.Alerts().Open
		for about := range now {
			if _, known := open[prefix+about]; !known {
				fresh = append(fresh, about)
			}
		}
		for key, a := range open {
			about, mine := strings.CutPrefix(key, prefix)
			if _, still := now[about]; !mine || still {
				continue
			}
			switch gone(about) {
			case over:
				ends = append(ends, a)
				ended = append(ended, key)
			case moot:
				ends = append(ends, state.Alert{})
				ended = append(ended, key)
			}
		}
	})
	if len(fresh)+len(ended) == 0 {
		return
	}
	slices.Sort(fresh)
	err := s.Store.Update(func(d *state.Data) error {
		a := d.Alerts()
		if a.Open == nil {
			a.Open = map[string]state.Alert{}
		}
		for _, about := range fresh {
			x := now[about]
			if x.Since.IsZero() {
				x.Since = time.Now()
			}
			a.Open[prefix+about] = x
		}
		for _, key := range ended {
			delete(a.Open, key)
		}
		return nil
	})
	if err != nil {
		log.Printf("Alerts: %v", err) // the next look tries again
		return
	}
	for _, about := range fresh {
		x, key := now[about], prefix+about
		s.tell(alertMessage{Title: x.Title, Text: x.Detail, Tag: key, urgent: true}, func() bool {
			still := false
			s.Store.Read(func(d *state.Data) { _, still = d.Alerts().Open[key] })
			return still
		})
	}
	for i, key := range ended {
		if x := ends[i]; x.Title != "" {
			s.tell(alertMessage{Title: cmp.Or(x.Over, "Over: "+x.Title), Text: "It lasted " + lasted(time.Since(x.Since)) + ".", Tag: key}, func() bool { return true })
		}
	}
}

// lasted says how long something took, roughly.
func lasted(d time.Duration) string {
	n, unit := int(d.Round(time.Minute).Minutes()), "minute"
	switch {
	case n < 1:
		return "less than a minute"
	case n >= 2*24*60:
		n, unit = int(d.Round(24*time.Hour).Hours()/24), "day"
	case n >= 2*60:
		n, unit = int(d.Round(time.Hour).Hours()), "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// --- what's looked at

// watchBackups: a place whose last backup or test didn't work.
func (s *Server) watchBackups() {
	now := map[string]state.Alert{}
	known := map[string]bool{}
	s.Store.Read(func(d *state.Data) {
		for _, x := range d.Backup().Destinations {
			known[x.ID], known["test-"+x.ID] = !x.Off, true
			if !x.Off && !x.LastRun.IsZero() && !x.LastOK {
				now[x.ID] = state.Alert{Title: "The backup to " + x.Name + " didn't work", Detail: x.LastError, Over: "Backups to " + x.Name + " work again", Since: x.LastRun}
			}
			if !x.LastTest.IsZero() && !x.TestOK {
				now["test-"+x.ID] = state.Alert{Title: "The backups at " + x.Name + " didn't pass the test", Detail: x.TestError, Over: "The backups at " + x.Name + " pass the test again", Since: x.LastTest}
			}
		}
	})
	s.report("backup", now, func(about string) fate {
		if known[about] {
			return over
		}
		return moot
	})
}

// driveFull says whether a drive is nearly full: under a tenth of it free, or 50 GB on a big one. Once it is, it takes a
// bit more than that to be over, so a drive at the edge isn't told about again and again.
func driveFull(size, free int64, already bool) bool {
	limit := min(size/10, 50<<30)
	if already {
		limit += limit / 4
	}
	return size > 0 && free < limit
}

// watchDrives looks at the drives Homeport's things are on.
func (s *Server) watchDrives(ctx context.Context) {
	look := s.drives
	if look == nil {
		look = func(ctx context.Context) ([]storage.Drive, error) { return storage.Drives(ctx, s.stateDir()) }
	}
	drives, err := look(ctx)
	if err != nil {
		return
	}
	paths := []string{s.stateDir()}
	open := map[string]bool{}
	s.Store.Read(func(d *state.Data) {
		for _, a := range d.Apps() {
			paths = append(paths, s.Apps.Dir(a.ID))
		}
		if p := d.Settings().NewAppsDrive; p != "" {
			paths = append(paths, p)
		}
		for _, x := range d.Backup().Destinations {
			if x.Kind == "local" && !x.Off {
				paths = append(paths, x.Path)
			}
		}
		for key := range d.Alerts().Open {
			open[key] = true
		}
	})
	now, seen := map[string]state.Alert{}, map[string]bool{}
	for _, p := range paths {
		x, ok := storage.DriveOf(drives, p)
		if !ok || seen[x.Mount] {
			continue
		}
		seen[x.Mount] = true
		if driveFull(x.Size, x.Free, open["drive:"+x.Mount]) {
			name := cmp.Or(x.Label, x.Mount)
			if x.System {
				name = "the server's own drive"
			}
			now[x.Mount] = state.Alert{Title: strings.ToUpper(name[:1]) + name[1:] + " is nearly full",
				Detail: fmt.Sprintf("%s free of %s. Apps can fail when it's full.", gib(x.Free), gib(x.Size)), Over: "There's room again on " + name}
		}
	}
	s.report("drive", now, func(mount string) fate {
		if seen[mount] {
			return over
		}
		return moot // unplugged, or nothing of Homeport's is on it now
	})
}

// certSoon is how long before a certificate runs out admins are told. Caddy and Homeport renew theirs a month ahead.
const certSoon = 14 * 24 * time.Hour

// watchCerts looks at the certificates sites are served with, except Caddy's own (renewed every few hours).
func (s *Server) watchCerts(ctx context.Context) {
	var names []string
	s.Store.Read(func(d *state.Data) {
		served := map[string]bool{d.Settings().MainDomain: true}
		for _, a := range d.Apps() {
			served[a.Domain] = true
		}
		for _, x := range d.Domains() {
			if served[x.Name] && effectiveCert(*d.Settings(), x) != state.CertInternal {
				names = append(names, x.Name)
			}
		}
	})
	live := s.liveCert
	if live == nil {
		live = func(ctx context.Context, name string) certs.Status {
			return certs.Live(ctx, cmp.Or(s.HTTPSAddr, "127.0.0.1:443"), name, nil)
		}
	}
	// One certificate can be for many names: that's one problem.
	soon, failed := map[string][]string{}, false
	for _, n := range names {
		c := live(ctx, n)
		if c.NotAfter.IsZero() {
			failed = true
			continue
		}
		if time.Until(c.NotAfter) < certSoon {
			about := c.NotAfter.UTC().Format(time.RFC3339)
			soon[about] = append(soon[about], n)
		}
	}
	now := map[string]state.Alert{}
	for about, list := range soon {
		until, _ := time.Parse(time.RFC3339, about)
		text := "It should have been renewed by now."
		title := "The certificate for " + list[0] + " runs out soon"
		if !until.After(time.Now()) {
			title = "The certificate for " + list[0] + " has run out"
		}
		if len(list) > 1 {
			text = "It's also for " + strings.Join(list[1:], ", ") + ". " + text
		}
		now[about] = state.Alert{Title: title, Detail: "On " + until.Local().Format("2 January 2006") + ". " + text, Over: "The certificate for " + list[0] + " was renewed"}
	}
	s.report("cert", now, func(string) fate {
		if failed {
			return unsure
		}
		return over
	})
}

// watchUpdates: apps whose last update at night didn't work, until one does.
func (s *Server) watchUpdates() {
	now := map[string]state.Alert{}
	known := map[string]bool{}
	s.Store.Read(func(d *state.Data) {
		seen := map[string]bool{}
		for _, a := range d.Apps() {
			known[a.ID] = true
		}
		for _, x := range d.AutoUpdate().Results { // newest first
			a, ok := d.App(x.App)
			if !ok || seen[x.App] || x.Outcome == "skipped" {
				continue
			}
			seen[x.App] = true
			if a.Updated.After(x.When) {
				continue // updated by hand since
			}
			switch x.Outcome {
			case "back":
				now[x.App] = state.Alert{Title: x.Name + " didn't start after its update", Detail: "It's back on the version before. " + x.Detail, Over: x.Name + " is updated now", Since: x.When}
			case "failed":
				now[x.App] = state.Alert{Title: x.Name + " couldn't be updated", Detail: x.Detail, Over: x.Name + " is updated now", Since: x.When}
			}
		}
	})
	s.report("update", now, func(id string) fate {
		if known[id] {
			return over
		}
		return moot
	})
}
