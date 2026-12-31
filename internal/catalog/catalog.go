// Package catalog is the list of apps Homeport can install. Each app is a YAML manifest with a Docker Compose
// template; the manifests are built into the binary.
package catalog

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/template"

	"gopkg.in/yaml.v3"
)

//go:embed apps/*.yaml
var files embed.FS

// SignIn says how an app works with Homeport's sign-in.
type SignIn string

const (
	// SignInHeaders: the app trusts the Remote-User header Homeport adds, so people are signed in to it automatically.
	SignInHeaders SignIn = "headers"
	// SignInGate: Homeport checks who may open it; the app keeps its own accounts.
	SignInGate SignIn = "gate"
	// SignInOwn: the app has its own accounts and apps (phone clients) talk to it directly, so it's public by default.
	SignInOwn SignIn = "own"
)

type App struct {
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Category    string   `yaml:"category"`
	Website     string   `yaml:"website"`
	SignIn      SignIn   `yaml:"signIn"`
	Secrets     []string `yaml:"secrets"`
	// Notes are shown after installing (first sign-in, where the admin password is, and so on).
	Notes   string `yaml:"notes"`
	Compose string `yaml:"compose"`
	// AfterInstall runs inside the app once it's up (after installs and updates). Apps often finish setting
	// themselves up after their first start, so each step is retried for a few minutes until it works.
	AfterInstall []Step `yaml:"afterInstall"`
	// Files lets admins put files the app reads into one of its data folders from the admin panel: downloaded from
	// a link (Kiwix's ZIM files, say), listed and deleted.
	Files *Files `yaml:"files"`
	// OIDC: the app signs people in with Homeport over OpenID Connect. Installing registers it as a client
	// (client id = its id, secret "oidc_client_secret" made for it).
	OIDC *OIDC `yaml:"oidc"`
	// Requires are other catalog apps this one needs (Cove's documents open in Collabora): installing or updating it
	// installs them first, at <id>.<main domain>, when they aren't there. {{domainOf "id"}} is where one is served.
	Requires []string `yaml:"requires"`
	// Guests: the app looks after visitors who aren't signed in itself (with signIn headers). When it's public, Homeport
	// still tells it who is signed in, and adds "Remote-Access: public", which means it may show guests what's public.
	Guests *Guests `yaml:"guests"`
	// VideoChip names the secret an app shows to have videos converted on a Mac's video chip (see the videochip package).
	// They're in its data folder.
	VideoChip *VideoChip `yaml:"videoChip"`
}

type VideoChip struct {
	Secret string `yaml:"secret"`
	Folder string `yaml:"folder"` // in {{.Data}}: the one the app's paths are in
}

// Guests is what people who aren't signed in may reach when the app isn't public.
type Guests struct {
	// Paths are the starts of addresses that need no sign-in, like /s/ for share links whose secret is in the link.
	Paths []string `yaml:"paths"`
}

var guestPathRe = regexp.MustCompile(`^/[a-z0-9_-]+/$`)

func (a App) checkGuests() error {
	if a.Guests == nil {
		return nil
	}
	if a.SignIn != SignInHeaders {
		return errors.New("guests needs signIn: headers")
	}
	for _, p := range a.Guests.Paths {
		if !guestPathRe.MatchString(p) {
			return fmt.Errorf("guests path %q should be one folder, like /s/", p)
		}
	}
	return nil
}

// Allows says whether an address (as the browser sent it) is one guests may open. Only plain addresses are: with an
// encoded or a ".." part the app could take it for another one.
func (g *Guests) Allows(uri string) bool {
	path, _, _ := strings.Cut(uri, "?")
	if g == nil || strings.Contains(path, "..") || strings.Contains(path, "//") {
		return false
	}
	for _, c := range path {
		if !(c == '/' || c == '.' || c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return slices.ContainsFunc(g.Paths, func(p string) bool { return strings.HasPrefix(path, p) })
}

// Files is where an app's files go and what they look like.
type Files struct {
	Folder string `yaml:"folder"` // inside the app's data folder, like "zim"
	Ext    string `yaml:"ext"`    // the files' extension, like ".zim" (links must end with it)
	Find   string `yaml:"find"`   // where to find them, like https://library.kiwix.org
	What   string `yaml:"what"`   // what they're called, like "ZIM files"
}

type OIDC struct {
	// RedirectPaths are where the app receives the sign-in on its own domain, e.g. /apps/user_oidc/code.
	RedirectPaths []string `yaml:"redirectPaths"`
}

// AllSecrets is the manifest's secrets plus the OIDC client secret if it uses OIDC.
func (a App) AllSecrets() []string {
	if a.OIDC != nil {
		return append(append([]string(nil), a.Secrets...), "oidc_client_secret")
	}
	return a.Secrets
}

// A Step is a command run in one of the app's containers.
type Step struct {
	Service string   `yaml:"service"`
	User    string   `yaml:"user"`
	Run     []string `yaml:"run"`
	// InstallOnly: run it on the first install, not after updates (for steps that are slow on a big install).
	InstallOnly bool `yaml:"installOnly"`
}

// Vars fill in a manifest's compose template.
type Vars struct {
	ID         string            // instance id
	Domain     string            // where it's served, e.g. cloud.example.com
	Port       int               // the 127.0.0.1 port Caddy proxies to
	Data       string            // the app's data folder on the host
	Secrets    map[string]string // generated once at install, kept for updates
	AdminUser  string            // the admin who installed it
	AdminEmail string
	TimeZone   string
	MainDomain string // where the portal and the OIDC provider are
	Issuer     string // https://<main domain>
	ClientID   string // the app's OIDC client id
	// CABundle is the certificates apps should trust (the system's, plus Caddy's own on test servers), to mount at
	// /etc/ssl/certs/ca-certificates.crt. CALocal is Caddy's own root alone (empty with Let's Encrypt).
	CABundle    string
	CALocal     string
	InternalTLS bool
	// Origins are the addresses browsers open it at, comma-separated: https://<domain>, and with the internet port too
	// when that isn't 443 (https://<domain>:8443), for apps that check where requests come from (CSRF).
	Origins string
	// HomeNetworks are this machine's home networks, comma-separated (192.168.4.0/22), for apps that look for devices
	// there themselves (from a container, they can't see it).
	HomeNetworks string
	// HostIP is this machine's address on the local network, for apps that serve the network directly (DNS on port
	// 53, say) rather than through Caddy.
	HostIP string
	// LocalAI is the assistant's local model server as a container reaches it (http://host.docker.internal:1234/v1), LocalModel the model it
	// uses, and VideoChip the helper that converts videos on a Mac's video chip. Empty without one.
	LocalAI, LocalModel, VideoChip string
	// Apps are where the installed catalog apps are served, by catalog id (for domainOf).
	Apps map[string]string
}

// All lists the catalog, sorted by name.
func All() ([]App, error) {
	entries, err := files.ReadDir("apps")
	if err != nil {
		return nil, err
	}
	var out []App
	for _, e := range entries {
		b, err := files.ReadFile("apps/" + e.Name())
		if err != nil {
			return nil, err
		}
		var a App
		if err := yaml.Unmarshal(b, &a); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if err := a.checkGuests(); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if a.ID+".yaml" != e.Name() {
			return nil, fmt.Errorf("%s: id %q doesn't match the file name", e.Name(), a.ID)
		}
		if a.SignIn == "" {
			a.SignIn = SignInGate
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// guests are the catalog's apps that have them, read once: they're looked up on every request.
var guests = sync.OnceValue(func() map[string]*Guests {
	out := map[string]*Guests{}
	all, _ := All()
	for _, a := range all {
		if a.Guests != nil {
			out[a.ID] = a.Guests
		}
	}
	return out
})

// GuestsOf is what a catalog app lets guests do, nil for most.
func GuestsOf(id string) *Guests { return guests()[id] }

// Get finds one app.
func Get(id string) (App, bool) {
	all, err := All()
	if err != nil {
		return App{}, false
	}
	for _, a := range all {
		if a.ID == id {
			return a, true
		}
	}
	return App{}, false
}

func (a App) fill(text string, v Vars, more ...template.FuncMap) (string, error) {
	funcs := template.FuncMap{
		"secret": func(name string) (string, error) {
			s, ok := v.Secrets[name]
			if !ok || s == "" {
				return "", fmt.Errorf("secret %q isn't listed in the manifest's secrets", name)
			}
			return s, nil
		},
		// quotemeta makes a value safe inside a regular expression (Collabora's list of allowed Nextclouds).
		"quotemeta": regexp.QuoteMeta,
		// domainOf is where another installed catalog app is served (one the manifest requires).
		"domainOf": func(id string) (string, error) {
			if d := v.Apps[id]; d != "" {
				return d, nil
			}
			if slices.Contains(a.Requires, id) && v.MainDomain != "" { // while checking a manifest: where it would go
				return id + "." + v.MainDomain, nil
			}
			return "", fmt.Errorf("%s isn't installed (list it under requires)", id)
		},
		// Outside the notes, a file isn't read (compose files and commands are written before the app runs).
		"file": func(string) string { return "" },
	}
	for _, m := range more {
		for k, f := range m {
			funcs[k] = f
		}
	}
	t, err := template.New(a.ID).Option("missingkey=error").Funcs(funcs).Parse(text)
	if err != nil {
		return "", fmt.Errorf("%s: %w", a.ID, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, v); err != nil {
		return "", fmt.Errorf("%s: %w", a.ID, err)
	}
	return buf.String(), nil
}

// RenderStep fills in an after-install step's command.
func (a App) RenderStep(s Step, v Vars) ([]string, error) {
	out := make([]string, len(s.Run))
	for i, arg := range s.Run {
		x, err := a.fill(arg, v)
		if err != nil {
			return nil, err
		}
		out[i] = x
	}
	return out, nil
}

// RenderNotes fills in the notes' template values ({{.Domain}} and the like; secrets stay out of notes). Notes that
// don't render are shown as they are.
//
// Notes can also show a file the app writes in its data folder, such as a key it makes when it first starts:
// {{file "data/id_ed25519.pub"}} (a path inside the app's data folder; until the file is there, it says so).
func (a App) RenderNotes(v Vars) string {
	v.Secrets = nil
	text, err := a.fill(a.Notes, v, template.FuncMap{"file": func(rel string) string { return dataFile(v.Data, rel) }})
	if err != nil {
		return strings.TrimSpace(a.Notes)
	}
	return strings.TrimSpace(text)
}

// Render fills in the compose template. Unknown secrets are an error, so a typo can't ship an empty password.
func (a App) Render(v Vars) (string, error) {
	text, err := a.fill(a.Compose, v)
	if err != nil {
		return "", err
	}
	buf := bytes.NewBufferString(text)
	// Must be valid YAML with at least one service.
	var parsed struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(buf.Bytes(), &parsed); err != nil || len(parsed.Services) == 0 {
		return "", fmt.Errorf("%s: the compose template doesn't make a valid compose file: %v", a.ID, err)
	}
	return buf.String(), nil
}

// dataFile is a small text file from inside an app's data folder (never outside it), for its notes.
func dataFile(data, rel string) string {
	clean := filepath.Clean(rel)
	if data == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "(not available)"
	}
	f, err := os.Open(filepath.Join(data, clean))
	if err != nil {
		return "(not there yet: it appears once the app has started; open these notes again in a minute)"
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 4096))
	return strings.TrimSpace(string(b))
}
