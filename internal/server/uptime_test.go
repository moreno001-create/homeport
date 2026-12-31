package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"homeport/internal/state"
)

// dockerSays answers docker compose ps by app, for the rest like fakeRunner.
type dockerSays struct {
	fakeRunner
	state map[string]string // app id → container state ("" : docker doesn't answer)
}

func (f *dockerSays) Output(ctx context.Context, dir, name string, args ...string) (string, error) {
	for id, st := range f.state {
		if strings.Contains(strings.Join(args, " "), "-p hp-"+id+" ") && strings.Contains(strings.Join(args, " "), " ps ") {
			if st == "" {
				return "", context.DeadlineExceeded
			}
			return `{"State":"` + st + `","ExitCode":1}`, nil
		}
	}
	return `{"State":"running"}`, nil
}

func TestUptime(t *testing.T) {
	r := newRig(t)
	withNtfy(r)
	box := catchAlerts(t, r)
	for _, id := range []string{"wiki", "media", "off"} {
		_ = r.srv.Store.Update(func(d *state.Data) error { d.AddApp(state.App{ID: id, Name: strings.ToUpper(id)}); return nil })
	}
	docker := &dockerSays{state: map[string]string{"wiki": "running", "media": "running", "off": "exited"}}
	r.srv.Apps.Runner = docker
	at := time.Now().Add(-10 * time.Hour).Truncate(time.Second)
	look := func(minutes int) {
		for range minutes {
			r.srv.watchApps(context.Background(), at)
			at = at.Add(time.Minute)
		}
	}
	app := func(id string) uptimeApp {
		t.Helper()
		var v struct{ Apps []uptimeApp }
		if err := json.Unmarshal(r.local(t, "GET", "/api/uptime", "").Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		for _, a := range v.Apps {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("no %s", id)
		return uptimeApp{}
	}
	look(10)
	if a := app("off"); a.State != "purpose" {
		t.Errorf("stopped before anyone was looking: %+v", a)
	}
	// A moment (a restart) isn't being down.
	docker.state["wiki"] = "exited"
	look(1)
	docker.state["wiki"] = "running"
	look(9)
	if a := app("wiki"); a.Down != 0 || a.Up != 100 || len(a.Spans) != 0 {
		t.Errorf("after a restart: %+v", a)
	}
	box.await(t, 0)
	// Down for ten minutes: told once, and when it's over.
	docker.state["wiki"] = "exited"
	look(10)
	if a := app("wiki"); a.State != "down" {
		t.Errorf("%+v", a)
	}
	docker.state["wiki"] = "running"
	look(10)
	if got := box.await(t, 2); got[0] != "ntfy.example.test WIKI stopped" || got[1] != "ntfy.example.test WIKI is running again" {
		t.Errorf("%q", got)
	}
	if a := app("wiki"); a.State != "up" || a.Down != 10 || len(a.Spans) != 1 || math.Abs(a.Up-100*29.0/39) > 0.01 {
		t.Errorf("down 10 of 39 minutes: %+v", a)
	}
	// Stopped on purpose: not down, and nobody's told. Started by somebody else: no longer on purpose.
	docker.state["media"] = "exited"
	if err := r.srv.Apps.AppAction(context.Background(), "media", "stop"); err != nil {
		t.Fatal(err)
	}
	look(10)
	if a := app("media"); a.State != "purpose" || a.Down != 0 {
		t.Errorf("%+v", a)
	}
	docker.state["media"] = "running"
	look(2)
	docker.state["media"] = "exited"
	look(3)
	if got := box.await(t, 3); got[2] != "ntfy.example.test MEDIA stopped" {
		t.Errorf("%q", got)
	}
	if err := r.srv.Apps.AppAction(context.Background(), "media", "stop"); err != nil { // given up on
		t.Fatal(err)
	}
	look(2)
	box.await(t, 3)

	// Docker itself: one alert. When it's back, its apps get the time to start.
	docker.state = map[string]string{"wiki": "", "media": "", "off": ""}
	look(5)
	if got := box.await(t, 4); got[3] != "ntfy.example.test Docker doesn't answer" {
		t.Errorf("%q", got)
	}
	docker.state = map[string]string{"wiki": "exited", "media": "exited", "off": "exited"}
	look(1)
	docker.state["wiki"] = "running"
	look(2)
	if got := box.await(t, 5); got[4] != "ntfy.example.test Docker answers again" {
		t.Errorf("%q", got)
	}

	// Nobody was looking for an hour: that's not known, neither up nor down.
	before := app("wiki")
	at = at.Add(time.Hour)
	look(2)
	after := app("wiki")
	total := func(a uptimeApp) (n int) {
		for _, d := range a.Days {
			n += d.Watched
		}
		return n
	}
	if after.Down != before.Down || total(after)-total(before) > 4 {
		t.Errorf("an hour nobody was looking: %d → %d minutes", total(before), total(after))
	}

	// It's kept over a restart, and forgotten with the app.
	again := &Server{Store: r.srv.Store, Apps: r.srv.Apps}
	again.uptime.mu.Lock()
	if d := again.uptimes(); len(d.Apps) != 3 || len(d.Off) != 1 {
		t.Errorf("after a restart: %+v", d)
	}
	again.uptime.mu.Unlock()
	_ = r.srv.Store.Update(func(d *state.Data) error { d.DeleteApp("wiki"); return nil })
	look(1)
	if b, _ := os.ReadFile(r.srv.uptimePath()); strings.Contains(string(b), "wiki") {
		t.Error("a removed app's history is kept")
	}
	bob := signedIn(r, "bob", "battery staple")
	if w := bob.send("GET", "https://home.test/api/uptime", ""); w.Code != http.StatusForbidden {
		t.Errorf("only admins see it: %d", w.Code)
	}
}

func TestUptimeForgetsAfter90Days(t *testing.T) {
	now := time.Now()
	d := &uptimeData{Apps: map[string]*appTimes{"a": {Down: []span{{From: now.Add(-100 * 24 * time.Hour), To: now.Add(-99 * 24 * time.Hour)}, {From: now.Add(-100 * 24 * time.Hour), To: now.Add(-time.Hour)}, {From: now.Add(-100 * 24 * time.Hour)}}}}}
	d.prune(now, map[string]bool{"a": true})
	if len(d.Apps["a"].Down) != 2 {
		t.Errorf("%+v", d.Apps["a"].Down)
	}
}
