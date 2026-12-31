package backup

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"homeport/internal/state"
)

// readable stands in for restic with backups of the settings and one app in it.
type readable struct {
	calls              [][]string
	settings, file     string
	noOwn, broken, bad bool // no backup of the settings; a file can't be read; the stored data is damaged
}

func (f *readable) run(_ context.Context, _, args []string, out io.Writer) error {
	f.calls = append(f.calls, args)
	has := func(s string) bool { return slices.Contains(args, s) }
	switch {
	case has("snapshots"):
		own := `{"id":"own-old","time":"2026-10-01T03:00:00Z","tags":["homeport"],"paths":["/old"]},{"id":"own","time":"2026-10-02T03:00:00Z","tags":["homeport"],"paths":["/state"]},`
		if f.noOwn {
			own = ""
		}
		io.WriteString(out, `[`+own+`{"id":"w1","time":"2026-10-02T03:00:00Z","tags":["app:wiki"],"paths":["/apps/wiki"]}]`)
	case has("ls"):
		io.WriteString(out, `{"struct_type":"snapshot","id":"w1"}`+"\n"+`{"path":"/apps/wiki","type":"dir"}`+"\n"+`{"path":"/apps/wiki/empty","type":"file","size":0}`+"\n"+
			`{"path":"/apps/wiki/huge","type":"file","size":99999999999}`+"\n"+`{"path":"/apps/wiki/page.md","type":"file","size":5}`)
	case has("dump") && has("/state/state.json"):
		io.WriteString(out, f.settings)
	case has("dump"):
		if f.broken {
			io.WriteString(out, "Fatal: ciphertext verification failed")
			return io.EOF
		}
		io.WriteString(out, f.file)
	case has("check") && f.bad:
		io.WriteString(out, "Fatal: repository contains errors")
		return io.EOF
	}
	return nil
}

func TestReadingBackupsBack(t *testing.T) {
	m, _, _ := setup(t, true)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	nas := func() state.BackupDestination { d, _ := m.destination("nas"); return d }
	good := readable{settings: `{"users":[{"name":"alice"}]}`, file: "hello"}
	f := good
	m.Run = func(ctx context.Context, env, args []string, out io.Writer) error { return f.run(ctx, env, args, out) }
	var log strings.Builder
	if err := m.Test(context.Background(), "nas", &log); err != nil {
		t.Fatal(err, log.String())
	}
	if d := nas(); !d.TestOK || d.TestError != "" || d.Tested != "Homeport's settings and 1 file(s) of Wiki" || time.Since(d.LastTest) > time.Minute {
		t.Errorf("%+v", d)
	}
	for _, c := range f.calls {
		for _, no := range []string{"restore", "forget", "backup", "--target", "own-old", "prune"} {
			if slices.Contains(c, no) {
				t.Errorf("a test only reads the newest: %q", c)
			}
		}
	}
	for why, change := range map[string]func(*readable){
		"no backup of the settings": func(f *readable) { f.noOwn = true },
		"damaged settings":          func(f *readable) { f.settings = `{"users":[]}` },
		"cut-off settings":          func(f *readable) { f.settings = `{"users":[{"na` },
		"a file that's too short":   func(f *readable) { f.file = "hell" },
		"a file that can't be read": func(f *readable) { f.broken = true },
		"damaged data":              func(f *readable) { f.bad = true },
	} {
		f = good
		change(&f)
		if err := m.Test(context.Background(), "nas", io.Discard); err == nil || nas().TestOK || nas().TestError == "" {
			t.Errorf("%s passed: %+v", why, nas())
		}
	}
	if err := m.Test(context.Background(), "nothing", io.Discard); err == nil {
		t.Error("tested a place that isn't there")
	}
	if m.Running() != "" {
		t.Error("still busy")
	}

	// Once a week by itself, only where the last backup worked and it's in the daily backup.
	due := func(last time.Time, ok, off bool) bool {
		f = good
		_ = m.Store.Update(func(d *state.Data) error {
			x := &d.Backup().Destinations[0]
			x.LastTest, x.LastOK, x.Off = last, ok, off
			return nil
		})
		m.testDue(context.Background())
		return len(f.calls) > 0
	}
	week := time.Now().Add(-7 * 24 * time.Hour)
	if !due(week, true, false) || !due(time.Time{}, true, false) || due(week, false, false) || due(week, true, true) || due(time.Now().Add(-5*24*time.Hour), true, false) {
		t.Error("tested at the wrong time")
	}
}

func TestSamplingAFewFiles(t *testing.T) {
	var s sampler
	for i := range 5000 { // in pieces that don't end where lines do
		line := fmt.Sprintf(`{"path":"/f%d","type":"file","size":7}`+"\n", i)
		s.Write([]byte(line[:9]))
		s.Write([]byte(line[9:]))
	}
	seen := map[string]bool{}
	for _, f := range s.files {
		seen[f.Path] = true
	}
	if s.seen != 5000 || len(seen) != testFiles {
		t.Errorf("%d seen, %v", s.seen, s.files)
	}
}

func TestBackUpOneApp(t *testing.T) {
	m, _, docker := setup(t, true)
	var calls [][]string
	m.Run = func(_ context.Context, _, args []string, out io.Writer) error {
		calls = append(calls, args)
		if slices.Contains(args, "backup") {
			io.WriteString(out, `{"message_type":"summary","data_added":1,"snapshot_id":"abc"}`+"\n")
		}
		return nil
	}
	place, snap, err := m.BackUpApp(context.Background(), "wiki", io.Discard)
	if err != nil || place != "nas" || snap != "abc" {
		t.Fatalf("%q %q %v", place, snap, err)
	}
	last := calls[len(calls)-1]
	if last[len(last)-1] != filepath.Join(m.Apps.Root, "wiki") || !slices.Contains(last, "app:wiki") || slices.ContainsFunc(calls, func(c []string) bool { return slices.Contains(c, "forget") }) {
		t.Errorf("%q", calls)
	}
	if all := strings.Join(docker.calls, "\n"); !strings.Contains(all, " pause") || !strings.HasSuffix(all, " unpause") {
		t.Errorf("paused while it's read: %s", all)
	}
	if _, _, err := m.BackUpApp(context.Background(), "media", io.Discard); err == nil {
		t.Error("backed up an app that's left out")
	}
	_ = m.Store.Update(func(d *state.Data) error { d.Backup().Destinations[0].Off = true; return nil })
	if _, _, err := m.BackUpApp(context.Background(), "wiki", io.Discard); err == nil {
		t.Error("backed up to nowhere")
	}
}
