package server

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"homeport/internal/state"
)

// MARK: Uptime
//
// Homeport looks at every app once a minute and keeps when each was down, for 90 days (uptime.json). An app counts as
// down from the second look in a row that finds it so, as an update or a restart takes a moment. Stopped on purpose,
// it isn't down. When Homeport itself wasn't running (or the machine was off or asleep) nobody knows, and it says so.

const (
	watchEvery = time.Minute
	keepUptime = 90 * 24 * time.Hour
	// A longer gap than this between two looks is time nobody was looking.
	watchGap = 5 * time.Minute
)

// span is a stretch of time (To is zero while it lasts).
type span struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to,omitzero"`
	// Why: "stopped", "partly running", "unknown" (Docker didn't answer), or "purpose" (an admin stopped it).
	Why string `json:"why,omitempty"`
}

type appTimes struct {
	Since time.Time `json:"since"` // looked at since
	Down  []span    `json:"down,omitempty"`
	first time.Time // a first look that found it down
}

type uptimeData struct {
	Last time.Time            `json:"last"` // the last look
	Apps map[string]*appTimes `json:"apps"`
	Off  []span               `json:"off,omitempty"` // nobody was looking
}

type uptime struct {
	mu sync.Mutex
	d  *uptimeData
}

func (s *Server) uptimePath() string { return filepath.Join(s.stateDir(), "uptime.json") }

// uptimes is the history (called with the lock held).
func (s *Server) uptimes() *uptimeData {
	if s.uptime.d == nil {
		d := &uptimeData{}
		if b, err := os.ReadFile(s.uptimePath()); err == nil {
			if err := json.Unmarshal(b, d); err != nil {
				log.Printf("The uptime history can't be read, so it starts again: %v", err)
				d = &uptimeData{}
			}
		}
		if d.Apps == nil {
			d.Apps = map[string]*appTimes{}
		}
		s.uptime.d = d
	}
	return s.uptime.d
}

// Watch looks at the server every minute until ctx ends: the apps for the uptime history, and what admins are told
// about.
func (s *Server) Watch(ctx context.Context) {
	wait := 2 * time.Minute // Docker starts the apps after a restart
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = watchEvery
		if s.settings().MainDomain == "" {
			continue // not set up yet
		}
		s.watchApps(ctx, time.Now())
		s.watchBackups()
		s.watchUpdates()
		if n%15 == 0 {
			s.watchDrives(ctx)
		}
		if n%(6*60) == 0 {
			s.watchCerts(ctx)
		}
		n++
	}
}

// watchApps looks at every app once.
func (s *Server) watchApps(ctx context.Context, now time.Time) {
	var list []state.App
	s.Store.Read(func(d *state.Data) { list = d.Apps() })
	backingUp := s.Backup != nil && s.Backup.Running() != ""
	status := make([]string, len(list))
	var wg sync.WaitGroup
	turn := make(chan struct{}, 4)
	for i, a := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			turn <- struct{}{}
			defer func() { <-turn }()
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			status[i] = s.Apps.Status(ctx, a.ID)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}

	s.uptime.mu.Lock()
	d := s.uptimes()
	begin := d.Last.IsZero()
	if gap := now.Sub(d.Last); !begin && gap > watchGap {
		d.Off = append(d.Off, span{From: d.Last, To: now})
	}
	d.Last = now
	down, there := map[string]state.Alert{}, map[string]bool{}
	left, silent := map[string]bool{}, false // left: can't be judged now
	var running, onPurpose []string
	for i, a := range list {
		there[a.ID] = true
		t := d.Apps[a.ID]
		if a.Unfinished != "" || backingUp && status[i] != "running" { // a job is on it, or it's paused for its backup
			left[a.ID] = true
			if t != nil {
				t.first = time.Time{}
			}
			continue
		}
		if t == nil {
			t = &appTimes{Since: now}
			d.Apps[a.ID] = t
		}
		if begin && status[i] == "stopped" { // stopped before anyone was looking: somebody's choice
			a.Stopped = true
			onPurpose = append(onPurpose, a.ID)
		}
		var last *span
		if n := len(t.Down); n > 0 && t.Down[n-1].To.IsZero() {
			last = &t.Down[n-1]
		}
		if status[i] == "running" {
			t.first = time.Time{}
			if last != nil {
				last.To = now
			}
			if a.Stopped {
				running = append(running, a.ID)
			}
			continue
		}
		why := status[i]
		if a.Stopped {
			why = "purpose"
		}
		switch {
		case last != nil && last.Why == "unknown" && why != "unknown" && why != "purpose" && t.first.IsZero():
			t.first = now // Docker is back, and starts the apps one after another
			left[a.ID] = true
			continue
		case last != nil && (last.Why == "purpose") == (why == "purpose"):
			last.Why, t.first = why, time.Time{}
		case last != nil:
			last.To = now
			t.Down = append(t.Down, span{From: now, Why: why})
		case why == "purpose":
			t.Down = append(t.Down, span{From: now, Why: why})
		case t.first.IsZero():
			t.first = now
			left[a.ID] = true
			continue
		default:
			t.Down = append(t.Down, span{From: t.first, Why: why})
			t.first = time.Time{}
		}
		switch why {
		case "purpose":
		case "unknown":
			silent = true
			left[a.ID] = true
		default:
			title, detail := a.Name+" stopped", "Start it again on the Apps page; its log usually says why it stopped."
			if why == "partly running" {
				title, detail = a.Name+" is only partly running", "Some of its parts stopped; its log usually says why."
			}
			down[a.ID] = state.Alert{Title: title, Detail: detail, Over: a.Name + " is running again", Since: t.Down[len(t.Down)-1].From}
		}
	}
	d.prune(now, there)
	b, err := json.Marshal(d)
	s.uptime.mu.Unlock()
	if err == nil {
		err = writeWhole(s.uptimePath(), b)
	}
	if err != nil {
		log.Printf("The uptime history wasn't saved: %v", err)
	}
	for _, id := range running {
		s.Apps.SetStopped(id, false)
	}
	for _, id := range onPurpose {
		s.Apps.SetStopped(id, true)
	}

	// Docker itself not answering is one problem, not one for every app.
	docker := map[string]state.Alert{}
	if silent {
		docker["silent"] = state.Alert{Title: "Docker doesn't answer", Detail: "Nobody can tell how the apps are, and they may be down. Is Docker running?", Over: "Docker answers again"}
	}
	s.report("docker", docker, func(string) fate {
		if len(left) > 0 {
			return unsure
		}
		return over
	})
	stopped := map[string]bool{}
	s.Store.Read(func(d *state.Data) {
		for _, a := range d.Apps() {
			stopped[a.ID] = a.Stopped
		}
	})
	s.report("app", down, func(id string) fate {
		switch {
		case !there[id] || stopped[id]:
			return moot
		case left[id]:
			return unsure
		}
		return over
	})
}

func writeWhole(path string, b []byte) error {
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// prune forgets apps that were removed, and what's older than 90 days.
func (d *uptimeData) prune(now time.Time, there map[string]bool) {
	maps.DeleteFunc(d.Apps, func(id string, _ *appTimes) bool { return !there[id] })
	old := func(x span) bool { return !x.To.IsZero() && now.Sub(x.To) > keepUptime }
	for _, t := range d.Apps {
		t.Down = slices.DeleteFunc(t.Down, old)
	}
	d.Off = slices.DeleteFunc(d.Off, old)
}

// overlap is how much of a and b (to now if they last) falls between from and to.
func overlap(spans []span, from, to, now time.Time, count func(span) bool) (sum time.Duration) {
	for _, x := range spans {
		if !count(x) {
			continue
		}
		a, b := x.From, x.To
		if b.IsZero() {
			b = now
		}
		if a.Before(from) {
			a = from
		}
		if b.After(to) {
			b = to
		}
		if b.After(a) {
			sum += b.Sub(a)
		}
	}
	return sum
}

func (s *Server) uptimeRoutes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/uptime", guard(s.uptimeView))
}

type uptimeDay struct {
	Day     string `json:"day"`
	Down    int    `json:"down"`    // minutes
	Watched int    `json:"watched"` // minutes it was looked at and meant to run
}

type uptimeApp struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	State string      `json:"state"` // "up", "down", "purpose" (stopped on purpose) or "unknown"
	Since time.Time   `json:"since"`
	Up    float64     `json:"up"`   // percent of the last 30 days it was up, of the time it was looked at (-1: none yet)
	Down  int         `json:"down"` // minutes down in the last 30 days
	Days  []uptimeDay `json:"days"` // oldest first, today last
	Spans []span      `json:"spans"`
}

func (s *Server) uptimeView(w http.ResponseWriter, r *http.Request) {
	names := map[string]string{}
	s.Store.Read(func(d *state.Data) {
		for _, a := range d.Apps() {
			names[a.ID] = a.Name
		}
	})
	now := time.Now()
	s.uptime.mu.Lock()
	defer s.uptime.mu.Unlock()
	d := s.uptimes()
	out := []uptimeApp{}
	for id, t := range d.Apps {
		if names[id] != "" {
			out = append(out, t.view(id, names[id], d.Off, d.Last, now))
		}
	}
	slices.SortFunc(out, func(a, b uptimeApp) int {
		if a.Name != b.Name {
			return map[bool]int{true: -1, false: 1}[a.Name < b.Name]
		}
		return map[bool]int{true: -1, false: 1}[a.ID < b.ID]
	})
	off := slices.Clone(d.Off)
	slices.Reverse(off)
	res := map[string]any{"apps": out, "off": append([]span{}, off[:min(len(off), 50)]...)}
	if !d.Last.IsZero() {
		res["last"] = d.Last
	}
	writeJSON(w, http.StatusOK, res)
}

const uptimeDays = 30

func (t *appTimes) view(id, name string, off []span, last, now time.Time) uptimeApp {
	v := uptimeApp{ID: id, Name: name, State: "up", Since: t.Since, Up: -1, Days: []uptimeDay{}, Spans: slices.Clone(t.Down)}
	slices.Reverse(v.Spans)
	v.Spans = append([]span{}, v.Spans[:min(len(v.Spans), 50)]...)
	if n := len(t.Down); n > 0 && t.Down[n-1].To.IsZero() {
		switch t.Down[n-1].Why {
		case "purpose", "unknown":
			v.State = t.Down[n-1].Why
		default:
			v.State = "down"
		}
	}
	end := last // what came after the last look isn't known
	if end.After(now) {
		end = now
	}
	isDown := func(x span) bool { return x.Why != "purpose" }
	onPurpose := func(x span) bool { return x.Why == "purpose" }
	all := func(span) bool { return true }
	var watched, down time.Duration
	y, m, today := now.Date()
	for i := uptimeDays - 1; i >= 0; i-- {
		from := time.Date(y, m, today-i, 0, 0, 0, 0, now.Location())
		to := time.Date(y, m, today-i+1, 0, 0, 0, 0, now.Location())
		x := uptimeDay{Day: from.Format(day)}
		if from.Before(t.Since) {
			from = t.Since
		}
		if to.After(end) {
			to = end
		}
		if to.After(from) {
			// While nobody was looking, being down doesn't count either (the two can overlap).
			lost := overlap(off, from, to, now, all)
			dn := overlap(t.Down, from, to, now, isDown) - lapped(t.Down, off, from, to, now, isDown)
			w := to.Sub(from) - lost - (overlap(t.Down, from, to, now, onPurpose) - lapped(t.Down, off, from, to, now, onPurpose))
			watched, down = watched+w, down+dn
			x.Watched, x.Down = int(w.Round(time.Minute).Minutes()), int(dn.Round(time.Minute).Minutes())
		}
		v.Days = append(v.Days, x)
	}
	v.Down = int(down.Round(time.Minute).Minutes())
	if watched > 0 {
		v.Up = 100 * float64(watched-down) / float64(watched)
	}
	return v
}

// lapped is how much of the spans that count falls in the time nobody was looking.
func lapped(spans, off []span, from, to, now time.Time, count func(span) bool) (sum time.Duration) {
	for _, x := range off {
		a, b := x.From, x.To
		if a.Before(from) {
			a = from
		}
		if b.After(to) {
			b = to
		}
		if b.After(a) {
			sum += overlap(spans, a, b, now, count)
		}
	}
	return sum
}
