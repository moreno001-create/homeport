package apps

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"homeport/internal/state"
)

// heldDocker is a Docker whose containers failed to start, or were stopped.
type heldDocker struct {
	down    bool
	inspect string
	fail    bool
	started []string
}

func (h *heldDocker) Output(_ context.Context, _, _ string, args ...string) (string, error) {
	switch {
	case h.down:
		return "Cannot connect to the Docker daemon", errors.New("exit status 1")
	case args[0] == "ps":
		return "c1\nc2\n", nil
	case args[0] == "inspect":
		return h.inspect, nil
	}
	h.started = append(h.started, args[2]+" "+strings.Join(args[5:], " "))
	if h.fail {
		return "no", errors.New("exit status 1")
	}
	return "", nil
}

func (h *heldDocker) Stream(context.Context, string, io.Writer, string, ...string) error { return nil }

const noFolder = `"error while creating mount source path '/x/apps/a/data': mkdir /x/apps/a: file exists"`

func TestStartHeldBack(t *testing.T) {
	store, _ := state.Open(filepath.Join(t.TempDir(), "state.json"))
	_ = store.Update(func(d *state.Data) error {
		d.AddApp(state.App{ID: "waiting", Name: "Waiting"})
		d.AddApp(state.App{ID: "stopped", Name: "Stopped"})
		d.AddApp(state.App{ID: "moving", Name: "Moving", Unfinished: "move"})
		return nil
	})
	root, drive := t.TempDir(), filepath.Join(t.TempDir(), "tank")
	put := func(id string) {
		_ = os.MkdirAll(filepath.Join(drive, id), 0o700)
		_ = os.WriteFile(filepath.Join(drive, id, "compose.yaml"), []byte("services: {}\n"), 0o600)
	}
	for _, id := range []string{"waiting", "stopped", "moving"} {
		_ = os.Symlink(filepath.Join(drive, id), filepath.Join(root, id))
	}
	h := &heldDocker{down: true, inspect: `{"project":"hp-waiting","error":` + noFolder + `}
{"project":"hp-stopped","error":""}
{"project":"hp-moving","error":` + noFolder + `}
{"project":"someone-elses","error":` + noFolder + `}
Error: No such object: c9
`}
	m := &Manager{Store: store, Root: root, Runner: h}
	tries := map[string]int{}
	ctx := context.Background()

	m.startHeldBack(ctx, tries) // Docker isn't up
	h.down = false
	m.startHeldBack(ctx, tries) // the drive isn't there
	if len(h.started) != 0 || tries["waiting"] != 0 {
		t.Fatalf("started %v before the drive was there", h.started)
	}
	put("waiting")
	put("stopped")
	put("moving")
	h.fail = true
	for range 5 {
		m.startHeldBack(ctx, tries)
	}
	if got := strings.Join(h.started, ", "); got != strings.TrimSuffix(strings.Repeat("hp-waiting up --detach, ", heldTries), ", ") {
		t.Errorf("started %q, want only hp-waiting, %d times", got, heldTries)
	}
	// Once it has run, a later failure counts afresh.
	was := h.inspect
	h.inspect = ""
	m.startHeldBack(ctx, tries)
	h.inspect, h.fail, h.started = was, false, nil
	m.startHeldBack(ctx, tries)
	if len(h.started) != 1 {
		t.Errorf("started %v, want hp-waiting once", h.started)
	}
}

func TestWaitForDrive(t *testing.T) {
	heldFirst = time.Millisecond
	defer func() { heldFirst = 10 * time.Second }()
	root, drive := t.TempDir(), t.TempDir()
	m := &Manager{Root: root}
	far := time.Now().Add(time.Minute)
	m.WaitForDrive("gone", far) // no folder: nothing to wait for
	_ = os.Mkdir(filepath.Join(root, "home"), 0o700)
	m.WaitForDrive("home", far)
	_ = os.Symlink(filepath.Join(drive, "app"), filepath.Join(root, "app"))
	m.WaitForDrive("app", time.Now().Add(20*time.Millisecond)) // gives up
	_ = os.Symlink(filepath.Join(drive, "cut"), filepath.Join(root, "cut.homeport-old"))
	if start := time.Now(); true {
		m.WaitForDrive("cut", start.Add(20*time.Millisecond))
		if time.Since(start) < 20*time.Millisecond {
			t.Error("an app cut off in the middle of a move's switch should wait too")
		}
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = os.Mkdir(filepath.Join(drive, "app"), 0o700)
		_ = os.WriteFile(filepath.Join(drive, "app", "compose.yaml"), nil, 0o600)
	}()
	m.WaitForDrive("app", far)
	if !m.driveThere("app") || time.Now().After(far) {
		t.Error("it should wait until the drive is there")
	}
}
