package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"homeport/internal/apps"
	"homeport/internal/backup"
	"homeport/internal/state"
)

// oneApp is a Docker with one app in it, whose update can be broken.
type oneApp struct {
	calls     []string
	image     string // the id the app's image name leads to
	noPull    bool
	newBroken bool // the new version doesn't start
}

func (f *oneApp) Output(_ context.Context, _, name string, args ...string) (string, error) {
	all := strings.Join(args, " ")
	f.calls = append(f.calls, all)
	switch {
	case strings.Contains(all, "config --images"):
		return "ghcr.io/example/wiki:1\n", nil
	case strings.Contains(all, "{{.Id}}"):
		return f.image + "\n", nil
	case strings.HasPrefix(all, "tag "):
		f.image = args[1]
	case strings.Contains(all, " ps "):
		if f.image == "sha256:new" && f.newBroken {
			return `{"State":"restarting"}`, nil
		}
		return `{"State":"running"}`, nil
	}
	return "", nil
}

func (f *oneApp) Stream(_ context.Context, _ string, _ io.Writer, _ string, args ...string) error {
	all := strings.Join(args, " ")
	f.calls = append(f.calls, all)
	if strings.HasSuffix(all, " pull") {
		f.image = "sha256:new" // a pull that fails half way can have moved the name already
		if f.noPull {
			return io.EOF
		}
	}
	return nil
}

func (f *oneApp) did(what string) bool {
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.Contains(c, what) })
}

func TestUpdateOrGoBack(t *testing.T) {
	limit, hold, look := apps.StartLimit, apps.StartHold, apps.StartLook
	apps.StartLimit, apps.StartHold, apps.StartLook = 100*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond
	defer func() { apps.StartLimit, apps.StartHold, apps.StartLook = limit, hold, look }()
	u := apps.AppUpdate{ID: "wiki", Name: "Wiki", Available: true, Images: []apps.ImageCheck{{Image: "ghcr.io/example/wiki:1", Newer: true, Remote: "sha256:two"}}}
	for name, x := range map[string]struct {
		docker             oneApp
		noBackup           bool
		want               string
		restored, attempts bool
	}{
		"it works":            {want: "updated", attempts: true},
		"it doesn't start":    {docker: oneApp{newBroken: true}, want: "back", restored: true, attempts: true},
		"it isn't downloaded": {docker: oneApp{noPull: true}, want: "failed", attempts: true},
		"no backup":           {noBackup: true, want: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			docker := x.docker
			docker.image = "sha256:old"
			r.srv.Apps.Runner = &docker
			_ = r.srv.Store.Update(func(d *state.Data) error {
				d.AddApp(state.App{ID: "wiki", Name: "Wiki", Catalog: "none"})
				d.Backup().Destinations = []state.BackupDestination{{ID: "disk", Kind: "local", Name: "Disk", Path: "/backups"}}
				return nil
			})
			dir := filepath.Join(r.srv.Apps.Root, "wiki")
			_ = os.MkdirAll(dir, 0o700)
			_ = os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old"), 0o600)
			restored := false
			r.srv.Backup = &backup.Manager{Store: r.srv.Store, Apps: r.srv.Apps, StateDir: r.srv.stateDir(), Dir: t.TempDir(), Run: func(_ context.Context, _, args []string, out io.Writer) error {
				switch {
				case slices.Contains(args, "backup"):
					if x.noBackup {
						return io.EOF
					}
					io.WriteString(out, `{"message_type":"summary","snapshot_id":"abc"}`)
				case slices.Contains(args, "snapshots"):
					io.WriteString(out, `[{"id":"abc","time":"2026-10-01T03:00:00Z","tags":["app:wiki"],"paths":["/was/wiki"]}]`)
				case slices.Contains(args, "restore"):
					restored = slices.Contains(args, "abc:/was/wiki")
					_ = os.WriteFile(filepath.Join(args[len(args)-1], "compose.yaml"), []byte("old"), 0o600)
				}
				return nil
			}}
			res := r.srv.updateOrGoBack(context.Background(), u, io.Discard)
			if res.Outcome != x.want || restored != x.restored || docker.did(" pull") != x.attempts {
				t.Errorf("%+v, restored: %v, %q", res, restored, docker.calls)
			}
			if x.want == "updated" {
				if docker.image != "sha256:new" {
					t.Error("it's on the old version")
				}
				return
			}
			if docker.image != "sha256:old" {
				t.Errorf("it isn't back on the old version: %s", docker.image)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "compose.yaml")); string(b) != "old" {
				t.Errorf("the compose file: %q", b)
			}
			if docker.did(" down ") != x.restored {
				t.Errorf("only taken down to go back: %q", docker.calls)
			}
		})
	}
}

func TestAutoUpdateSettings(t *testing.T) {
	r := newRig(t)
	r.srv.Backup = &backup.Manager{Store: r.srv.Store, Apps: r.srv.Apps}
	put := func(body string) int { return r.local(t, "PUT", "/api/maintenance/auto", body).Code }
	if w := r.local(t, "GET", "/api/maintenance/auto", ""); !strings.Contains(w.Body.String(), `"time":""`) {
		t.Errorf("it isn't off to begin with: %s", w.Body)
	}
	if put(`{"time":"04:00"}`) != http.StatusBadRequest || r.local(t, "POST", "/api/maintenance/auto/run", "").Code != http.StatusBadRequest {
		t.Error("updates without a backup")
	}
	_ = r.srv.Store.Update(func(d *state.Data) error {
		d.Backup().Destinations = []state.BackupDestination{{ID: "disk"}}
		return nil
	})
	if put(`{"time":"25:00"}`) != http.StatusBadRequest || put(`{"time":"04:00","skip":["nothing"]}`) != http.StatusNoContent {
		t.Error("the time")
	}
	r.srv.Store.Read(func(d *state.Data) {
		if a := d.AutoUpdate(); a.Time != "04:00" || len(a.Skip) != 0 {
			t.Errorf("%+v", a)
		}
	})
	at := func(s string) time.Time { x, _ := time.ParseInLocation("2006-01-02 15:04", s, time.Local); return x }
	for _, x := range []struct {
		time, last, now string
		want            bool
	}{
		{"", "", "2026-10-02 04:00", false},
		{"04:00", "2026-10-01", "2026-10-02 03:59", false},
		{"04:00", "2026-10-01", "2026-10-02 04:00", true},
		{"04:00", "2026-10-02", "2026-10-02 04:01", false},
		{"04:00", "", "2026-10-02 14:00", false}, // turned on in the afternoon
		{"23:30", "2026-10-01", "2026-10-03 00:15", true},
		{"23:30", "2026-10-02", "2026-10-03 00:15", false},
	} {
		if got := autoDue(state.AutoUpdate{Time: x.time, LastDay: x.last}, at(x.now)); got != x.want {
			t.Errorf("%+v: %v", x, got)
		}
	}
}

// An update that didn't work is a problem until one does.
func TestUpdateAlerts(t *testing.T) {
	r := newRig(t)
	withNtfy(r)
	box := catchAlerts(t, r)
	add := func(outcome string) {
		_ = r.srv.Store.Update(func(d *state.Data) error {
			a := d.AutoUpdate()
			a.Results = append([]state.AutoResult{{App: "wiki", Name: "Wiki", When: time.Now(), Outcome: outcome}}, a.Results...)
			return nil
		})
		r.srv.watchUpdates()
	}
	_ = r.srv.Store.Update(func(d *state.Data) error { d.AddApp(state.App{ID: "wiki", Name: "Wiki"}); return nil })
	add("updated")
	add("back")
	add("failed")
	add("skipped")
	if got := box.await(t, 1); got[0] != "ntfy.example.test Wiki didn't start after its update" {
		t.Errorf("%q", got)
	}
	add("updated")
	box.await(t, 2)
}
