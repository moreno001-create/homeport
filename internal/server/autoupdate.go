package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"homeport/internal/apps"
	"homeport/internal/state"
	"homeport/internal/storage"
)

// MARK: Updating apps at night
//
// When an admin turns it on, Homeport updates the apps that have a newer version every night, one after another. Each
// is backed up first, and when it doesn't start afterwards it goes back: the version before, with the data from that
// backup. A version that didn't start isn't tried again; the next one is. An app that can't be backed up, or for which
// there's no room to go back, isn't updated.

func (s *Server) autoUpdateRoutes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/maintenance/auto", guard(s.autoView))
	mux.HandleFunc("PUT /api/maintenance/auto", guard(s.setAuto))
	mux.HandleFunc("POST /api/maintenance/auto/run", guard(s.runAuto))
}

func (s *Server) autoView(w http.ResponseWriter, r *http.Request) {
	list := []map[string]string{}
	var a state.AutoUpdate
	places := 0
	s.Store.Read(func(d *state.Data) {
		a = *d.AutoUpdate()
		for _, x := range d.Apps() {
			list = append(list, map[string]string{"id": x.ID, "name": x.Name})
		}
		places = backupPlaces(d)
	})
	writeJSON(w, http.StatusOK, map[string]any{"time": a.Time, "skip": append([]string{}, a.Skip...), "apps": list,
		"results": append([]state.AutoResult{}, a.Results...), "backups": s.Backup != nil && places > 0, "running": s.jobs.runningID(autoJob) != ""})
}

func backupPlaces(d *state.Data) (n int) {
	for _, x := range d.Backup().Destinations {
		if !x.Off {
			n++
		}
	}
	return n
}

var errNoBackups = errors.New("apps are only updated at night with a backup to go back to: add a place on the Backups page first")

func (s *Server) setAuto(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Time string   `json:"time"`
		Skip []string `json:"skip"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if in.Time != "" && !clockRe.MatchString(in.Time) {
		writeError(w, http.StatusBadRequest, errors.New(`the time looks like "04:00" (or empty for never)`))
		return
	}
	err := s.Store.Update(func(d *state.Data) error {
		if in.Time != "" && (s.Backup == nil || backupPlaces(d) == 0) {
			return errNoBackups
		}
		a := d.AutoUpdate()
		a.Time = in.Time
		a.Skip = slices.DeleteFunc(slices.Clone(in.Skip), func(id string) bool { _, ok := d.App(id); return !ok })
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const autoJob = "update apps by themselves"

func (s *Server) runAuto(w http.ResponseWriter, r *http.Request) {
	places := 0
	s.Store.Read(func(d *state.Data) { places = backupPlaces(d) })
	if s.Backup == nil || places == 0 {
		writeError(w, http.StatusBadRequest, errNoBackups)
		return
	}
	j, ok := s.startAuto()
	if !ok {
		writeError(w, http.StatusConflict, errors.New("it's updating apps already"))
		return
	}
	writeJSON(w, http.StatusAccepted, j.view())
}

func (s *Server) startAuto() (*job, bool) {
	s.auto.Lock()
	defer s.auto.Unlock()
	if s.jobs.runningID(autoJob) != "" {
		return nil, false
	}
	return s.jobs.startFor(autoJob, 5*time.Hour, func(ctx context.Context, j *job) error { return s.updateByThemselves(ctx, j) }), true
}

// autoWindow is how late it may still start (the server was asleep at its time, say). After that it waits for the next
// night, so turning it on in the afternoon doesn't restart apps there and then.
const autoWindow = 2 * time.Hour

func autoDue(a state.AutoUpdate, now time.Time) bool {
	if a.Time == "" {
		return false
	}
	at, err := time.ParseInLocation(day+" 15:04", now.Format(day)+" "+a.Time, now.Location())
	if err != nil {
		return false
	}
	if now.Before(at) {
		at = at.AddDate(0, 0, -1) // last night's, just before midnight
	}
	return now.Sub(at) < autoWindow && a.LastDay != at.Format(day)
}

// AutoUpdates updates apps at the time set, once a night, until ctx ends.
func (s *Server) AutoUpdates(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var a state.AutoUpdate
		s.Store.Read(func(d *state.Data) { a = *d.AutoUpdate() })
		now := time.Now()
		if s.Backup == nil || !autoDue(a, now) || s.Backup.Running() != "" || len(s.jobs.busy()) > 0 {
			continue // after the daily backup and whatever else is under way
		}
		night := now
		if now.Format("15:04") < a.Time {
			night = now.AddDate(0, 0, -1)
		}
		_ = s.Store.Update(func(d *state.Data) error { d.AutoUpdate().LastDay = night.Format(day); return nil })
		s.startAuto()
	}
}

func (s *Server) updateByThemselves(ctx context.Context, w io.Writer) error {
	fmt.Fprintln(w, "Asking each app's registry for its newest version…")
	list := s.Apps.CheckUpdates(ctx)
	s.upkeep.mu.Lock()
	s.upkeep.apps, s.upkeep.appsAt = slices.Clone(list), time.Now()
	s.upkeep.mu.Unlock()
	var a state.AutoUpdate
	s.Store.Read(func(d *state.Data) { a = *d.AutoUpdate() })
	var bad []string
	n := 0
	for _, u := range list {
		if !u.Available || slices.Contains(a.Skip, u.ID) {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(w, "\n== %s ==\n", u.Name)
		if a.Refused[u.ID] != "" && a.Refused[u.ID] == u.Version() {
			fmt.Fprintln(w, "Left alone: this version didn't start here before. The next one is tried.")
			continue
		}
		n++
		res := s.updateOrGoBack(ctx, u, w)
		res.App, res.Name, res.When = u.ID, u.Name, time.Now()
		fmt.Fprintln(w, map[string]string{"updated": "Updated.", "back": "Back on the version before: ", "failed": "Not updated: ", "skipped": "Left alone: "}[res.Outcome]+res.Detail)
		log.Printf("Update at night: %s: %s %s", u.ID, res.Outcome, res.Detail)
		if res.Outcome == "back" || res.Outcome == "failed" {
			bad = append(bad, u.Name)
		}
		_ = s.Store.Update(func(d *state.Data) error {
			x := d.AutoUpdate()
			x.Results = append([]state.AutoResult{res}, x.Results[:min(len(x.Results), 49)]...)
			if res.Outcome == "back" {
				if x.Refused == nil {
					x.Refused = map[string]string{}
				}
				x.Refused[u.ID] = u.Version()
			} else if res.Outcome == "updated" {
				delete(x.Refused, u.ID)
			}
			return nil
		})
		if res.Outcome == "updated" {
			s.upkeep.updated(u.ID)
		}
	}
	if n == 0 {
		fmt.Fprintln(w, "\nNothing to update.")
	}
	if len(bad) > 0 {
		return fmt.Errorf("not updated: %s (the log says why)", strings.Join(bad, ", "))
	}
	return nil
}

// updateOrGoBack backs an app up, updates it, and puts it back as it was if it doesn't start.
func (s *Server) updateOrGoBack(ctx context.Context, u apps.AppUpdate, w io.Writer) state.AutoResult {
	failed := func(err error) state.AutoResult { return state.AutoResult{Outcome: "failed", Detail: err.Error()} }
	if st := s.Apps.Status(ctx, u.ID); st != "running" {
		return state.AutoResult{Outcome: "skipped", Detail: "it's " + st}
	}
	before, err := s.Apps.Remember(ctx, u.ID)
	if err != nil {
		return failed(err)
	}
	dir := s.Apps.Dir(u.ID)
	if need, free := storage.Size(ctx, dir), freeAt(filepath.Dir(dir)); free < need+need/10+2<<30 {
		return failed(fmt.Errorf("there's no room to go back if it doesn't start (its files are %s, and %s is free)", gib(need), gib(free)))
	}
	place, snapshot, err := s.Backup.BackUpApp(ctx, u.ID, w)
	if err != nil {
		return failed(fmt.Errorf("it couldn't be backed up first: %w", err))
	}

	err = s.Apps.Update(ctx, u.ID, w)
	if err == nil {
		err = s.Apps.Starts(ctx, u.ID, before, w)
	}
	if err == nil {
		return state.AutoResult{Outcome: "updated"}
	}
	// Going back is finished even if the time for updates is up.
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Hour)
	defer cancel()
	fmt.Fprintf(w, "It didn't work: %v\nGoing back…\n", err)
	putErr := s.Apps.PutBack(back, u.ID, before, !errors.Is(err, apps.ErrDownload), w)
	if errors.Is(err, apps.ErrDownload) {
		return failed(errors.Join(err, putErr)) // it was never stopped
	}
	if putErr != nil {
		return failed(fmt.Errorf("%w, and the version before couldn't be put back: %w", err, putErr))
	}
	if rerr := s.Backup.RestoreApp(back, place, snapshot, u.ID, w); rerr != nil {
		return failed(fmt.Errorf("%w, and going back didn't work either: %w. Its backup is on the Backups page", err, rerr))
	}
	if serr := s.Apps.Starts(back, u.ID, before, w); serr != nil {
		return failed(fmt.Errorf("%w. It was put back as it was, but %w", err, serr))
	}
	return state.AutoResult{Outcome: "back", Detail: "The new version: " + err.Error() + ". What the new version left is kept beside the app's folder (.before-restore-…)."}
}

func freeAt(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// updated notes that an app has its newest version.
func (k *upkeep) updated(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := range k.apps {
		if k.apps[i].ID == id {
			k.apps[i].Available = false
			for n := range k.apps[i].Images {
				k.apps[i].Images[n].Newer = false
			}
		}
	}
}
