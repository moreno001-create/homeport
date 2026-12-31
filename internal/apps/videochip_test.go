package apps

import (
	"path/filepath"
	"testing"

	"homeport/internal/state"
)

func TestFromContainer(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:1234/v1":     "http://host.docker.internal:1234/v1",
		"http://localhost:11434":       "http://host.docker.internal:11434",
		"http://192.168.1.20:1234/v1":  "http://192.168.1.20:1234/v1",
		"":                             "",
		"file:///etc/passwd":           "",
		"http://a:b@192.168.1.20:1234": "",
		"http://x/\"\n  evil: 1":       "",
		"http://x/${HOME}":             "",
	} {
		if got := fromContainer(raw); got != want {
			t.Errorf("%q: %q, not %q", raw, got, want)
		}
	}
}

func TestVideoChipApps(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{Store: store, Root: "/apps"}
	if err := store.Update(func(d *state.Data) error {
		for _, a := range []state.App{{ID: "reelhouse", Catalog: "reelhouse", Domain: "reelhouse.example.com", Port: 18001, Secrets: map[string]string{"video_chip": "0123456789abcdef0123"}},
			{ID: "old", Catalog: "reelhouse", Domain: "old.example.com", Port: 18002}, {ID: "kiwix", Catalog: "kiwix", Domain: "kiwix.example.com", Port: 18003, Secrets: map[string]string{"video_chip": "x"}}} {
			d.AddApp(a)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := m.VideoChipApps()
	if len(got) != 1 || got["0123456789abcdef0123"].Data != "/apps/reelhouse/data/data" {
		t.Errorf("%+v", got)
	}
}
