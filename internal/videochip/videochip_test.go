package videochip

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const token = "0123456789abcdef0123"

func setup(t *testing.T) (*httptest.Server, string) {
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "videos", "abc"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(&Server{Apps: func() map[string]App { return map[string]App{token: {"reelhouse", data}, "": {"broken", "/"}} }})
	t.Cleanup(s.Close)
	return s, data
}

func ask(t *testing.T, ctx context.Context, s *httptest.Server, key, body string) (int, string) {
	t.Helper()
	r, _ := http.NewRequestWithContext(ctx, "POST", s.URL+"/convert", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := res.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return res.StatusCode, b.String()
		}
	}
}

const out = `{"dst":"videos/abc/chip.mp4","width":640,"height":360,"keys":"every2s","sound":"aac","channels":1}`

func TestRefuses(t *testing.T) {
	s, data := setup(t)
	good := `{"src":"videos/abc/source","video":0,"audio":1,"outputs":[` + out + `]}`
	for _, k := range []string{"", "wrong", token + "x", token[:19]} {
		if c, _ := ask(t, t.Context(), s, k, good); c != 401 {
			t.Errorf("token %q: %d", k, c)
		}
	}
	for _, b := range []string{"", "{}", strings.Replace(good, "videos/abc/source", "../secret", 1), strings.Replace(good, "videos/abc/source", "videos/abc/../../x", 1), strings.Replace(good, "videos/abc/source", "/etc/passwd", 1),
		strings.Replace(good, "videos/abc/chip.mp4", "videos/abc/video.json", 1), strings.Replace(good, "videos/abc/chip.mp4", "settings.mp4", 1), strings.Replace(good, "640", "641", 1), strings.Replace(good, "every2s", "0 -i x", 1), strings.Replace(good, `[`+out, `[`+out+`,`+out, 1)} {
		if c, _ := ask(t, t.Context(), s, token, b); c != 400 {
			t.Errorf("%s: %d", b, c)
		}
	}
	if ffmpeg() == "" {
		t.Skip("no ffmpeg")
	}
	// Links the app made lead nowhere outside its folder.
	other := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(other, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(other, filepath.Join(data, "videos", "abc", "source"))
	if c, _ := ask(t, t.Context(), s, token, good); c != 400 {
		t.Error("a link as the source:", c)
	}
	_ = os.Remove(filepath.Join(data, "videos", "abc", "source"))
	_ = os.WriteFile(filepath.Join(data, "videos", "abc", "source"), []byte("#EXTM3U\n#EXTINF:1,\nfile://"+other+"\n"), 0o600)
	_ = os.Symlink(other, filepath.Join(data, "videos", "abc", "chip.mp4"))
	if _, b := ask(t, t.Context(), s, token, good); !strings.Contains(b, "result=error") {
		t.Error("a list of other files:", b)
	}
	if b, _ := os.ReadFile(other); string(b) != "private" {
		t.Error("it wrote through a link")
	}
}

func TestConverts(t *testing.T) {
	if runtime.GOOS != "darwin" || ffmpeg() == "" {
		t.Skip("needs a Mac with ffmpeg")
	}
	s, data := setup(t)
	dir := filepath.Join(data, "videos", "abc")
	make := func(secs string) {
		if o, err := exec.Command(ffmpeg(), "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=1280x720:r=30", "-f", "lavfi", "-i", "sine", "-t", secs, "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error", "-c:a", "aac", "-f", "matroska", filepath.Join(dir, "source")).CombinedOutput(); err != nil {
			t.Fatal(err, string(o))
		}
	}
	make("7")
	probe := func(f string, what ...string) string {
		b, err := exec.Command(filepath.Join(filepath.Dir(ffmpeg()), "ffprobe"), append(append([]string{"-v", "error"}, what...), "-of", "csv=p=0", filepath.Join(dir, f))...).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(b))
		}
		return strings.TrimSpace(string(b))
	}
	c, b := ask(t, t.Context(), s, token, `{"src":"videos/abc/source","video":0,"audio":1,"from":1,"length":5,"outputs":[`+out+`,{"dst":"videos/abc/chip2.mp4","width":426,"height":240,"maxRate":500000,"keys":"source"}]}`)
	if strings.Contains(b, "Cannot create compression session") {
		t.Skip("no video chip here")
	}
	if c != 200 || !strings.HasSuffix(b, "result=ok\n") || !strings.Contains(b, "out_time_us=") {
		t.Fatal(c, b)
	}
	if x := probe("chip.mp4", "-show_entries", "stream=codec_name,width,height,channels"); x != "h264,640,360\naac,1" {
		t.Error(x)
	}
	if x := probe("chip2.mp4", "-show_entries", "stream=codec_name,width,height"); x != "h264,426,240" {
		t.Error(x)
	}
	keys := 0
	for _, l := range strings.Split(probe("chip.mp4", "-select_streams", "v", "-show_entries", "packet=flags"), "\n") {
		if strings.HasPrefix(l, "K") {
			keys++
		}
	}
	if keys != 3 {
		t.Errorf("%d key frames in 5 seconds", keys)
	}
	// AV1 that the processor reads.
	if o, err := exec.Command(ffmpeg(), "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=30", "-t", "2", "-c:v", "libsvtav1", "-preset", "12", "-pix_fmt", "yuv420p", "-f", "matroska", filepath.Join(dir, "source")).CombinedOutput(); err != nil {
		t.Logf("no AV1 to try: %s", o)
	} else {
		if c, b := ask(t, t.Context(), s, token, `{"src":"videos/abc/source","video":0,"audio":-1,"software":true,"outputs":[`+out+`]}`); c != 200 || !strings.HasSuffix(b, "result=ok\n") {
			t.Error("AV1:", c, b)
		}
		if x := probe("chip.mp4", "-show_entries", "stream=codec_name,width,height"); x != "h264,640,360" {
			t.Error("AV1:", x)
		}
	}
	// It stops when the app goes away.
	make("60")
	ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
	defer cancel()
	ask(t, ctx, s, token, `{"src":"videos/abc/source","video":0,"audio":1,"outputs":[`+out+`]}`)
	for i := 0; ; i++ {
		o, _ := exec.Command("pgrep", "-f", "sandbox-exec.*h264_videotoolbox|ffmpeg.*format_whitelist.*h264_videotoolbox").Output()
		if len(o) == 0 {
			break
		}
		if i > 20 {
			t.Fatal("ffmpeg goes on")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
