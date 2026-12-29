package ffhls

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	devA = "192.168.0.11"
	devB = "192.168.0.12"
	devC = "192.168.0.13"
	devD = "192.168.0.14"
)

// episodes is a torrent with several files: file 2 sounds at 880 Hz, all others at 440 Hz.
type episodes struct {
	t      *testing.T
	m      *Manager
	ffmpeg string
}

func newEpisodes(t *testing.T) *episodes {
	t.Helper()
	ffmpeg := ffmpegOrSkip(t)
	tmp := t.TempDir()
	sample := func(name string, hz int) string {
		out := filepath.Join(tmp, name)
		if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc=duration=60:size=320x240:rate=25",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=60:sample_rate=48000", hz),
			"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
			"-c:a", "ac3", "-b:a", "192k", out).CombinedOutput(); err != nil {
			t.Fatalf("sample: %v\n%s", err, b)
		}
		return out
	}
	low, high := sample("low.mkv", 440), sample("high.mkv", 880)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("index") == "2" {
			http.ServeFile(w, r, high)
			return
		}
		http.ServeFile(w, r, low)
	}))
	m := New(Config{
		FFmpeg:       os.Getenv("FFHLS_TEST_FFMPEG"),
		BaseURL:      func() string { return srv.URL },
		Dir:          filepath.Join(tmp, "hls"),
		StartTimeout: 60 * time.Second,
	})
	t.Cleanup(func() { m.Stop(); srv.Close() })
	return &episodes{t: t, m: m, ffmpeg: ffmpeg}
}

func (e *episodes) get(device, name string) (int, []byte) {
	req := httptest.NewRequest("GET", "/gst/"+testHash+"/"+name, nil)
	req.RemoteAddr = device + ":50000"
	rec := httptest.NewRecorder()
	path, _, _ := strings.Cut(name, "?")
	e.m.Serve(rec, req, testHash, path)
	return rec.Code, rec.Body.Bytes()
}

// open asks for the master playlist, like a player that starts file index.
func (e *episodes) open(device string, index int) string {
	e.t.Helper()
	code, pl := e.get(device, fmt.Sprintf("master.m3u8?index=%d&audio=0", index))
	if code != 200 {
		e.t.Fatalf("%s opens file %d: %d %s", device, index, code, pl)
	}
	return string(pl)
}

func (e *episodes) segment(device string, index, i int) int {
	code, _ := e.get(device, fmt.Sprintf("f%d/seg/%05d.ts", index, i))
	return code
}

func (e *episodes) leave(device string) {
	e.t.Helper()
	req := httptest.NewRequest("GET", "/gst/remove?hash="+testHash, nil)
	req.RemoteAddr = device + ":50001"
	rec := httptest.NewRecorder()
	e.m.RemoveHandler(rec, req)
	if rec.Code != 200 {
		e.t.Fatalf("remove by %s: %d", device, rec.Code)
	}
}

func (e *episodes) toneOfSegment(device string, index, i int) float64 {
	e.t.Helper()
	code, seg := e.get(device, fmt.Sprintf("f%d/seg/%05d.ts", index, i))
	if code != 200 {
		e.t.Fatalf("%s: segment %d of file %d: %d", device, i, index, code)
	}
	f := filepath.Join(e.t.TempDir(), "seg.ts")
	if err := os.WriteFile(f, seg, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return toneOf(e.t, e.ffmpeg, f)
}

func TestTwoDevicesWatchDifferentFiles(t *testing.T) {
	e := newEpisodes(t)
	if pl := e.open(devA, 1); !strings.Contains(pl, "f1/seg/00000.ts") {
		t.Fatalf("the playlist of file 1 must name the file in its addresses:\n%s", pl)
	}
	if pl := e.open(devB, 2); !strings.Contains(pl, "f2/seg/00000.ts") {
		t.Fatalf("the playlist of file 2 must name the file in its addresses:\n%s", pl)
	}
	for _, c := range []struct {
		device   string
		index, i int
		hz       float64
	}{{devA, 1, 1, 440}, {devB, 2, 1, 880}, {devA, 1, 2, 440}, {devB, 2, 3, 880}} {
		if hz := e.toneOfSegment(c.device, c.index, c.i); hz < c.hz*0.95 || hz > c.hz*1.05 {
			t.Errorf("%s gets %.0f Hz from file %d, want %.0f", c.device, hz, c.index, c.hz)
		}
	}
	if e.m.starts != 2 {
		t.Errorf("%d sessions were started, want 2", e.m.starts)
	}
}

func TestLeavingKeepsOtherDevicesPlaying(t *testing.T) {
	e := newEpisodes(t)
	e.open(devA, 1)
	e.open(devB, 2)

	e.leave(devC) // only looked at the file list
	if a, b := e.segment(devA, 1, 0), e.segment(devB, 2, 0); a != 200 || b != 200 {
		t.Fatalf("after a bystander left: A=%d B=%d, want both 200", a, b)
	}
	e.leave(devA)
	if a, b := e.segment(devC, 1, 0), e.segment(devB, 2, 1); a != 404 || b != 200 {
		t.Fatalf("after A left: file 1=%d (want 404), B=%d (want 200)", a, b)
	}
	e.leave(devB)
	if b := e.segment(devC, 2, 0); b != 404 {
		t.Fatalf("after B left: file 2=%d, want 404", b)
	}
}

func TestSameFileIsShared(t *testing.T) {
	e := newEpisodes(t)
	e.open(devA, 1)
	e.open(devB, 1)
	if e.m.starts != 1 {
		t.Errorf("%d sessions were started for one file, want 1", e.m.starts)
	}
	e.leave(devA)
	if b := e.segment(devB, 1, 0); b != 200 {
		t.Fatalf("B lost the film when A left: %d", b)
	}
	e.leave(devB)
	if b := e.segment(devC, 1, 0); b != 404 {
		t.Fatalf("nobody watches, the session should be gone: %d", b)
	}
}

func TestOpeningAnotherFileReleasesThePrevious(t *testing.T) {
	e := newEpisodes(t)
	e.open(devA, 1)
	e.open(devA, 2) // next episode on the same device
	if code := e.segment(devC, 1, 0); code != 404 {
		t.Fatalf("file 1 has no viewer any more, segment = %d", code)
	}

	e.open(devB, 1)
	e.open(devC, 1)
	e.open(devC, 3) // C moves on, B stays
	if code := e.segment(devB, 1, 0); code != 200 {
		t.Fatalf("B lost file 1 when C switched files: %d", code)
	}
}

func TestFourthViewingClosesTheLongestIdle(t *testing.T) {
	e := newEpisodes(t)
	step := func() { time.Sleep(30 * time.Millisecond) }
	e.open(devA, 1)
	step()
	e.open(devB, 2)
	step()
	e.open(devC, 3)
	step()
	e.segment(devA, 1, 0) // A is active again, B is now the longest idle
	step()
	e.open(devD, 4)
	got := []int{e.segment(devA, 1, 0), e.segment(devB, 2, 0), e.segment(devC, 3, 0), e.segment(devD, 4, 0)}
	want := []int{200, 404, 200, 200}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segments of files 1-4: %v, want %v", got, want)
		}
	}
}
