package ffhls

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testHash = "0123456789abcdef0123456789abcdef01234567"

func TestParseProbe(t *testing.T) {
	out := `Input #0, matroska,webm, from 'x':
  Stream #0:0: Video: h264 (High), yuv420p(progressive), 1280x720, 25 fps
  Stream #0:1(rus): Audio: ac3, 48000 Hz, 5.1(side), fltp, 384 kb/s (default)
  Stream #0:2(eng): Audio: aac (LC), 48000 Hz, stereo, fltp
`
	info := parseProbe(out)
	if info.video != "h264" {
		t.Fatalf("video = %q", info.video)
	}
	if len(info.audios) != 2 || info.audios[0] != "ac3" || info.audios[1] != "aac" {
		t.Fatalf("audios = %v", info.audios)
	}
}

func TestBuildArgs(t *testing.T) {
	m := New(Config{BaseURL: func() string { return "http://x" }})
	defer m.Stop()
	args := strings.Join(m.buildArgs("in", mediaInfo{video: "h264", audios: []string{"ac3"}}, 0), " ")
	for _, want := range []string{"-c:v copy", "-c:a aac", "-ac 2", "-hls_segment_type fmp4"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	args = strings.Join(m.buildArgs("in", mediaInfo{video: "mpeg4", audios: []string{"aac"}}, 0), " ")
	for _, want := range []string{"-c:v libx264", "-c:a copy"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
}

func ffmpegOrSkip(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	return p
}

func makeSample(t *testing.T, ffmpeg, dir, name string, extra ...string) string {
	t.Helper()
	out := filepath.Join(dir, name)
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=14:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=14:sample_rate=48000"}
	args = append(args, extra...)
	args = append(args, out)
	if b, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("make sample: %v\n%s", err, b)
	}
	return out
}

// fakeServer plays the role of TorrServer: /stream/... serves the sample file
// with range support, and the ffhls routes live on the same port.
func fakeServer(t *testing.T, sample string) (*httptest.Server, *Manager) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/stream/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("link") != testHash {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, sample)
	})
	var m *Manager
	srv := httptest.NewServer(mux)
	m = New(Config{
		BaseURL:        func() string { return srv.URL },
		Dir:            filepath.Join(t.TempDir(), "hls"),
		SegmentSeconds: 4,
		StartTimeout:   60 * time.Second,
	})
	mux.HandleFunc("GET /gst/echo", m.Echo)
	mux.HandleFunc("GET /gst/remove", m.RemoveHandler)
	mux.HandleFunc("GET /gst/{hash}/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		m.Master(w, r, r.PathValue("hash"))
	})
	mux.HandleFunc("GET /gst/{hash}/init.mp4", func(w http.ResponseWriter, r *http.Request) {
		m.File(w, r, r.PathValue("hash"), "init.mp4")
	})
	mux.HandleFunc("GET /gst/{hash}/seg/{name...}", func(w http.ResponseWriter, r *http.Request) {
		m.File(w, r, r.PathValue("hash"), "seg/"+r.PathValue("name"))
	})
	t.Cleanup(func() { m.Stop(); srv.Close() })
	return srv, m
}

func get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// runCase transcodes a sample and checks codecs of what a player would receive.
func runCase(t *testing.T, name string, sampleArgs []string, wantVideo, wantAudio string) {
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	sample := makeSample(t, ffmpeg, tmp, name, sampleArgs...)
	srv, m := fakeServer(t, sample)

	if code, _ := get(t, srv.URL+"/gst/echo"); code != 200 {
		t.Fatalf("echo status %d", code)
	}

	base := srv.URL + "/gst/" + testHash + "/"
	code, pl := get(t, base+"master.m3u8?index=1&audio=0")
	if code != 200 {
		t.Fatalf("master status %d: %s", code, pl)
	}
	if !bytes.Contains(pl, []byte("#EXT-X-MAP")) {
		t.Fatalf("playlist has no init map:\n%s", pl)
	}

	// wait until ffmpeg finished so that the playlist is complete
	for i := 0; i < 120 && !bytes.Contains(pl, []byte("#EXT-X-ENDLIST")); i++ {
		time.Sleep(500 * time.Millisecond)
		_, pl = get(t, base+"master.m3u8?index=1&audio=0")
	}
	if !bytes.Contains(pl, []byte("#EXT-X-ENDLIST")) {
		t.Fatalf("playlist never finished:\n%s", pl)
	}

	// download exactly what a player would: init + every listed segment
	var all bytes.Buffer
	mapRe := regexp.MustCompile(`URI="([^"]+)"`)
	mm := mapRe.FindSubmatch(pl)
	if mm == nil {
		t.Fatal("no MAP uri")
	}
	code, init := get(t, base+string(mm[1]))
	if code != 200 || len(init) == 0 {
		t.Fatalf("init status %d len %d", code, len(init))
	}
	all.Write(init)
	segs := 0
	for _, line := range strings.Split(string(pl), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		code, seg := get(t, base+line)
		if code != 200 || len(seg) == 0 {
			t.Fatalf("segment %s status %d len %d", line, code, len(seg))
		}
		all.Write(seg)
		segs++
	}
	if segs < 3 {
		t.Fatalf("only %d segments for a 14 s clip with 4 s segments", segs)
	}

	out := filepath.Join(tmp, "result.mp4")
	if err := os.WriteFile(out, all.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	info := probeFile(t, ffmpeg, out)
	if info.video != wantVideo {
		t.Errorf("video codec = %q, want %q", info.video, wantVideo)
	}
	if len(info.audios) == 0 || info.audios[0] != wantAudio {
		t.Errorf("audio codecs = %v, want [%s]", info.audios, wantAudio)
	}
	dur := durationOf(t, ffmpeg, out)
	if dur < 12 || dur > 16 {
		t.Errorf("duration = %.1fs, want about 14s", dur)
	}
	t.Logf("%s: %d segments, video=%s audio=%v duration=%.1fs", name, segs, info.video, info.audios, dur)

	// removal cleans up
	if code, _ := get(t, srv.URL+"/gst/remove?hash="+testHash); code != 200 {
		t.Errorf("remove status %d", code)
	}
	if code, _ := get(t, base+"init.mp4"); code != 404 {
		t.Errorf("after remove init.mp4 status = %d, want 404", code)
	}
	_ = m
}

func probeFile(t *testing.T, ffmpeg, file string) mediaInfo {
	out, _ := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-i", file).CombinedOutput()
	return parseProbe(string(out))
}

var durRe = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+\.\d+)`)

func durationOf(t *testing.T, ffmpeg, file string) float64 {
	out, _ := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-i", file).CombinedOutput()
	m := durRe.FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("no duration in:\n%s", out)
	}
	var h, mi int
	var s float64
	fmt.Sscan(m[1], &h)
	fmt.Sscan(m[2], &mi)
	fmt.Sscan(m[3], &s)
	return float64(h*3600+mi*60) + s
}

func TestAC3MatroskaBecomesAAC(t *testing.T) {
	runCase(t, "ac3.mkv",
		[]string{"-c:v", "libx264", "-g", "25", "-pix_fmt", "yuv420p", "-c:a", "ac3", "-b:a", "384k"},
		"h264", "aac")
}

func TestMpeg4AviBecomesH264AAC(t *testing.T) {
	runCase(t, "old.avi",
		[]string{"-c:v", "mpeg4", "-q:v", "5", "-c:a", "ac3", "-b:a", "192k"},
		"h264", "aac")
}

func TestEchoWithoutFFmpeg(t *testing.T) {
	m := New(Config{BaseURL: func() string { return "http://x" }, FFmpeg: "/definitely/not/here"})
	defer m.Stop()
	rec := httptest.NewRecorder()
	m.Echo(rec, httptest.NewRequest("GET", "/gst/echo", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("echo status = %d, want 503 so Lampa falls back to plain streaming", rec.Code)
	}
}

func TestRejectsBadHashAndTraversal(t *testing.T) {
	m := New(Config{BaseURL: func() string { return "http://x" }, FFmpeg: "/bin/true"})
	defer m.Stop()
	rec := httptest.NewRecorder()
	m.Master(rec, httptest.NewRequest("GET", "/gst/..%2f..%2fetc/master.m3u8", nil), "../../etc")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("bad hash status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	m.File(rec, httptest.NewRequest("GET", "/x", nil), testHash, "../../etc/passwd")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("traversal status = %d", rec.Code)
	}
}

func TestDownloadsFFmpegWhenMissing(t *testing.T) {
	real := ffmpegOrSkip(t)
	// serve a zip that contains a tiny shell script named ffmpeg
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	fw, _ := zw.Create("ffmpeg")
	_, _ = fw.Write([]byte("#!/bin/sh\necho 'ffmpeg version test-download'\n"))
	_ = zw.Close()
	_ = real
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zbuf.Bytes())
	}))
	defer srv.Close()

	t.Setenv("PATH", t.TempDir()) // hide the system ffmpeg
	extra := t.TempDir()
	m := New(Config{BaseURL: func() string { return "http://x" }, ExtraDirs: []string{extra}, DownloadURL: srv.URL})
	defer m.Stop()
	if m.FindFFmpeg() != "" {
		t.Skip("an ffmpeg sits next to the test binary")
	}
	rec := httptest.NewRecorder()
	m.Echo(rec, httptest.NewRequest("GET", "/gst/echo", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("first echo = %d, want 503 while downloading", rec.Code)
	}
	for i := 0; i < 50 && m.FindFFmpeg() == ""; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if m.FindFFmpeg() == "" {
		t.Fatalf("ffmpeg was not downloaded, state=%q", m.downloadState())
	}
	rec = httptest.NewRecorder()
	m.Echo(rec, httptest.NewRequest("GET", "/gst/echo", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "test-download") {
		t.Fatalf("echo after download = %d %s", rec.Code, rec.Body.String())
	}
}
