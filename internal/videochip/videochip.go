// Package videochip converts videos for apps on a Mac's video chip, which containers can't reach. An app says which of
// its own files to convert and how; it's never a command. ffmpeg gets those files already opened and runs in a sandbox
// without other files or the network, as a video from anywhere could be made to attack it.
package videochip

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Addr is where apps reach it, as host.docker.internal: only from this computer.
const Addr = "127.0.0.1:7897"

// Job is one video to convert. Paths are in the app's data folder.
type Job struct {
	Src    string  `json:"src"`
	Video  int     `json:"video"` // the streams in src
	Audio  int     `json:"audio"` // -1 without sound
	From   float64 `json:"from"`
	Length float64 `json:"length"` // 0 for all of it
	Max60  bool    `json:"max60"`
	// Software has the processor read src, and the chip only write: for AV1, which chips before the M3 can't read.
	Software bool     `json:"software"`
	Outputs  []Output `json:"outputs"`
}

type Output struct {
	Dst      string `json:"dst"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	MaxRate  int64  `json:"maxRate"`  // bits a second; 0 for one good quality instead
	Keys     string `json:"keys"`     // where key frames go: "every2s", or "source" for where src has them
	Sound    string `json:"sound"`    // "", "copy" or "aac"
	Channels int    `json:"channels"` // for aac
}

// App is who asks: its data folder.
type App struct{ ID, Data string }

type Server struct {
	// Apps lists the apps that may ask, by their token.
	Apps func() map[string]App
	// Install gets ffmpeg when it isn't there yet.
	Install func(ctx context.Context) error

	installing sync.Mutex
	slots      chan struct{}
	once       sync.Once
}

const profile = `(version 1)(allow default)(deny network*)(deny file-write*)(allow file-write* (literal "/dev/null"))
(deny file-read* (subpath "/Users") (subpath "/Volumes") (subpath "/private/tmp") (subpath "/private/var/folders"))
(deny process-fork)`

var pathRe = regexp.MustCompile(`^videos/[a-z0-9]{1,40}/[a-z0-9.-]{1,60}$`)

func (j *Job) check() error {
	ok := func(p string) bool { return pathRe.MatchString(p) && !strings.Contains(p, "..") }
	if !ok(j.Src) || len(j.Outputs) == 0 || len(j.Outputs) > 6 || j.Video < 0 || j.Video > 99 || j.Audio < -1 || j.Audio > 99 || j.From < 0 || j.Length < 0 {
		return errors.New("that isn't a job")
	}
	for i, o := range j.Outputs {
		if !ok(o.Dst) || !strings.HasSuffix(o.Dst, ".mp4") || o.Dst == j.Src || slices.ContainsFunc(j.Outputs[:i], func(x Output) bool { return x.Dst == o.Dst }) || o.Width < 2 || o.Height < 2 || o.Width > 8192 || o.Height > 8192 || o.Width%2+o.Height%2 != 0 ||
			o.MaxRate < 0 || !slices.Contains([]string{"every2s", "source"}, o.Keys) || !slices.Contains([]string{"", "copy", "aac"}, o.Sound) || o.Channels < 0 || o.Channels > 2 {
			return errors.New("that isn't a job")
		}
	}
	return nil
}

// args are ffmpeg's: the source is open as 3, the outputs from 4.
func (j *Job) args() []string {
	n := strconv.Itoa
	secs := func(s float64) string { return strconv.FormatFloat(s, 'f', 3, 64) }
	a := []string{"-hide_banner", "-nostdin", "-v", "error", "-progress", "pipe:1", "-nostats"}
	if j.From > 0 {
		a = append(a, "-ss", secs(j.From))
	}
	if j.Length > 0 {
		a = append(a, "-t", secs(j.Length))
	}
	if !j.Software {
		a = append(a, "-hwaccel", "videotoolbox")
	}
	a = append(a, "-protocol_whitelist", "fd", "-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,mpegts,mpeg,mpegvideo,asf,flv,mxf,ogg,dv,h264,hevc", "-fd", "3", "-i", "fd:")
	for i, o := range j.Outputs {
		a = append(a, "-map", "0:"+n(j.Video))
		if o.Sound != "" && j.Audio >= 0 {
			a = append(a, "-map", "0:"+n(j.Audio))
		}
		// No metadata: a phone's videos say where they were taken.
		a = append(a, "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1", "-vf", fmt.Sprintf("scale=%d:%d:flags=lanczos,setsar=1,format=yuv420p", o.Width, o.Height),
			"-c:v", "h264_videotoolbox", "-profile:v", "high", "-g", "9999")
		if o.MaxRate > 0 {
			a = append(a, "-b:v", strconv.FormatInt(o.MaxRate*7/10, 10), "-maxrate", strconv.FormatInt(o.MaxRate, 10))
		} else {
			a = append(a, "-q:v", "70")
		}
		if o.Keys == "source" {
			a = append(a, "-force_key_frames", "source")
		} else {
			a = append(a, "-force_key_frames", "expr:gte(t,n_forced*2)")
		}
		if j.Max60 {
			a = append(a, "-r", "60")
		}
		if j.Audio >= 0 {
			switch o.Sound {
			case "copy":
				a = append(a, "-c:a", "copy")
			case "aac":
				a = append(a, "-c:a", "aac", "-b:a", "192k", "-ac", n(max(1, o.Channels)))
			}
		}
		a = append(a, "-max_muxing_queue_size", "4096", "-f", "mp4", "-fd", n(4+i), "fd:")
	}
	return a
}

func (s *Server) app(r *http.Request) (App, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var found App
	ok := false
	for t, a := range s.Apps() {
		if len(t) >= 16 && subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			found, ok = a, true
		}
	}
	return found, ok
}

func ffmpeg() string {
	for _, p := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real
		}
	}
	return ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.once.Do(func() { s.slots = make(chan struct{}, 2) })
	if r.Method != http.MethodPost || r.URL.Path != "/convert" {
		http.NotFound(w, r)
		return
	}
	app, ok := s.app(r)
	if !ok {
		http.Error(w, "not one of the apps", http.StatusUnauthorized)
		return
	}
	var job Job
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&job); err != nil {
		http.Error(w, "that isn't a job", http.StatusBadRequest)
		return
	}
	if err := job.check(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	bin := ffmpeg()
	if bin == "" {
		if s.Install != nil && s.installing.TryLock() {
			go func() {
				defer s.installing.Unlock()
				log.Print("Installing ffmpeg, to convert videos on this Mac's video chip")
				if err := s.Install(context.WithoutCancel(r.Context())); err != nil {
					log.Printf("ffmpeg wasn't installed: %v", err)
				}
			}()
		}
		http.Error(w, "ffmpeg isn't installed yet", http.StatusServiceUnavailable)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		http.Error(w, "busy with other videos", http.StatusServiceUnavailable)
		return
	}
	files, err := openAll(app.Data, &job)
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	if err != nil {
		http.Error(w, "the files can't be opened", http.StatusBadRequest)
		log.Printf("%s: a video's files can't be opened: %v", app.ID, err)
		return
	}
	cmd := exec.CommandContext(r.Context(), "/usr/bin/sandbox-exec", append([]string{"-p", profile, bin}, job.args()...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.ExtraFiles = files
	said := &tail{}
	cmd.Stderr = said
	w.Header().Set("Content-Type", "text/plain")
	cmd.Stdout = flusher{w}
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).Flush()
	if err := cmd.Run(); err != nil {
		if r.Context().Err() == nil {
			lines := strings.Split(strings.TrimSpace(string(said.b)), "\n")
			log.Printf("%s: a video wasn't converted on the video chip: %v %s", app.ID, err, lines[len(lines)-1])
			_, _ = fmt.Fprintf(w, "result=error: %s\n", lines[len(lines)-1])
		}
		return
	}
	_, _ = io.WriteString(w, "result=ok\n")
}

// openAll opens a job's files, the source first. os.Root doesn't follow links out of the app's folder: an app could make
// one, and must not get at other files on this computer through it. New files belong to whoever owns the source, as
// the app expects.
func openAll(data string, job *Job) ([]*os.File, error) {
	root, err := os.OpenRoot(data)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	src, err := root.Open(job.Src)
	if err != nil {
		return nil, err
	}
	files := []*os.File{src}
	if fi, err := src.Stat(); err != nil || !fi.Mode().IsRegular() {
		return files, errors.New("the video isn't a file")
	}
	for _, o := range job.Outputs {
		if err := root.Remove(o.Dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return files, err
		}
		f, err := root.OpenFile(o.Dst, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return files, err
		}
		files = append(files, f)
	}
	return files, nil
}

type flusher struct{ w http.ResponseWriter }

func (f flusher) Write(b []byte) (int, error) {
	n, err := f.w.Write(b)
	_ = http.NewResponseController(f.w).Flush()
	return n, err
}

// tail keeps the end of what ffmpeg says.
type tail struct{ b []byte }

func (t *tail) Write(b []byte) (int, error) {
	t.b = append(t.b, b...)
	if len(t.b) > 4000 {
		t.b = slices.Clone(t.b[len(t.b)-2000:])
	}
	return len(b), nil
}
