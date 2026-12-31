package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"homeport/internal/assist"
	"homeport/internal/platform"
	"homeport/internal/state"
)

// The local AI's repair is for the program it is, and only offered where it can work.
func TestModelServerRepair(t *testing.T) {
	r := newRig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	r.srv.LocalAddrs = func() []string { return []string{"192.168.1.50"} }
	on := func(system string) {
		r.srv.Assist = &assist.Assistant{Platform: platform.Platform{Name: system, StateDir: r.srv.stateDir()}}
	}
	down := func(base string) Check { return r.srv.modelServerDown(base, errors.New("refused")) }
	on("macos")
	for base, want := range map[string][2]string{
		"http://127.0.0.1:11434/v1":    {"restart:ollama", "ollama-problems"},
		"http://localhost:1234/v1":     {"", "lm-studio-problems"}, // its command isn't here
		"http://192.168.1.20:1234/v1":  {"", "lm-studio-problems"},
		"http://192.168.1.20:11434/v1": {"", "ollama-problems"},
		"http://127.0.0.1:8080/v1":     {"", "ollama-problems"},
	} {
		if c := down(base); c.Fix != want[0] || c.Guide != want[1] {
			t.Errorf("%s: %+v", base, c)
		}
		if !slices.ContainsFunc(assist.Guide("macos"), func(g assist.GuideEntry) bool { return g.ID == want[1] }) {
			t.Errorf("no guide %s", want[1])
		}
	}
	lms := filepath.Join(home, ".lmstudio", "bin", "lms")
	if err := os.MkdirAll(filepath.Dir(lms), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lms, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"http://localhost:1234/v1", "http://192.168.1.50:1234/v1"} {
		if c := down(base); c.Fix != "lmstudio" || c.Title != "LM Studio doesn't answer" {
			t.Errorf("%s: %+v", base, c)
		}
	}
	set := func(url string) {
		_ = r.srv.Store.Update(func(d *state.Data) error { d.Settings().Chat.LocalURL = url; return nil })
	}
	fix := func() int { return r.local(t, "POST", "/api/checks/fix", `{"fix":"lmstudio"}`).Code }
	set("http://127.0.0.1:1234")
	if code := fix(); code != http.StatusNoContent || r.runner.calls[len(r.runner.calls)-1] != lms+" server start --port 1234" {
		t.Errorf("%d %q", code, r.runner.calls)
	}
	// It keeps serving other computers if it did.
	conf := filepath.Join(home, ".lmstudio", ".internal")
	_ = os.MkdirAll(conf, 0o700)
	_ = os.WriteFile(filepath.Join(conf, "http-server-config.json"), []byte(`{"networkInterface":"0.0.0.0"}`), 0o600)
	if code := fix(); code != http.StatusNoContent || !strings.HasSuffix(r.runner.calls[len(r.runner.calls)-1], "--port 1234 --bind 0.0.0.0") {
		t.Errorf("%d %q", code, r.runner.calls)
	}
	n := len(r.runner.calls)
	for _, url := range []string{"http://127.0.0.1:11434", "http://192.168.1.20:1234", ""} {
		set(url)
		if code := fix(); code == http.StatusNoContent || len(r.runner.calls) != n {
			t.Errorf("%q: it started LM Studio", url)
		}
	}
	on("linux")
	if c := down("http://localhost:1234/v1"); c.Fix != "" || !strings.Contains(c.Detail, "Open LM Studio") {
		t.Errorf("Linux: %+v", c)
	}
}
