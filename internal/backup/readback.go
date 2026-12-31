package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"homeport/internal/state"
)

// A backup that can't be read is no backup. So once a week each place's backups are tested: Homeport's own settings and
// some files of one app are read back from the newest backup (another app each time), and a part of what's stored is
// checked against its checksums. Nothing is changed and nothing is written on this server.

const (
	testEvery = 7 * 24 * time.Hour
	// How much of the stored data is checked each time, and how many files are read back, up to how big.
	testRead  = "200M"
	testFiles = 5
	testLimit = 64 << 20
)

// testDue tests the places that weren't tested for a week, after a daily backup.
func (m *Manager) testDue(ctx context.Context) {
	for _, d := range m.settings().Destinations {
		if d.Off || !d.LastOK || time.Since(d.LastTest) < testEvery-6*time.Hour || ctx.Err() != nil {
			continue
		}
		if err := m.Test(ctx, d.ID, io.Discard); err != nil {
			log.Printf("Testing the backups at %s: %v", d.Name, err)
		}
	}
}

// Test reads a sample of a place's newest backups back, and remembers how it went.
func (m *Manager) Test(ctx context.Context, destID string, w io.Writer) error {
	d, ok := m.destination(destID)
	if !ok {
		return state.ErrNotFound
	}
	if err := m.start("testing the backups at " + d.Name); err != nil {
		return err
	}
	defer m.done()
	tested, err := m.test(ctx, d, w)
	if ctx.Err() != nil {
		return ctx.Err() // cut off: that says nothing about the backups
	}
	_ = m.Store.Update(func(st *state.Data) error {
		for i := range st.Backup().Destinations {
			if x := &st.Backup().Destinations[i]; x.ID == destID {
				x.LastTest, x.TestOK, x.TestError, x.Tested = time.Now(), err == nil, "", tested
				if err != nil {
					x.TestError = err.Error()
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "\nThe backups can be read.")
	return nil
}

func (m *Manager) test(ctx context.Context, d state.BackupDestination, w io.Writer) (string, error) {
	snaps, err := m.Snapshots(ctx, d.ID)
	if err != nil {
		return "", err
	}
	newest := map[string]Snapshot{}
	for _, s := range slices.Backward(snaps) { // oldest first, so the newest stays
		if s.What != "" && len(s.Paths) == 1 {
			newest[s.What] = s
		}
	}
	own, ok := newest["homeport"]
	if !ok {
		return "", errors.New("there's no backup of Homeport's settings there")
	}
	fmt.Fprintf(w, "Homeport's settings, from %s… ", own.Time.Local().Format("2 January 15:04"))
	var b bytes.Buffer
	if err := m.dump(ctx, d, own.ID, own.Paths[0]+"/state.json", &b); err != nil {
		return "", fmt.Errorf("Homeport's settings can't be read back: %w", err)
	}
	var settings struct{ Users []json.RawMessage }
	if json.Unmarshal(b.Bytes(), &settings) != nil || len(settings.Users) == 0 {
		return "", errors.New("Homeport's settings came back damaged")
	}
	fmt.Fprintln(w, "fine")
	tested := "Homeport's settings"

	// One app, in turn: another one each week.
	var ids []string
	names := map[string]string{}
	m.Store.Read(func(st *state.Data) {
		for _, a := range st.Apps() {
			if _, ok := newest[a.ID]; ok {
				ids = append(ids, a.ID)
				names[a.ID] = a.Name
			}
		}
	})
	if len(ids) > 0 {
		id := ids[int(time.Now().Unix()/int64(testEvery/time.Second))%len(ids)]
		s := newest[id]
		files, err := m.sample(ctx, d, s.ID)
		if err != nil {
			return "", fmt.Errorf("%s's files can't be listed: %w", names[id], err)
		}
		if len(files) == 0 {
			return "", fmt.Errorf("the backup of %s has no files", names[id])
		}
		fmt.Fprintf(w, "%s, from %s:\n", names[id], s.Time.Local().Format("2 January 15:04"))
		for _, f := range files {
			fmt.Fprintf(w, "  %s (%s)… ", strings.TrimPrefix(f.Path, s.Paths[0]+"/"), size(f.Size))
			var n counter
			if err := m.dump(ctx, d, s.ID, f.Path, &n); err != nil {
				return "", fmt.Errorf("a file of %s can't be read back: %w", names[id], err)
			}
			if int64(n) != f.Size {
				return "", fmt.Errorf("a file of %s came back with %s instead of %s", names[id], size(int64(n)), size(f.Size))
			}
			fmt.Fprintln(w, "fine")
		}
		tested += fmt.Sprintf(" and %d file(s) of %s", len(files), names[id])
	}
	fmt.Fprint(w, "The stored data (a part of it)… ")
	if _, err := m.output(ctx, d, "check", "--read-data-subset="+testRead); err != nil {
		return "", fmt.Errorf("the stored data is damaged, or couldn't be checked: %w", err)
	}
	fmt.Fprintln(w, "fine")
	return tested, nil
}

type counter int64

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

// dump writes one file of a backup to out (restic checks what it reads against its checksums). What goes wrong is
// printed among it, so the end of it is kept for the error.
func (m *Manager) dump(ctx context.Context, d state.BackupDestination, snapshot, path string, out io.Writer) error {
	var end tail
	if err := m.restic(ctx, d, io.MultiWriter(out, &end), "dump", "--quiet", snapshot, path); err != nil {
		return fmt.Errorf("%v: %s", err, printable(lastLines(string(end), 2)))
	}
	return nil
}

// tail keeps the last bit of what's written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if n := len(*t) - 500; n > 0 {
		*t = append((*t)[:0], (*t)[n:]...)
	}
	return len(p), nil
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == '\uFFFD' {
			return -1
		}
		return r
	}, s)
}

type resticFile struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// sampler picks some files at random from restic's list, which can be millions of lines long.
type sampler struct {
	line  []byte
	seen  int
	files []resticFile
}

func (s *sampler) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(s.line)+len(p) <= 1<<20 {
				s.line = append(s.line, p...)
			}
			return n, nil
		}
		s.take(append(s.line, p[:i]...))
		s.line, p = s.line[:0], p[i+1:]
	}
}

func (s *sampler) take(line []byte) {
	var f resticFile
	if json.Unmarshal(line, &f) != nil || f.Type != "file" || f.Path == "" || f.Size == 0 || f.Size > testLimit {
		return
	}
	s.seen++
	if len(s.files) < testFiles {
		s.files = append(s.files, f)
	} else if i := rand.IntN(s.seen); i < testFiles {
		s.files[i] = f
	}
}

func (m *Manager) sample(ctx context.Context, d state.BackupDestination, snapshot string) ([]resticFile, error) {
	var s sampler
	var end tail
	if err := m.restic(ctx, d, io.MultiWriter(&s, &end), "ls", "--json", snapshot); err != nil {
		return nil, fmt.Errorf("%v: %s", err, lastLines(string(end), 2))
	}
	s.take(s.line)
	return s.files, nil
}

// BackUpApp backs one app up now, before something is done to it, and says where and which backup it is.
func (m *Manager) BackUpApp(ctx context.Context, id string, w io.Writer) (destID, snapshot string, err error) {
	if err := m.Prepare(); err != nil {
		return "", "", err
	}
	b := m.settings()
	if slices.Contains(b.Skip, id) {
		return "", "", errors.New("it's left out of the backups (Backups page)")
	}
	if err := m.start("backing up " + id); err != nil {
		return "", "", err
	}
	defer m.done()
	err = errors.New("there's nowhere to back up to yet: add a place on the Backups page")
	for _, d := range b.Destinations {
		if d.Off {
			continue
		}
		fmt.Fprintf(w, "Backing up to %s… ", d.Name)
		if _, err = m.Check(ctx, d); err == nil {
			var out []byte
			if err = m.paused(ctx, id, b, func() (e error) {
				out, e = m.output(ctx, d, "backup", "--json", "--quiet", "--host", "homeport", "--tag", "app:"+id, m.Apps.Dir(id))
				return e
			}); err == nil {
				if _, snapshot = summaryOf(out); snapshot != "" {
					fmt.Fprintln(w, "done")
					return d.ID, snapshot, nil
				}
				err = errors.New("restic didn't say which backup it made")
			}
		}
		fmt.Fprintf(w, "didn't work: %v\n", err)
	}
	return "", "", err
}
