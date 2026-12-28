package ffhls

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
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
	for _, want := range []string{"-c:v copy", "-c:a aac", "-ac 2", "-hls_segment_type mpegts"} {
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
		FFmpeg:         os.Getenv("FFHLS_TEST_FFMPEG"), // e.g. to run the suite against another ffmpeg build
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
	if !bytes.Contains(pl, []byte("seg/")) {
		t.Fatalf("playlist does not point into seg/:\n%s", pl)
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
	segs := 0
	seen := map[string]bool{}
	for _, line := range strings.Split(string(pl), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if seen[line] {
			t.Fatalf("segment %s listed twice:\n%s", line, pl)
		}
		seen[line] = true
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

	out := filepath.Join(tmp, "result.ts")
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
	if code, _ := get(t, base+"seg/00000.ts"); code != 404 {
		t.Errorf("after remove segment status = %d, want 404", code)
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

var startRe = regexp.MustCompile(`start: (\d+\.\d+)`)

func startOf(t *testing.T, ffmpeg, file string) float64 {
	out, _ := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-i", file).CombinedOutput()
	m := startRe.FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("no start in:\n%s", out)
	}
	var s float64
	fmt.Sscan(m[1], &s)
	return s
}

func TestSeekableMatroska(t *testing.T) {
	seekCase(t, "mkv", []string{"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p"})
}

// no keyframe index to read: fixed grid with forced keyframes
func TestSeekableAVIGrid(t *testing.T) {
	seekCase(t, "avi", []string{"-c:v", "mpeg4", "-q:v", "5", "-g", "50"})
}

func TestParseDuration(t *testing.T) {
	info := parseProbe("  Duration: 01:56:33.20, start: 0.000000, bitrate: 5000 kb/s\n  Stream #0:0: Video: mpeg4, yuv420p, 688x384\n")
	if info.duration < 6993 || info.duration > 6993.5 {
		t.Fatalf("duration = %v", info.duration)
	}
	if parseProbe("Duration: N/A, bitrate: N/A").duration != 0 {
		t.Fatal("N/A duration must be 0")
	}
}

// old video codecs are re-encoded, the cut points then come from forced keyframes
// 10-bit H.264 is converted to 8-bit, which every player decodes
func TestSeekableMatroska10Bit(t *testing.T) {
	seekCase(t, "mkv", []string{"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p10le", "-profile:v", "high10"})
}

func TestSeekableMatroskaReencode(t *testing.T) {
	seekCase(t, "mkv", []string{"-c:v", "mpeg4", "-q:v", "5", "-g", "50"})
}

func seekCase(t *testing.T, ext string, video []string) {
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	sample := filepath.Join(tmp, "long."+ext)
	sargs := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=120:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=120:sample_rate=48000"}
	sargs = append(sargs, video...)
	sargs = append(sargs, "-c:a", "ac3", "-b:a", "192k", sample)
	if b, err := exec.Command(ffmpeg, sargs...).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v\n%s", err, b)
	}
	srv, m := fakeServer(t, sample)
	base := srv.URL + "/gst/" + testHash + "/"

	code, pl := get(t, base+"master.m3u8?index=1&audio=0")
	if code != 200 {
		t.Fatalf("master %d: %s", code, pl)
	}
	if !bytes.Contains(pl, []byte("#EXT-X-ENDLIST")) || !bytes.Contains(pl, []byte("PLAYLIST-TYPE:VOD")) {
		t.Fatalf("not a complete VOD playlist:\n%s", pl)
	}
	var names []string
	var total float64
	for _, line := range strings.Split(string(pl), "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			var d float64
			fmt.Sscan(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), &d)
			total += d
		} else if strings.HasPrefix(line, "seg/") {
			names = append(names, line)
		}
	}
	if total < 118 || total > 122 || len(names) < 15 {
		t.Fatalf("playlist total %.1fs with %d segments", total, len(names))
	}
	t.Logf("playlist: %d segments, %.1fs", len(names), total)

	// expected start time of segment i from the playlist
	starts := make([]float64, len(names))
	{
		acc := 0.0
		i := 0
		for _, line := range strings.Split(string(pl), "\n") {
			if strings.HasPrefix(line, "#EXTINF:") {
				var d float64
				fmt.Sscan(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), &d)
				starts[i] = acc
				acc += d
				i++
			}
		}
	}

	check := func(i int) {
		t.Helper()
		code, seg := get(t, base+names[i])
		if code != 200 || len(seg) == 0 {
			t.Fatalf("segment %d: status %d len %d", i, code, len(seg))
		}
		f := filepath.Join(tmp, fmt.Sprintf("s%d.ts", i))
		if err := os.WriteFile(f, seg, 0o644); err != nil {
			t.Fatal(err)
		}
		info := probeFile(t, ffmpeg, f)
		if info.video != "h264" || len(info.audios) == 0 || info.audios[0] != "aac" {
			t.Fatalf("segment %d codecs: %v %v", i, info.video, info.audios)
		}
		if info.pixFmt != "yuv420p" {
			t.Fatalf("segment %d pixel format %q, want yuv420p", i, info.pixFmt)
		}
		st := startOf(t, ffmpeg, f)
		if st < starts[i]-0.6 || st > starts[i]+0.6 {
			t.Fatalf("segment %d starts at %.2f, playlist says %.2f", i, st, starts[i])
		}
		t.Logf("segment %d ok: start %.2f (plan %.2f), %d bytes", i, st, starts[i], len(seg))
	}

	check(0)
	check(1)
	check(2)
	n := len(names)
	check(n - 5) // jump far ahead
	check(n - 4)
	check(n - 3)
	check(3) // jump back
	check(4)
	check(n / 2) // jump to the middle
	check(n/2 + 1)
	check(n - 1) // the last one

	// normal playback from the start: ffmpeg gets paused when far ahead and resumed later
	for i := 0; i < n; i++ {
		code, seg := get(t, base+names[i])
		if code != 200 || len(seg) < 1000 {
			t.Fatalf("sequential segment %d: status %d len %d", i, code, len(seg))
		}
		time.Sleep(150 * time.Millisecond)
	}

	if code, _ := get(t, base+"seg/99999.ts"); code != 404 {
		t.Errorf("out of range segment = %d, want 404", code)
	}
	_ = m
}

// zero-crossing frequency estimate of the audio in a segment (mono, 8 kHz)
func toneOf(t *testing.T, ffmpeg, file string) float64 {
	t.Helper()
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-i", file,
		"-t", "2", "-vn", "-ac", "1", "-ar", "8000", "-f", "s16le", "-").Output()
	if err != nil || len(out) < 2000 {
		t.Fatalf("decode %s: %v (%d bytes)", file, err, len(out))
	}
	n := len(out) / 2
	cross := 0
	prev := int16(0)
	for i := 0; i < n; i++ {
		v := int16(uint16(out[2*i]) | uint16(out[2*i+1])<<8)
		if (prev < 0 && v >= 0) || (prev >= 0 && v < 0) {
			cross++
		}
		prev = v
	}
	return float64(cross) / 2 / (float64(n) / 8000)
}

func TestAudioTracksSwitching(t *testing.T) {
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	sample := filepath.Join(tmp, "multi.mkv")
	if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=120:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=120:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=120:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=1320:duration=120:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a",
		"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-b:a", "192k",
		"-metadata:s:a:0", "language=rus", "-metadata:s:a:0", "title=Первый перевод",
		"-metadata:s:a:1", "language=eng", "-metadata:s:a:1", `title=Second "dub"`,
		"-metadata:s:a:2", "language=ukr",
		sample).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v\n%s", err, b)
	}
	srv, m := fakeServer(t, sample)
	mux := srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /gst/{hash}/video.m3u8", func(w http.ResponseWriter, r *http.Request) {
		m.Video(w, r, r.PathValue("hash"))
	})
	mux.HandleFunc("GET /gst/{hash}/audio/{name...}", func(w http.ResponseWriter, r *http.Request) {
		m.Audio(w, r, r.PathValue("hash"), r.PathValue("name"))
	})
	base := srv.URL + "/gst/" + testHash + "/"

	code, master := get(t, base+"master.m3u8?index=1&audio=1")
	if code != 200 {
		t.Fatalf("master %d: %s", code, master)
	}
	ms := string(master)
	if strings.Count(ms, "#EXT-X-MEDIA:TYPE=AUDIO") != 3 || !strings.Contains(ms, "video.m3u8") {
		t.Fatalf("not a multivariant playlist:\n%s", ms)
	}
	if !strings.Contains(ms, `NAME="Русский · Первый перевод · 1.0"`) || !strings.Contains(ms, `NAME="Английский · Second 'dub' · 1.0"`) ||
		!strings.Contains(ms, `LANGUAGE="rus"`) || !strings.Contains(ms, `NAME="Украинский · AC3 1.0"`) {
		t.Fatalf("track names are wrong:\n%s", ms)
	}
	// the track asked for in the URL is the default one
	lines := strings.Split(ms, "\n")
	if !strings.Contains(lines[2], "audio/0.m3u8") || !strings.Contains(lines[2], "DEFAULT=NO") ||
		!strings.Contains(lines[3], "DEFAULT=YES") {
		t.Fatalf("default track is wrong:\n%s", ms)
	}

	// video rendition carries no audio
	_, vpl := get(t, base+"video.m3u8")
	if !bytes.Contains(vpl, []byte("seg/00000.ts")) || !bytes.Contains(vpl, []byte("#EXT-X-ENDLIST")) {
		t.Fatalf("video playlist:\n%s", vpl)
	}
	code, vseg := get(t, base+"seg/00001.ts")
	if code != 200 {
		t.Fatalf("video segment %d", code)
	}
	vf := filepath.Join(tmp, "v1.ts")
	_ = os.WriteFile(vf, vseg, 0o644)
	if info := probeFile(t, ffmpeg, vf); info.video != "h264" || len(info.audios) != 0 {
		t.Fatalf("video segment holds %v / %v", info.video, info.audios)
	}

	// audio playlists and segments: each track has its own tone
	_, apl := get(t, base+"audio/2.m3u8")
	if !bytes.Contains(apl, []byte("\n2/00000.ts")) || !bytes.Contains(apl, []byte("#EXT-X-ENDLIST")) {
		t.Fatalf("audio playlist:\n%s", apl)
	}
	// the first segments are shorter: 0-2 s, 2-6 s, then 6 s each
	segStart := func(i int) float64 {
		if i < 2 {
			return float64(i) * 2
		}
		return float64(i-1) * 6
	}
	check := func(track, i int, wantHz float64) {
		t.Helper()
		code, seg := get(t, fmt.Sprintf("%saudio/%d/%05d.ts", base, track, i))
		if code != 200 || len(seg) == 0 {
			t.Fatalf("audio %d seg %d: status %d len %d", track, i, code, len(seg))
		}
		f := filepath.Join(tmp, fmt.Sprintf("a%d_%d.ts", track, i))
		_ = os.WriteFile(f, seg, 0o644)
		info := probeFile(t, ffmpeg, f)
		if info.video != "" || len(info.audios) != 1 || info.audios[0] != "aac" {
			t.Fatalf("audio %d seg %d codecs: %v %v", track, i, info.video, info.audios)
		}
		if hz := toneOf(t, ffmpeg, f); hz < wantHz*0.95 || hz > wantHz*1.05 {
			t.Fatalf("audio %d seg %d: tone %.0f Hz, want %.0f", track, i, hz, wantHz)
		}
		if st := startOf(t, ffmpeg, f); st < segStart(i)-0.3 || st > segStart(i)+0.3 {
			t.Fatalf("audio %d seg %d starts at %.2f, want %.2f", track, i, st, segStart(i))
		}
		t.Logf("audio track %d, segment %d ok", track, i)
	}
	freq := []float64{440, 880, 1320}
	check(1, 0, freq[1])
	check(1, 1, freq[1])
	check(2, 8, freq[2]) // switch to another track in another place
	check(2, 9, freq[2])
	check(0, 3, freq[0]) // and back, behind the current position
	check(1, 17, freq[1])
	check(1, 19, freq[1])

	// the video keeps working after all the switching
	if code, _ := get(t, base+"seg/00005.ts"); code != 200 {
		t.Fatalf("video segment after switching: %d", code)
	}
	if code, _ := get(t, base+"audio/7/00000.ts"); code != 404 {
		t.Fatalf("unknown audio track = %d, want 404", code)
	}
}

func TestVideoModeAuto(t *testing.T) {
	cases := []struct {
		line, want string
	}{
		{"Stream #0:0: Video: h264 (High), yuv420p(tv, bt709, progressive), 1920x1080 [SAR 1:1 DAR 16:9], 23.98 fps, 23.98 tbr, 1k tbn", "copy"},
		{"Stream #0:0: Video: h264 (High 10), yuv420p10le(tv, progressive), 1920x1080 [SAR 1:1 DAR 16:9], 23.98 fps", "h264"},
		{"Stream #0:0: Video: h264 (High 4:4:4 Predictive), yuv444p(progressive), 1280x720, 25 fps", "h264"},
		{"Stream #0:0: Video: hevc (Main 10), yuv420p10le(tv), 3840x2160, 24 fps", "copy"},
		{"Stream #0:0: Video: hevc (Rext), yuv444p12le(tv), 1920x1080, 24 fps", "h264"},
		{"Stream #0:0: Video: vp9 (Profile 0), yuv420p(tv), 1920x1080, 24 fps", "h264"},
		{"Stream #0:0: Video: av1 (Main), yuv420p(tv), 1920x1080, 24 fps", "h264"},
		{"Stream #0:0: Video: mpeg4 (Advanced Simple Profile) (XVID / 0x44495658), yuv420p, 688x384 [SAR 1:1 DAR 43:24], 23.98 fps", "h264"},
	}
	for _, c := range cases {
		info := parseProbe(c.line)
		if got := autoVideoMode(info); got != c.want {
			t.Errorf("%q: got %s, want %s (%+v)", c.line, got, c.want, info)
		}
	}
	info := parseProbe("Stream #0:0: Video: h264 (High 10), yuv420p10le(tv, progressive), 1920x1080 [SAR 1:1 DAR 16:9], 23.98 fps")
	if info.width != 1920 || info.height != 1080 || info.fps != 23.98 || info.pixFmt != "yuv420p10le" || info.videoProf != "High 10" {
		t.Errorf("probe fields: %+v", info)
	}
}

func TestSubtitlesRenditions(t *testing.T) {
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	// two text subtitle tracks: a cue every 10 s, 2 s long
	mk := func(name, word string) string {
		var b strings.Builder
		for i := 0; i < 24; i++ {
			s, e := i*10+1, i*10+3
			fmt.Fprintf(&b, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,000\n%s %d\n\n", i+1, s/60, s%60, e/60, e%60, word, i)
		}
		f := filepath.Join(tmp, name)
		if err := os.WriteFile(f, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	s1, s2 := mk("a.srt", "Hello"), mk("b.srt", "Privet")
	sample := filepath.Join(tmp, "subs.mkv")
	if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=250:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=250:sample_rate=48000",
		"-i", s1, "-i", s2,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-c:s", "srt",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=rus", "-metadata:s:s:1", "title=Полные",
		sample).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v\n%s", err, b)
	}
	srv, m := fakeServer(t, sample)
	mux := srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /gst/{hash}/video.m3u8", func(w http.ResponseWriter, r *http.Request) {
		m.Video(w, r, r.PathValue("hash"))
	})
	mux.HandleFunc("GET /gst/{hash}/subs/{name...}", func(w http.ResponseWriter, r *http.Request) {
		m.Sub(w, r, r.PathValue("hash"), r.PathValue("name"))
	})
	base := srv.URL + "/gst/" + testHash + "/"

	code, master := get(t, base+"master.m3u8?index=1&audio=0")
	if code != 200 {
		t.Fatalf("master %d: %s", code, master)
	}
	ms := string(master)
	if strings.Count(ms, "TYPE=SUBTITLES") != 2 || !strings.Contains(ms, `SUBTITLES="subs"`) ||
		!strings.Contains(ms, `NAME="Русский · Полные"`) || !strings.Contains(ms, `NAME="Английский"`) || strings.Contains(ms, "TYPE=AUDIO") {
		t.Fatalf("unexpected master:\n%s", ms)
	}
	code, vid := get(t, base+"video.m3u8")
	if code != 200 || !bytes.Contains(vid, []byte("seg/")) {
		t.Fatalf("video playlist %d", code)
	}
	code, pl := get(t, base+"subs/1.m3u8")
	if code != 200 || strings.Count(string(pl), "#EXTINF") != 3 || !strings.Contains(string(pl), "ENDLIST") {
		t.Fatalf("subs playlist %d:\n%s", code, pl)
	}
	if !strings.Contains(string(pl), "\n1/0.vtt\n") || !strings.Contains(string(pl), "\n1/2.vtt\n") {
		t.Fatalf("segment names must carry the track number:\n%s", pl)
	}
	for _, c := range []struct {
		win  int
		want string
	}{{0, "Privet 0"}, {1, "Privet 12"}, {2, "Privet 24"}} {
		code, vtt := get(t, fmt.Sprintf("%ssubs/1/%d.vtt", base, c.win))
		if code != 200 || !strings.HasPrefix(string(vtt), "WEBVTT") {
			t.Fatalf("window %d: %d %q", c.win, code, vtt)
		}
		if c.win < 2 && !strings.Contains(string(vtt), c.want) {
			t.Fatalf("window %d lacks %q:\n%s", c.win, c.want, vtt)
		}
		t.Logf("window %d:\n%s", c.win, tailOf(string(vtt), 200))
	}
	// cue 12 is at 121 s: its time must be absolute, not relative to the window
	_, w1 := get(t, base+"subs/1/1.vtt")
	if !strings.Contains(string(w1), "00:02:01.00") {
		t.Fatalf("window 1 times are not absolute:\n%s", w1)
	}
	if code, _ := get(t, base+"subs/5.m3u8"); code != 404 {
		t.Errorf("bad track = %d", code)
	}
}

// the MP4 keyframe index must agree with what ffprobe sees in the packets
func TestMp4Index(t *testing.T) {
	ffmpeg := ffmpegOrSkip(t)
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe")
	}
	for _, fast := range []bool{false, true} {
		for _, bf := range []string{"0", "2"} {
			tmp := t.TempDir()
			f := filepath.Join(tmp, "a.mp4")
			args := []string{"-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "testsrc=duration=100:size=320x240:rate=24",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=100",
				"-c:v", "libx264", "-g", "60", "-keyint_min", "48", "-bf", bf, "-pix_fmt", "yuv420p", "-c:a", "aac"}
			if fast {
				args = append(args, "-movflags", "+faststart")
			}
			if b, err := exec.Command(ffmpeg, append(args, f)...).CombinedOutput(); err != nil {
				t.Fatalf("sample: %v\n%s", err, b)
			}
			out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts_time,flags",
				"-of", "csv=p=0", f).Output()
			if err != nil {
				t.Fatal(err)
			}
			var want []float64
			for _, line := range strings.Split(string(out), "\n") {
				p := strings.Split(strings.TrimSpace(line), ",")
				if len(p) == 2 && strings.HasPrefix(p[1], "K") {
					var v float64
					fmt.Sscan(p[0], &v)
					want = append(want, v)
				}
			}
			sort.Float64s(want)
			srv := httptest.NewServer(http.FileServer(http.Dir(tmp)))
			idx, err := fetchIndex(context.Background(), srv.URL+"/a.mp4")
			srv.Close()
			if err != nil {
				t.Fatalf("faststart=%v bf=%s: %v", fast, bf, err)
			}
			if len(idx.keyframes) != len(want) {
				t.Fatalf("faststart=%v bf=%s: %d keyframes, ffprobe sees %d (%v vs %v)", fast, bf, len(idx.keyframes), len(want), idx.keyframes, want)
			}
			for i := range want {
				if d := idx.keyframes[i] - want[i]; d > 0.02 || d < -0.02 {
					t.Errorf("faststart=%v bf=%s: keyframe %d at %.3f, ffprobe %.3f", fast, bf, i, idx.keyframes[i], want[i])
				}
			}
			if idx.duration < 99 || idx.duration > 101 {
				t.Errorf("duration %.2f", idx.duration)
			}
			t.Logf("faststart=%v bf=%s: %d keyframes OK", fast, bf, len(want))
		}
	}
}

func TestSeekableMP4(t *testing.T) {
	seekCase(t, "mp4", []string{"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "2", "-pix_fmt", "yuv420p"})
}

func TestSeekableMP4Faststart(t *testing.T) {
	seekCase(t, "mp4", []string{"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-movflags", "+faststart"})
}

// A video that is re-encoded slower than it plays is scaled down step by step.
func TestScalesDownWhenTooSlow(t *testing.T) {
	ffmpeg := ffmpegOrSkip(t)
	t.Setenv("FFHLS_X264_PRESET", "medium")
	tmp := t.TempDir()
	sample := filepath.Join(tmp, "hd.avi")
	if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=120:size=1920x1080:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=120:sample_rate=48000",
		"-c:v", "mpeg4", "-q:v", "3", "-g", "50", "-c:a", "ac3", sample).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v\n%s", err, b)
	}
	srv, m := fakeServer(t, sample)
	m.cfg.AdaptAfter = 3 * time.Second
	base := srv.URL + "/gst/" + testHash + "/"
	code, pl := get(t, base+"master.m3u8?index=1&audio=0")
	if code != 200 {
		t.Fatalf("master %d: %s", code, pl)
	}
	if s := m.lookup(testHash); s == nil || s.vheight != 720 {
		t.Fatalf("a 1080p source must start at 720p, got %+v", s)
	}
	heightOf := func(i int) int {
		code, seg := get(t, fmt.Sprintf("%sseg/%05d.ts", base, i))
		if code != 200 {
			t.Fatalf("segment %d: %d", i, code)
		}
		f := filepath.Join(tmp, fmt.Sprintf("h%d.ts", i))
		_ = os.WriteFile(f, seg, 0o644)
		return probeFile(t, ffmpeg, f).height
	}
	if h := heightOf(0); h != 720 {
		t.Fatalf("first segment is %dp, want 720p", h)
	}
	// ask for segments as fast as they appear, like a player that has run dry
	deadline := time.Now().Add(150 * time.Second)
	for i := 1; time.Now().Before(deadline); i++ {
		heightOf(i)
		if s := m.lookup(testHash); s != nil {
			s.jobMu.Lock()
			h := s.vheight
			s.jobMu.Unlock()
			if h < 720 {
				t.Logf("scaled down to %dp after segment %d", h, i)
				if got := heightOf(i + 1); got > h {
					t.Fatalf("segment after the switch is %dp, want at most %dp", got, h)
				}
				return
			}
		}
	}
	t.Fatal("never scaled down")
}

func TestTrackLabels(t *testing.T) {
	cases := []struct {
		meta audioMeta
		want string
	}{
		{audioMeta{lang: "rus", codec: "ac3", layout: "stereo"}, "Русский · AC3 2.0"},
		{audioMeta{lang: "ukr", codec: "ac3", layout: "stereo", title: "AC3 2.0 @ 192 kbps 1+1"}, "Украинский · AC3 2.0"},
		{audioMeta{lang: "eng", codec: "ac3", layout: "5.1(side)", title: "AC3 5.1 @ 640 kbps"}, "Английский · AC3 5.1"},
		{audioMeta{lang: "rus", codec: "eac3", layout: "5.1(side)", title: "DUB (iTunes)"}, "Русский · DUB (iTunes) · 5.1"},
		{audioMeta{lang: "eng", codec: "aac", layout: "stereo", title: "Forced"}, "Английский · Forced · 2.0"},
		{audioMeta{lang: "rus", codec: "dts", layout: "5.1(side)", title: "Дубляж 5.1"}, "Русский · Дубляж 5.1"},
		{audioMeta{codec: "aac", layout: "stereo"}, "AAC 2.0"},
		{audioMeta{}, "Audio 3"},
	}
	for _, c := range cases {
		if got := audioLabel(c.meta, 2); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.meta, got, c.want)
		}
	}
	// players tell tracks apart by name: equal names get a number
	s := &session{plan: &vodPlan{}, info: mediaInfo{audios: []string{"ac3", "ac3"},
		audioMeta: []audioMeta{{lang: "rus", codec: "ac3", layout: "stereo"}, {lang: "rus", codec: "ac3", layout: "stereo"}}}}
	ms := string(s.multivariant())
	if !strings.Contains(ms, `NAME="Русский · AC3 2.0"`) || !strings.Contains(ms, `NAME="Русский · AC3 2.0 (2)"`) {
		t.Errorf("equal names are not told apart:\n%s", ms)
	}
}

func TestDvdParts(t *testing.T) {
	files := []FileInfo{
		{ID: 1, Path: "Disc/VIDEO_TS/VIDEO_TS.VOB"},
		{ID: 2, Path: "Disc/VIDEO_TS/VTS_01_0.VOB"},
		{ID: 5, Path: "Disc/VIDEO_TS/VTS_01_3.VOB"},
		{ID: 3, Path: "Disc/VIDEO_TS/VTS_01_1.VOB"},
		{ID: 4, Path: "Disc/VIDEO_TS/VTS_01_2.VOB"},
		{ID: 6, Path: "Disc/VIDEO_TS/VTS_02_1.VOB"},
		{ID: 7, Path: "Other/VIDEO_TS/vts_01_1.vob"},
		{ID: 8, Path: "film.mkv"},
		{ID: 9, Path: "Disc/VIDEO_TS/VTS_01_10.VOB"},
	}
	ids := func(p []FileInfo) []int {
		var r []int
		for _, f := range p {
			r = append(r, f.ID)
		}
		return r
	}
	for _, id := range []int{3, 4, 5, 9} {
		// any part gives the whole title set in playing order (10 comes after 3, not after 1)
		if got := ids(dvdParts(files, id)); fmt.Sprint(got) != "[3 4 5 9]" {
			t.Errorf("parts for %d: %v", id, got)
		}
	}
	if got := ids(dvdParts(files, 7)); fmt.Sprint(got) != "[7]" {
		t.Errorf("same name in another folder: %v", got)
	}
	for _, id := range []int{1, 2, 8, 99} {
		if got := dvdParts(files, id); got != nil {
			t.Errorf("file %d is not a DVD part, got %v", id, got)
		}
	}
	if got := ids(dvdParts([]FileInfo{{ID: 1, Path: `D\VIDEO_TS\VTS_01_1.VOB`}, {ID: 2, Path: `D\VIDEO_TS\VTS_01_2.VOB`}}, 2)); fmt.Sprint(got) != "[1 2]" {
		t.Errorf("backslash paths: %v", got)
	}
}

// A DVD film is cut into 1 GB VOB files; any of them plays the whole film.
func TestDvdJoinsParts(t *testing.T) {
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	whole := filepath.Join(tmp, "all.vob")
	if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=720x576:rate=25,format=yuv420p",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000",
		"-t", "100", "-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "mpeg2video", "-b:v", "3000k", "-maxrate", "6000k", "-bufsize", "1835k",
		"-flags", "+ildct+ilme", "-top", "1", "-aspect", "16:9", "-g", "12",
		"-c:a", "ac3", "-b:a", "192k", "-ac", "2", "-f", "dvd", whole).CombinedOutput(); err != nil {
		t.Fatalf("sample: %v\n%s", err, b)
	}
	if !probeFile(t, ffmpeg, whole).interlaced {
		t.Fatal("the test film must be interlaced")
	}
	data, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	// cut at sector (2048 byte) boundaries like a DVD does at VOBU boundaries
	n := len(data) / 2048
	cuts := []int{0, n / 3 * 2048, 2 * n / 3 * 2048, len(data)}
	paths := map[int]string{}
	var files []FileInfo
	add := func(id int, name string, b []byte) {
		p := filepath.Join(tmp, fmt.Sprintf("f%d.vob", id))
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		paths[id] = p
		files = append(files, FileInfo{ID: id, Path: name, Size: int64(len(b))})
	}
	add(1, "Disc/VIDEO_TS/VIDEO_TS.VOB", []byte("menu"))
	add(2, "Disc/VIDEO_TS/VTS_01_0.VOB", []byte("menu"))
	for i := 0; i < 3; i++ {
		add(3+i, fmt.Sprintf("Disc/VIDEO_TS/VTS_01_%d.VOB", i+1), data[cuts[i]:cuts[i+1]])
	}
	add(6, "Disc/VIDEO_TS/VTS_02_1.VOB", []byte("another title set"))

	mux := http.NewServeMux()
	var mu sync.Mutex
	opened := map[int]int{}
	mux.HandleFunc("/stream/", func(w http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscan(r.URL.Query().Get("index"), &id)
		p, ok := paths[id]
		if !ok || r.URL.Query().Get("link") != testHash {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		opened[id]++
		mu.Unlock()
		http.ServeFile(w, r, p)
	})
	srv := httptest.NewServer(mux)
	m := New(Config{
		FFmpeg:         os.Getenv("FFHLS_TEST_FFMPEG"),
		BaseURL:        func() string { return srv.URL },
		Dir:            filepath.Join(tmp, "hls"),
		SegmentSeconds: 4,
		StartTimeout:   60 * time.Second,
		Files:          func(string) []FileInfo { return files },
	})
	mux.HandleFunc("GET /gst/{hash}/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		m.Master(w, r, r.PathValue("hash"))
	})
	mux.HandleFunc("GET /gst/{hash}/video.m3u8", func(w http.ResponseWriter, r *http.Request) {
		m.Video(w, r, r.PathValue("hash"))
	})
	mux.HandleFunc("GET /gst/{hash}/audio/{name...}", func(w http.ResponseWriter, r *http.Request) {
		m.Audio(w, r, r.PathValue("hash"), r.PathValue("name"))
	})
	mux.HandleFunc("GET /gst/{hash}/seg/{name...}", func(w http.ResponseWriter, r *http.Request) {
		m.File(w, r, r.PathValue("hash"), "seg/"+r.PathValue("name"))
	})
	t.Cleanup(func() { m.Stop(); srv.Close() })
	base := srv.URL + "/gst/" + testHash + "/"

	// the middle part is chosen, the film still starts from the beginning
	code, ms := get(t, base+"master.m3u8?index=4&audio=0")
	if code != 200 || strings.Count(string(ms), "#EXT-X-MEDIA:TYPE=AUDIO") != 2 {
		t.Fatalf("master %d (two DVD audio tracks expected):\n%s", code, ms)
	}
	code, pl := get(t, base+"video.m3u8")
	if code != 200 || !bytes.Contains(pl, []byte("#EXT-X-ENDLIST")) {
		t.Fatalf("video playlist %d:\n%s", code, pl)
	}
	var names []string
	var starts []float64
	total := 0.0
	for _, line := range strings.Split(string(pl), "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			var d float64
			fmt.Sscan(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), &d)
			starts = append(starts, total)
			total += d
		} else if strings.HasPrefix(line, "seg/") {
			names = append(names, line)
		}
	}
	if total < 97 || total > 103 {
		t.Fatalf("playlist covers %.1fs, want the whole 100 s film (not one part):\n%s", total, pl)
	}
	if s := m.lookup(testHash); s == nil || s.index != 3 || !strings.HasPrefix(s.input, "concat:") || strings.Count(s.input, "|") != 2 {
		t.Fatalf("session = %+v", s)
	}

	check := func(i int) {
		t.Helper()
		code, seg := get(t, base+names[i])
		if code != 200 || len(seg) == 0 {
			t.Fatalf("segment %d: status %d len %d", i, code, len(seg))
		}
		f := filepath.Join(tmp, fmt.Sprintf("d%d.ts", i))
		_ = os.WriteFile(f, seg, 0o644)
		info := probeFile(t, ffmpeg, f)
		if info.video != "h264" {
			t.Fatalf("segment %d video codec %q", i, info.video)
		}
		if info.interlaced {
			t.Errorf("segment %d is still interlaced", i)
		}
		if info.height != 576 {
			t.Errorf("segment %d height %d, want 576", i, info.height)
		}
		st := startOf(t, ffmpeg, f)
		if st < starts[i]-0.7 || st > starts[i]+0.7 {
			t.Fatalf("segment %d starts at %.2f, playlist says %.2f", i, st, starts[i])
		}
		t.Logf("segment %d ok: start %.2f (plan %.2f)", i, st, starts[i])
	}
	nseg := len(names)
	check(0)
	check(1)
	check(nseg/3 + 1) // inside the second part
	check(nseg - 4)   // inside the third part
	check(nseg - 1)
	check(2) // back to the start

	// audio tracks come from the joined stream too: track 0 is 440 Hz, track 1 is 880 Hz
	for tr, want := range []float64{440, 880} {
		_, apl := get(t, fmt.Sprintf("%saudio/%d.m3u8", base, tr))
		var anames []string
		for _, line := range strings.Split(string(apl), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				anames = append(anames, line)
			}
		}
		if len(anames) < nseg-2 {
			t.Fatalf("audio %d playlist has %d segments, video %d:\n%s", tr, len(anames), nseg, apl)
		}
		for _, i := range []int{1, nseg / 2, nseg - 3} { // second, middle and last part
			code, seg := get(t, base+"audio/"+anames[i])
			if code != 200 || len(seg) == 0 {
				t.Fatalf("audio %d segment %d: %d", tr, i, code)
			}
			f := filepath.Join(tmp, fmt.Sprintf("a%d_%d.ts", tr, i))
			_ = os.WriteFile(f, seg, 0o644)
			if got := toneOf(t, ffmpeg, f); got < want*0.9 || got > want*1.1 {
				t.Errorf("audio %d segment %d tone %.0f Hz, want %.0f", tr, i, got, want)
			}
		}
	}

	// another part of the same film is the same session
	before := m.starts
	if code, _ := get(t, base+"master.m3u8?index=5&audio=0"); code != 200 {
		t.Fatalf("second master %d", code)
	}
	if m.starts != before {
		t.Errorf("a part of the same film restarted the session")
	}
	// the menu and other title sets are not joined
	mu.Lock()
	t.Logf("requests per file: %v", opened)
	if opened[2] != 0 || opened[6] != 0 || opened[1] != 0 {
		t.Errorf("menu/other title set was opened: %v", opened)
	}
	mu.Unlock()
}

func TestParseFFmpegMajor(t *testing.T) {
	cases := map[string]int{
		"ffmpeg version 4.4.1-static https://johnvansickle.com/ffmpeg/  Copyright (c) 2000-2021": 4,
		"ffmpeg version 6.1.1-3ubuntu5 Copyright (c) 2000-2023 the FFmpeg developers":            6,
		"ffmpeg version n7.1-30-gabc-20241120 Copyright":                                         7,
		"ffmpeg version N-118000-gdeadbeef-20241120 Copyright":                                   0, // git build: newer than any release
		"ffmpeg version 7.0.2-essentials_build-www.gyan.dev Copyright":                           7,
		"": 0,
	}
	for in, want := range cases {
		if got := parseFFmpegMajor(in); got != want {
			t.Errorf("%q: got %d, want %d", in, got, want)
		}
	}
}
