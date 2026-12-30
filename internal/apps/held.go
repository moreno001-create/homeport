package apps

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"homeport/internal/state"
)

// After a restart, Docker starts the apps by itself, but it may be there before the drives are (a Mac mounts them
// while it logs in, and a ZFS pool takes longer still). An app whose folder isn't there yet fails to start, and Docker
// doesn't try again. Homeport does, once the drive is there.

// How often to look: often at first, as drives come up, then now and then (a drive plugged in later).
var (
	heldFirst  = 10 * time.Second
	heldLater  = time.Minute
	heldAtBoot = 15 * time.Minute
)

// heldTries is how many times an app is started before leaving it be (something else is wrong with it).
const heldTries = 3

// StartHeldBack starts apps that Docker couldn't start because their drive wasn't there, when it is, until ctx ends.
// Apps stopped on purpose stay stopped.
func (m *Manager) StartHeldBack(ctx context.Context) {
	began, tries := time.Now(), map[string]int{}
	for {
		m.startHeldBack(ctx, tries)
		wait := heldLater
		if time.Since(began) < heldAtBoot {
			wait = heldFirst
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *Manager) startHeldBack(ctx context.Context, tries map[string]int) {
	held, err := m.heldBack(ctx)
	if err != nil {
		return // Docker isn't up yet
	}
	for id := range tries {
		if !slices.ContainsFunc(held, func(a state.App) bool { return a.ID == id }) {
			delete(tries, id) // it runs now
		}
	}
	for _, a := range held {
		if tries[a.ID] >= heldTries || !m.driveThere(a.ID) || ctx.Err() != nil {
			continue
		}
		tries[a.ID]++
		if err := m.startHeld(ctx, a.ID); err != nil {
			log.Printf("%s didn't start when its drive was there (try %d of %d): %v", a.Name, tries[a.ID], heldTries, err)
			continue
		}
		log.Printf("Started %s: its drive wasn't there when Docker first tried", a.Name)
	}
}

func (m *Manager) startHeld(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return m.AppAction(ctx, id, "start")
}

// heldBack lists the apps with a container that Docker couldn't start because a folder of it wasn't there. (A container
// that was stopped has no such error, and starting one clears it.) Apps with a job on them are left to the job.
func (m *Manager) heldBack(ctx context.Context) ([]state.App, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := m.Runner.Output(ctx, "", "docker", "ps", "--all", "--quiet", "--filter", "status=exited", "--filter", "status=created",
		"--filter", "label=com.docker.compose.project")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return nil, nil
	}
	// One that's removed meanwhile makes this fail, but the others are still printed.
	out, _ = m.Runner.Output(ctx, "", "docker", append([]string{"inspect", "--format",
		`{"project":{{json (index .Config.Labels "com.docker.compose.project")}},"error":{{json .State.Error}}}`}, ids...)...)
	failed := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		var c struct{ Project, Error string }
		if json.Unmarshal([]byte(line), &c) == nil && folderMissing(c.Error) {
			failed[c.Project] = true
		}
	}
	var held []state.App
	m.Store.Read(func(d *state.Data) {
		for _, a := range d.Apps() {
			if failed[project(a.ID)] && a.Unfinished == "" {
				held = append(held, a)
			}
		}
	})
	return held, nil
}

// folderMissing says whether Docker's error for a container is that a folder it uses isn't there.
func folderMissing(err string) bool {
	return strings.Contains(err, "mount source path") || strings.Contains(err, "bind source path does not exist")
}

// driveThere says whether an app's folder can be reached (it may be a link to a drive that isn't there).
func (m *Manager) driveThere(id string) bool {
	_, err := os.Stat(filepath.Join(m.dir(id), "compose.yaml"))
	return err == nil
}

// WaitForDrive waits until an app's drive is there, at most until end. It doesn't wait for an app whose folder isn't a
// link to another drive.
func (m *Manager) WaitForDrive(id string, end time.Time) {
	dir := m.dir(id)
	if _, err := os.Lstat(dir); err != nil {
		dir += ".homeport-old" // cut off in the middle of a move's switch
	}
	for {
		fi, err := os.Lstat(dir)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 || time.Now().After(end) {
			return
		}
		if _, err := os.Stat(filepath.Join(dir, "compose.yaml")); err == nil {
			return
		}
		time.Sleep(min(heldFirst, 2*time.Second))
	}
}
