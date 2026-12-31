package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"homeport/internal/state"
)

// Before is what an app ran before an update, to go back to: its images (an update moves their names to the new
// versions; the old ones stay on the disk until "Free disk space"), its compose file and its settings.
type Before struct {
	images  map[string]string // name → id
	compose []byte
	app     state.App
	answers bool // its web page answered
}

// Remember notes what an app runs now.
func (m *Manager) Remember(ctx context.Context, id string) (Before, error) {
	app, _, err := m.lookup(id)
	if err != nil {
		return Before{}, err
	}
	b := Before{images: map[string]string{}, app: app, answers: m.answers(ctx, app)}
	b.app.Secrets = maps.Clone(app.Secrets)
	if b.compose, err = os.ReadFile(filepath.Join(m.dir(id), "compose.yaml")); err != nil {
		return Before{}, err
	}
	out, err := m.ComposeOutput(ctx, id, "config", "--images")
	if err != nil {
		return Before{}, fmt.Errorf("couldn't read its images: %s", strings.TrimSpace(m.redact(id, out)))
	}
	for _, img := range strings.Fields(out) {
		if strings.Contains(img, "@sha256:") {
			continue // always the same version
		}
		imageID, err := m.Runner.Output(ctx, "", "docker", "image", "inspect", "--format", "{{.Id}}", img)
		if imageID = strings.TrimSpace(imageID); err != nil || imageID == "" {
			return Before{}, fmt.Errorf("the version it runs now (%s) isn't on the disk any more, so there'd be no way back", img)
		}
		b.images[img] = imageID
	}
	return b, nil
}

// PutBack gives an app the images, compose file and settings it had. With down, the new version is taken down first
// (also parts that the version before doesn't have); the app isn't started again.
func (m *Manager) PutBack(ctx context.Context, id string, b Before, down bool, log io.Writer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	if down {
		if err := m.compose(ctx, id, log, "down", "--remove-orphans"); err != nil {
			fmt.Fprintf(log, "The new version wasn't taken down cleanly: %v\n", err)
		}
	}
	for img, imageID := range b.images {
		if out, err := m.Runner.Output(ctx, "", "docker", "tag", imageID, img); err != nil {
			errs = append(errs, fmt.Errorf("%s: %v %s", img, err, strings.TrimSpace(out)))
		}
	}
	if err := os.WriteFile(filepath.Join(m.dir(id), "compose.yaml"), b.compose, 0o600); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, m.Store.Update(func(d *state.Data) error {
		if a, ok := d.App(id); ok {
			a.Secrets, a.OIDC, a.Updated = b.app.Secrets, b.app.OIDC, b.app.Updated
		}
		return nil
	}))
	return errors.Join(errs...)
}

// How long an app gets to start after an update (some change their database first), and how long it must then keep
// running: one that crashes and restarts again and again looks as if it runs now and then. (Tests shorten them.)
var (
	StartLimit = 10 * time.Minute
	StartHold  = time.Minute
	StartLook  = 3 * time.Second
)

// Starts waits until an app runs, its web page answers (if it did before), and it stays that way.
func (m *Manager) Starts(ctx context.Context, id string, b Before, log io.Writer) error {
	fmt.Fprintln(log, "Waiting for it to start…")
	end := time.Now().Add(StartLimit)
	var since time.Time
	why := ""
	for {
		st := m.Status(ctx, id)
		switch {
		case st != "running":
			why, since = "it's "+st, time.Time{}
		case b.answers && !m.answers(ctx, b.app):
			why, since = "its page doesn't answer", time.Time{}
		case since.IsZero():
			since = time.Now()
		}
		if !since.IsZero() && time.Since(since) >= StartHold {
			return nil
		}
		if since.IsZero() && time.Now().After(end) || time.Now().After(end.Add(StartHold)) {
			if why == "" {
				why = "it keeps stopping"
			}
			return errors.New("it didn't start: " + why)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(StartLook):
		}
	}
}

var answerClient = &http.Client{Timeout: 5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// answers says whether an app's web port gives any page but an error of the server's.
func (m *Manager) answers(ctx context.Context, a state.App) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+net.JoinHostPort("127.0.0.1", fmt.Sprint(a.Port))+"/", nil)
	if err != nil {
		return false
	}
	req.Host = a.Domain
	req.Header.Set("X-Forwarded-Proto", "https")
	res, err := answerClient.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode < 500
}
