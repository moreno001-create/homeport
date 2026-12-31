package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"homeport/internal/assist"
)

// modelServer says which program a local AI address belongs to ("ollama", "lmstudio", or "" when the address doesn't
// tell), and whether it's on this machine. It's told by the port, since it's asked when the program doesn't answer.
func (s *Server) modelServer(base string) (kind string, here bool) {
	u, err := url.Parse(base)
	if err != nil {
		return "", false
	}
	switch u.Port() {
	case "11434":
		kind = "ollama"
	case "1234":
		kind = "lmstudio"
	}
	h := u.Hostname()
	return kind, h == "localhost" || h == "::1" || strings.HasPrefix(h, "127.") || slices.Contains(s.localAddrs(), h)
}

func modelGuide(kind string, _ bool) string {
	if kind == "lmstudio" {
		return "lm-studio-problems"
	}
	return "ollama-problems"
}

// modelServerDown is the check's answer when the local AI doesn't: with the repair that suits the program it is.
func (s *Server) modelServerDown(base string, err error) Check {
	kind, here := s.modelServer(base)
	name := map[string]string{"ollama": "Ollama", "lmstudio": "LM Studio"}[kind]
	c := Check{Title: "The local AI model server doesn't answer", State: "bad", Detail: err.Error(), Guide: modelGuide(kind, here)}
	if name != "" {
		c.Title = name + " doesn't answer"
	}
	switch {
	case !here:
		c.Detail += " It's on another computer: see that it's on, and that its model server runs."
	case kind == "ollama":
		c.Fix, c.FixLabel = "restart:ollama", "Restart Ollama"
	case kind == "lmstudio" && s.lms() != "":
		c.Fix, c.FixLabel = "lmstudio", "Start LM Studio's server"
	case kind == "lmstudio":
		c.Detail += " Open LM Studio and start its server (Developer page)."
	}
	return c
}

// lms is LM Studio's command, or "" when it isn't here. LM Studio belongs to the person who signs in to a Mac, whom
// Homeport runs as there; on Linux Homeport is root, for whom it can't be started.
func (s *Server) lms() string {
	if s.platformName() != "macos" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".lmstudio", "bin", "lms")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	p, _ := exec.LookPath("lms")
	return p
}

// startLMStudio starts LM Studio's model server, on the port the settings say.
func (s *Server) startLMStudio(ctx context.Context) error {
	base, err := assist.LocalBase(s.settings().Chat.LocalURL)
	if err != nil {
		return err
	}
	if kind, here := s.modelServer(base); kind != "lmstudio" || !here {
		return errors.New("the local AI isn't LM Studio on this machine")
	}
	lms := s.lms()
	if lms == "" {
		return errors.New("LM Studio's command isn't here: open LM Studio and start its server (Developer page)")
	}
	u, _ := url.Parse(base)
	args := []string{"server", "start", "--port", u.Port()}
	if h := u.Hostname(); h != "localhost" && h != "::1" && !strings.HasPrefix(h, "127.") || servesNetwork(lms) {
		args = append(args, "--bind", "0.0.0.0") // without it, it would only serve this machine from now on
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if out, err := s.Apps.Runner.Output(ctx, "", lms, args...); err != nil {
		return fmt.Errorf("LM Studio's server didn't start: %v %s", err, strings.TrimSpace(out))
	}
	return nil
}

// servesNetwork says whether LM Studio is set to serve other computers too.
func servesNetwork(lms string) bool {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(lms)), ".internal", "http-server-config.json"))
	var c struct{ NetworkInterface string }
	return err == nil && json.Unmarshal(b, &c) == nil && c.NetworkInterface == "0.0.0.0"
}
