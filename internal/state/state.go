// Package state holds everything Homeport knows about the server: settings, users, domains and installed apps.
// It lives in one JSON file, written atomically after every change, readable only by root.
package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TLSMode picks where certificates come from.
type TLSMode string

const (
	// TLSLetsEncrypt gets real certificates (the server must be reachable on ports 80 and 443).
	TLSLetsEncrypt TLSMode = "letsencrypt"
	// TLSInternal uses Caddy's own certificate authority: for test machines and private networks.
	TLSInternal TLSMode = "internal"
)

type Settings struct {
	// MainDomain hosts the portal (/) and the admin panel (/admin).
	MainDomain string  `json:"mainDomain"`
	ACMEEmail  string  `json:"acmeEmail,omitempty"`
	TLS        TLSMode `json:"tls"`
	// AssistantShell lets AI helpers ask to run shell commands on the server (each one still needs approval).
	AssistantShell bool `json:"assistantShell,omitempty"`
	// ApprovalMinutes is how long a change waits for an admin before it's dropped (default 10).
	ApprovalMinutes int `json:"approvalMinutes,omitempty"`
	// Terminal serves a web terminal (the system's login prompt) at /terminal/ on the main domain, for admins.
	Terminal bool `json:"terminal,omitempty"`
	// RouterPorts: Homeport keeps ports 80 and 443 forwarded to it on the home router (UPnP).
	RouterPorts bool `json:"routerPorts,omitempty"`
	// HomeOnInternet puts everything under the home name on the internet: the portal, the admin panel, the AI page
	// and every app (the name and *.name point at the home's public address).
	HomeOnInternet bool `json:"homeOnInternet,omitempty"`
	// InternetPort is the port the internet reaches apps on when the router's 443 goes to another machine (8443): the
	// router sends it to this server's 443. 0 is the usual 443.
	InternetPort int `json:"internetPort,omitempty"`
	// NewAppsDrive is where new apps' folders go: a folder on another drive ("" for Homeport's own folder).
	NewAppsDrive string `json:"newAppsDrive,omitempty"`
	// NoDailyCheck stops the daily check of the server (it runs unless this is set).
	NoDailyCheck bool `json:"noDailyCheck,omitempty"`
	// Chat is how the admin panel's assistant chat picks a model.
	Chat ChatSettings `json:"chat"`
}

// ChatSettings choose the models behind the assistant chat. The Anthropic API key isn't here: it's kept in its own
// root-only file and never sent back to the browser.
type ChatSettings struct {
	// Mode is "auto" (the local model for easy things, Claude for hard ones), "local" or "claude".
	Mode string `json:"mode,omitempty"`
	// AskBeforeCloud makes the chat ask before anything is sent to Claude.
	AskBeforeCloud bool `json:"askBeforeCloud,omitempty"`
	// MonthlyCapUSD stops Claude for the rest of the month once its estimated cost reaches this (0: no cap).
	MonthlyCapUSD float64 `json:"monthlyCapUSD,omitempty"`
	// LocalURL is an OpenAI-compatible server (LM Studio, Ollama…), e.g. http://192.168.1.20:1234/v1.
	LocalURL   string `json:"localURL,omitempty"`
	LocalModel string `json:"localModel,omitempty"`
	// ClaudeModel and Effort tune Claude (defaults claude-opus-5-5, medium).
	ClaudeModel string `json:"claudeModel,omitempty"`
	Effort      string `json:"effort,omitempty"`
}

type User struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email,omitempty"`
	Password    string `json:"password"` // argon2id hash
	// Two-step sign-in: an authenticator app's secret (base32), recovery codes (hashes; each works once), and
	// passkeys. With any of them, signing in with a password asks for a second step.
	TOTP       string    `json:"totp,omitempty"`
	Recovery   []string  `json:"recovery,omitempty"`
	Passkeys   []Passkey `json:"passkeys,omitempty"`
	WebAuthnID []byte    `json:"webauthnId,omitempty"` // the random handle passkeys know this account by
	Groups     []string  `json:"groups,omitempty"`
	Admin      bool      `json:"admin,omitempty"`
	Created    time.Time `json:"created"`
	// Apps are apps this person may open besides those of their groups.
	Apps []string `json:"apps,omitempty"`
	// Ends is when a guest account ends (none: it's not a guest).
	Ends time.Time `json:"ends,omitzero"`
	// Weather is where the portal's weather is for, and in which units.
	Weather *WeatherPlace `json:"weather,omitempty"`
	// Places are up to two more places for the weather (typed ones), and Clocks the world clock's time zones
	// (Europe/London…; nil until they choose, for the usual few).
	Places []WeatherPlace `json:"places,omitempty"`
	Clocks []string       `json:"clocks"` // (no omitempty: an empty list is a choice)
	// Portal is how their portal looks: its background and the parts they've hidden.
	Portal *PortalLook `json:"portal,omitempty"`
	// Links are their own quick links on the portal, and News the news source they last chose ("ap", "bbc"…).
	Links []QuickLink `json:"links,omitempty"`
	News  string      `json:"news,omitempty"`
}

// PortalLook is someone's choice of background ("" for the usual, a preset's name, or "picture" for their own) and
// the parts of the portal they've hidden ("weather", "news"…).
type PortalLook struct {
	Background string   `json:"background,omitempty"`
	Hide       []string `json:"hide,omitempty"`
}

// QuickLink is a site someone keeps on their portal.
type QuickLink struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// WeatherPlace is a user's place for the portal's weather: one they typed (a ZIP code or a town), or where their
// browser said they were (Auto, kept to about a kilometre).
type WeatherPlace struct {
	Name  string  `json:"name"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Query string  `json:"query,omitempty"` // what they typed
	Auto  bool    `json:"auto,omitempty"`
	Units string  `json:"units,omitempty"` // "f" or "c"
	Off   bool    `json:"off,omitempty"`   // weather hidden
}

// InGroup reports whether the user belongs to group g ("all" matches every user but guests, "admins" every admin).
func (u User) InGroup(g string) bool {
	if (g == "all" && !u.Guest()) || (g == "admins" && u.Admin) {
		return true
	}
	for _, x := range u.Groups {
		if x == g {
			return true
		}
	}
	return false
}

type Domain struct {
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
	// Cert is where this domain's certificate comes from; empty follows the server's setting (Settings.TLS).
	Cert CertMode `json:"cert,omitempty"`
	// DynDNS is set for a free domain from a dynamic DNS service, which Homeport keeps pointed at this server.
	DynDNS *DynDNS `json:"dyndns,omitempty"`
}

// CertMode picks one domain's certificate.
type CertMode string

const (
	CertLetsEncrypt CertMode = "letsencrypt" // Caddy gets it from Let's Encrypt
	CertInternal    CertMode = "internal"    // Caddy's own certificate authority
	CertCustom      CertMode = "custom"      // one the admin uploaded
	// CertDNS: Homeport gets one from Let's Encrypt for the name and every name under it (a wildcard), proving it owns
	// the name through its DNS (a home name: no ports needed, so it works for names that point at a home address).
	CertDNS CertMode = "dns"
)

// DynDNS is a free domain kept pointed at this server's public address. Its token isn't here: it's kept in its own
// root-only file.
type DynDNS struct {
	Provider string    `json:"provider"` // "desec" or "duckdns"; home names: "desec" or "cloudflare"
	IPv4     string    `json:"ipv4,omitempty"`
	IPv6     string    `json:"ipv6,omitempty"`
	Updated  time.Time `json:"updated,omitempty"` // last successful update
	Error    string    `json:"error,omitempty"`   // the last update's error, if it failed
	// Home: it points at this server's address on the home network, not at the home's public address, so every device
	// at home reaches it with ordinary DNS, nothing outside can, and it gets a real certificate (CertDNS). Apps under
	// it can still be put on the internet one by one (App.Internet).
	Home bool `json:"home,omitempty"`
	// CertUntil is when its certificate runs out (CertDNS), and CertError why getting one last failed.
	CertUntil time.Time `json:"certUntil,omitempty"`
	CertError string    `json:"certError,omitempty"`
	// Internet is what its internet records were last set to ("ip label…"), for home names.
	Internet string `json:"internet,omitempty"`
	// Zone is the deSEC domain a home name is in, when it's a part of one (home.example.com in example.com); ""
	// when the name is the whole domain (myhome.dedyn.io).
	Zone string `json:"zone,omitempty"`
	// ZoneID is the domain's id at the DNS provider, when it has one (Cloudflare).
	ZoneID string `json:"zoneId,omitempty"`
}

// Access says who may open an app: everyone on the internet, or signed-in users in one of the groups.
type Access struct {
	Public bool     `json:"public,omitempty"`
	Groups []string `json:"groups,omitempty"`
}

type App struct {
	ID        string            `json:"id"`      // instance id, also the folder name (e.g. "nextcloud", "nextcloud-2")
	Catalog   string            `json:"catalog"` // which catalog entry it was installed from
	Name      string            `json:"name"`    // shown in the portal
	Domain    string            `json:"domain"`  // where it's served
	Port      int               `json:"port"`    // its web port on 127.0.0.1
	Access    Access            `json:"access"`
	Secrets   map[string]string `json:"secrets,omitempty"`
	Installed time.Time         `json:"installed"`
	Updated   time.Time         `json:"updated,omitempty"`
	// Notes are the admin's own notes about the app (passwords made during its own setup, say). Like Secrets, they're
	// only in this root-only file and the admin panel, never shown to AI helpers.
	Notes string `json:"notes,omitempty"`
	// Source is set for an app installed from a repository rather than the catalog (its manifest is homeport.yaml in
	// the app's folder).
	Source *Source `json:"source,omitempty"`
	// OIDC is set for apps that sign people in with Homeport over OpenID Connect (client id = app id; the client
	// secret is Secrets["oidc_client_secret"]).
	OIDC *OIDCClient `json:"oidc,omitempty"`
	// Internet puts an app whose address is under the home name (DynDNS.Home) on the internet too: its name alone
	// points at the home's public address. (Apps under other names are on the internet when their name is public.)
	Internet bool `json:"internet,omitempty"`
	// Unfinished is a job on the app that was cut off (Homeport stopped during it): "install", "update", "address",
	// "move" (to another drive), "remove" or "remove-purge". Homeport finishes it when it starts again.
	Unfinished string `json:"unfinished,omitempty"`
	// Stopped: an admin stopped it (or a part of it) on purpose, so nobody is told that it's down.
	Stopped bool `json:"stopped,omitempty"`
	// Guests says that the app looks after visitors who aren't signed in itself (from its manifest, not kept here).
	Guests bool `json:"-"`
}

// Source is where an app from outside the catalog came from.
type Source struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
	// By says who wrote its manifest: "repository" (its own homeport.yaml), a model's name, or "admin" (edited).
	By string `json:"by,omitempty"`
}

type OIDCClient struct {
	RedirectURIs []string `json:"redirectUris"`
}

// RefreshToken lets an app renew a sign-in without the person. Only its hash is stored.
type RefreshToken struct {
	Hash     string    `json:"hash"`
	User     string    `json:"user"`
	Client   string    `json:"client"`
	Scope    string    `json:"scope"`
	AuthTime time.Time `json:"authTime"`
	Expires  time.Time `json:"expires"`
}

// Session is a signed-in browser. Only a hash of its token is stored.
type Session struct {
	TokenHash string    `json:"tokenHash"`
	User      string    `json:"user"`
	Domain    string    `json:"domain"` // the cookie's domain
	Expires   time.Time `json:"expires"`
	// Parent is the portal session an app-domain session came from: signing out of the portal ends both.
	Parent string `json:"parent,omitempty"`
}

type data struct {
	Settings Settings       `json:"settings"`
	Backup   Backup         `json:"backup"`
	Users    []User         `json:"users"`
	Domains  []Domain       `json:"domains"`
	Apps     []App          `json:"apps"`
	Sessions []Session      `json:"sessions"`
	Refresh  []RefreshToken `json:"refresh,omitempty"`
	Sharing  Sharing        `json:"sharing,omitempty"`
	Invites  []Invite       `json:"invites,omitempty"`
	Gone     []string       `json:"gone,omitempty"` // names of deleted users
	Alerts   Alerts         `json:"alerts,omitzero"`

	AutoUpdate AutoUpdate `json:"autoUpdate,omitzero"`
}

// Store is the server's state, safe for use from many goroutines.
type Store struct {
	mu   sync.RWMutex
	path string
	d    data
}

var ErrNotFound = errors.New("not found")

// Path is where the state is kept.
func (s *Store) Path() string { return s.path }

// Open loads the state file, or starts empty if there isn't one yet.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return nil, err
	}
	return s, nil
}

// save writes the whole state atomically (lock held).
func (s *Store) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s.d, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Update changes the state under the write lock and saves it if fn succeeds.
func (s *Store) Update(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := Data{&s.d}
	if err := fn(&view); err != nil {
		return err
	}
	return s.save()
}

// Read looks at the state under the read lock. fn must not keep references to slices it gets.
func (s *Store) Read(fn func(d *Data)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&Data{&s.d})
}

// Data is the state as seen inside Read and Update.
type Data struct{ d *data }

func (v *Data) Settings() *Settings { return &v.d.Settings }

// Sharing is the file shares (Samba) Homeport looks after.
func (v *Data) Sharing() *Sharing { return &v.d.Sharing }

// Sharing: folders shared on the home network (SMB, for Finder, Windows Explorer and phones' file apps).
type Sharing struct {
	Shares []Share `json:"shares,omitempty"`
	// Accounts lists the system accounts Homeport made for sign-ins to shares (removed with them).
	Accounts []string `json:"accounts,omitempty"`
}

// Share is one shared folder.
type Share struct {
	Name string `json:"name"` // what it's called on the network
	Path string `json:"path"`
	// Owner is the system account files in it belong to (whoever writes them over the network).
	Owner string `json:"owner"`
	Off   bool   `json:"off,omitempty"` // not shared for now
	// Guests: anyone on the home network can open it without signing in (read only).
	Guests bool `json:"guests,omitempty"`
	// Access: account → "read" or "write".
	Access  map[string]string `json:"access,omitempty"`
	Comment string            `json:"comment,omitempty"`
}

// Backup is the backup settings and destinations.
func (v *Data) Backup() *Backup { return &v.d.Backup }

// Backup: what's backed up, when, for how long, and where to.
type Backup struct {
	// Password encrypts every backup (restic's repository password). Without it nobody can read them: the admin
	// panel shows it to keep somewhere else.
	Password string `json:"password,omitempty"`
	// Time is when the daily backup runs ("03:00", this server's time; "" for never).
	Time string `json:"time,omitempty"`
	// Keep: how many daily, weekly and monthly backups to keep.
	KeepDaily   int `json:"keepDaily,omitempty"`
	KeepWeekly  int `json:"keepWeekly,omitempty"`
	KeepMonthly int `json:"keepMonthly,omitempty"`
	// NoPause backs apps up while they run (normally each is paused while its files are read, for consistent
	// databases).
	NoPause bool `json:"noPause,omitempty"`
	// Skip lists apps left out of backups (big media libraries, say).
	Skip         []string            `json:"skip,omitempty"`
	Destinations []BackupDestination `json:"destinations,omitempty"`
	// LastScheduled is the day the daily backup last ran ("2026-10-12").
	LastScheduled string `json:"lastScheduled,omitempty"`
}

// BackupDestination is one place backups go.
type BackupDestination struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // sftp, s3, homeport, local
	Name string `json:"name"`
	// sftp: user@host:port, path. local: Path (a mounted drive).
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	User string `json:"user,omitempty"`
	Path string `json:"path,omitempty"`
	// s3: endpoint (https://s3.eu-central-003.backblazeb2.com), bucket, keys.
	Endpoint  string `json:"endpoint,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	AccessKey string `json:"accessKey,omitempty"`
	SecretKey string `json:"secretKey,omitempty"`
	// homeport: another Homeport's Backup space (restic's REST server): address, user name, password.
	URL      string `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Secret   string `json:"secret,omitempty"`

	Off bool `json:"off,omitempty"` // left out of the daily backup
	// The last backup to it.
	LastRun   time.Time `json:"lastRun,omitzero"`
	LastOK    bool      `json:"lastOK,omitempty"`
	LastError string    `json:"lastError,omitempty"`
	LastAdded int64     `json:"lastAdded,omitempty"` // bytes new in that backup
	// The last test of it (reading a sample back).
	LastTest  time.Time `json:"lastTest,omitzero"`
	TestOK    bool      `json:"testOK,omitempty"`
	TestError string    `json:"testError,omitempty"`
	Tested    string    `json:"tested,omitempty"` // what was read back
}

func (v *Data) Users() []User {
	out := append([]User(nil), v.d.Users...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (v *Data) User(name string) (*User, bool) {
	for i := range v.d.Users {
		if v.d.Users[i].Name == name {
			return &v.d.Users[i], true
		}
	}
	return nil, false
}

func (v *Data) AddUser(u User) { v.d.Users = append(v.d.Users, u) }

func (v *Data) DeleteUser(name string) bool {
	for i, u := range v.d.Users {
		if u.Name == name {
			v.d.Users = append(v.d.Users[:i], v.d.Users[i+1:]...)
			// Signed out everywhere.
			v.d.Sessions = filter(v.d.Sessions, func(s Session) bool { return s.User != name })
			v.d.Refresh = filter(v.d.Refresh, func(r RefreshToken) bool { return r.User != name })
			v.d.Alerts.Devices = filter(v.d.Alerts.Devices, func(x AlertDevice) bool { return x.User != name })
			if !v.WasUser(name) {
				v.d.Gone = append(v.d.Gone, name)
			}
			return true
		}
	}
	return false
}

func (v *Data) Domains() []Domain { return append([]Domain(nil), v.d.Domains...) }

func (v *Data) HasDomain(name string) bool {
	for _, d := range v.d.Domains {
		if d.Name == name {
			return true
		}
	}
	return false
}

func (v *Data) Domain(name string) (*Domain, bool) {
	for i := range v.d.Domains {
		if v.d.Domains[i].Name == name {
			return &v.d.Domains[i], true
		}
	}
	return nil, false
}

func (v *Data) AddDomain(d Domain) { v.d.Domains = append(v.d.Domains, d) }

func (v *Data) DeleteDomain(name string) bool {
	n := len(v.d.Domains)
	v.d.Domains = filter(v.d.Domains, func(d Domain) bool { return d.Name != name })
	return len(v.d.Domains) != n
}

func (v *Data) Apps() []App {
	out := append([]App(nil), v.d.Apps...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (v *Data) App(id string) (*App, bool) {
	for i := range v.d.Apps {
		if v.d.Apps[i].ID == id {
			return &v.d.Apps[i], true
		}
	}
	return nil, false
}

// AIDomain is where the AI page is served: ai.<main domain>, unless an app already has that name ("" then, or before
// setup).
func (v *Data) AIDomain() string {
	main := v.Settings().MainDomain
	if main == "" {
		return ""
	}
	name := "ai." + main
	if _, taken := v.AppOn(name); taken {
		return ""
	}
	return name
}

// AppOn is the app served on domain, if any.
func (v *Data) AppOn(domain string) (*App, bool) {
	for i := range v.d.Apps {
		if v.d.Apps[i].Domain == domain {
			return &v.d.Apps[i], true
		}
	}
	return nil, false
}

func (v *Data) AddApp(a App) { v.d.Apps = append(v.d.Apps, a) }

func (v *Data) DeleteApp(id string) bool {
	n := len(v.d.Apps)
	v.d.Apps = filter(v.d.Apps, func(a App) bool { return a.ID != id })
	v.DeleteRefreshOfClient(id)
	v.dropApp(id)
	return len(v.d.Apps) != n
}

// UsedPorts lists the ports apps already have.
func (v *Data) UsedPorts() map[int]bool {
	used := map[int]bool{}
	for _, a := range v.d.Apps {
		used[a.Port] = true
	}
	return used
}

func (v *Data) AddSession(s Session) {
	now := time.Now()
	// Drop expired ones while here.
	v.d.Sessions = filter(v.d.Sessions, func(x Session) bool { return x.Expires.After(now) })
	v.d.Sessions = append(v.d.Sessions, s)
}

func (v *Data) Session(tokenHash string) (*Session, bool) {
	for i := range v.d.Sessions {
		if v.d.Sessions[i].TokenHash == tokenHash && v.d.Sessions[i].Expires.After(time.Now()) {
			return &v.d.Sessions[i], true
		}
	}
	return nil, false
}

// DeleteSession ends a session and every app-domain session made from it.
func (v *Data) DeleteSession(tokenHash string) {
	v.d.Sessions = filter(v.d.Sessions, func(s Session) bool { return s.TokenHash != tokenHash && s.Parent != tokenHash })
}

// Passkey is a passkey (Face ID, Touch ID, a security key) saved for signing in.
type Passkey struct {
	ID         string          `json:"id"` // base64url of the credential id
	Name       string          `json:"name"`
	Host       string          `json:"host"` // the address it was made at (passkeys belong to one)
	Credential json.RawMessage `json:"credential"`
	Added      time.Time       `json:"added"`
	LastUsed   time.Time       `json:"lastUsed,omitempty"`
}

// TwoStep says whether signing in with a password needs a second step.
func (u User) TwoStep() bool { return u.TOTP != "" || len(u.Passkeys) > 0 }

// DeleteSessionsOf signs a user out of every browser and app (after a password change, say).
func (v *Data) DeleteSessionsOf(user string) {
	v.d.Sessions = filter(v.d.Sessions, func(s Session) bool { return s.User != user })
	v.d.Refresh = filter(v.d.Refresh, func(r RefreshToken) bool { return r.User != user })
}

// SignOutElsewhere signs a user out of every browser and app but one session (and the app sessions made from it):
// after they change their own password, the browser they did it in stays signed in.
func (v *Data) SignOutElsewhere(user, keep string) {
	v.d.Sessions = filter(v.d.Sessions, func(s Session) bool { return s.User != user || s.TokenHash == keep || s.Parent == keep })
	v.d.Refresh = filter(v.d.Refresh, func(r RefreshToken) bool { return r.User != user })
}

func (v *Data) AddRefresh(r RefreshToken) {
	now := time.Now()
	v.d.Refresh = filter(v.d.Refresh, func(x RefreshToken) bool { return x.Expires.After(now) })
	v.d.Refresh = append(v.d.Refresh, r)
}

// TakeRefresh uses up a refresh token (each one works once; a new one is issued with it).
func (v *Data) TakeRefresh(hash string) (RefreshToken, bool) {
	for i, r := range v.d.Refresh {
		if r.Hash == hash {
			v.d.Refresh = append(v.d.Refresh[:i], v.d.Refresh[i+1:]...)
			return r, r.Expires.After(time.Now())
		}
	}
	return RefreshToken{}, false
}

// DeleteRefreshOfClient forgets an app's refresh tokens (it was removed).
func (v *Data) DeleteRefreshOfClient(client string) {
	v.d.Refresh = filter(v.d.Refresh, func(r RefreshToken) bool { return r.Client != client })
}

func filter[T any](in []T, keep func(T) bool) []T {
	out := in[:0]
	for _, x := range in {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

// PrivateName says whether Let's Encrypt can't certify a name: home-network names (.local, .lan…), test names, and
// sslip.io/nip.io names (they're for addresses at home). Those get Caddy's own certificates whatever the server's setting.
func PrivateName(domain string) bool {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	for _, suffix := range []string{".local", ".lan", ".home.arpa", ".internal", ".test", ".localhost", ".invalid", ".sslip.io", ".nip.io"} {
		if strings.HasSuffix(domain, suffix) {
			return true
		}
	}
	return false
}

// CertFor is where a domain's certificate comes from: its own choice, or else the server's setting, except that private
// names (PrivateName) always get Caddy's own.
func CertFor(st Settings, domain string, own CertMode) CertMode {
	switch {
	case own != "":
		return own
	case st.TLS == TLSInternal || PrivateName(domain):
		return CertInternal
	}
	return CertLetsEncrypt
}

// HomeNames are home-network names (homeport.local, say) in the domain list that nothing else uses: the portal and
// admin panel answer on them too, whatever the main domain is, so they keep working at home when the main domain is
// a public name the home network can't reach (a backup internet connection, a router without NAT loopback).
func (v *Data) HomeNames() []string {
	var out []string
	for _, d := range v.d.Domains {
		if !strings.HasSuffix(d.Name, ".local") || d.Name == v.d.Settings.MainDomain || d.Name == v.AIDomain() {
			continue
		}
		if _, used := v.AppOn(d.Name); !used {
			out = append(out, d.Name)
		}
	}
	return out
}

// HomeName is the home name with real certificates (DynDNS.Home), or "".
func (v *Data) HomeName() string {
	for _, d := range v.d.Domains {
		if d.DynDNS != nil && d.DynDNS.Home {
			return d.Name
		}
	}
	return ""
}

// SignInName is where people outside sign in when the main domain is the home name (which only works at home):
// signin.<home name>, pointed at the public address while apps under it are on the internet. "" otherwise.
func (v *Data) SignInName() string {
	if h := v.HomeName(); h != "" && h == v.d.Settings.MainDomain {
		return "signin." + h
	}
	return ""
}

// AppAddress is the address to open an app at: its name, with the internet port when it's on the internet under the
// home name and that isn't 443 (photos.home.example.com:8443).
func (v *Data) AppAddress(a App) string { return v.Address(a.Domain) }

// Address is a name with the port to reach it on: names under the home name that point at the public address (all of
// them when everything is on the internet, else apps put there and the sign-in name) go through the router's
// internet port (8443, say); "" when that's 443.
func (v *Data) Address(domain string) string {
	if !v.UnderHome(domain) {
		return domain
	}
	p := v.d.Settings.InternetPort
	if p == 0 || p == 443 {
		return domain
	}
	outside := v.d.Settings.HomeOnInternet || domain == v.SignInName()
	if a, ok := v.AppOn(domain); ok && a.Internet {
		outside = true
	}
	if !outside {
		return domain
	}
	return domain + ":" + strconv.Itoa(p)
}

// UnderHome says whether a name is the home name or under it.
func (v *Data) UnderHome(domain string) bool {
	h := v.HomeName()
	return h != "" && (domain == h || strings.HasSuffix(domain, "."+h))
}

// OnInternet says whether an app can be reached from the internet: under the home name only when it was put on the
// internet, otherwise when its name is a public one.
func (v *Data) OnInternet(a App) bool {
	if v.UnderHome(a.Domain) {
		return a.Internet || v.d.Settings.HomeOnInternet
	}
	return !PrivateName(a.Domain)
}

// PublicBase is the name apps go under on the internet: the main domain when it's a public name, else the first free
// name (DuckDNS, deSEC). "" when there's none yet. Under the home name, apps go on the internet where they are.
func (v *Data) PublicBase() string {
	if m := v.d.Settings.MainDomain; m != "" && !PrivateName(m) && !v.UnderHome(m) {
		return m
	}
	for _, d := range v.d.Domains {
		if d.DynDNS != nil && !d.DynDNS.Home {
			return d.Name
		}
	}
	return ""
}

// HomeBase is the name apps go under on the home network: the home name, or the main domain when it's a .local
// name, else the first home-network name (homeport.local). "" when there's none.
func (v *Data) HomeBase() string {
	if h := v.HomeName(); h != "" {
		return h
	}
	if m := v.d.Settings.MainDomain; strings.HasSuffix(m, ".local") {
		return m
	}
	if h := v.HomeNames(); len(h) > 0 {
		return h[0]
	}
	return ""
}
