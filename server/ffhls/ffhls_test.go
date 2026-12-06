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
	if !strings.Contains(ms, `NAME="Первый перевод"`) || !strings.Contains(ms, `NAME="Second 'dub'"`) ||
		!strings.Contains(ms, `LANGUAGE="rus"`) || !strings.Contains(ms, `NAME="UKR ac3 mono"`) {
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
	segStart := func(i int) float64 { return float64(i) * 6 }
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
