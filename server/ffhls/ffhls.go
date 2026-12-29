// Package ffhls is a small ffmpeg-based replacement for the optional GStreamer
// ("gst") transcoder. It speaks the subset of the /gst/... HTTP protocol that
// Lampa uses:
//
//	GET /gst/echo                              - availability check
//	GET /gst/status                            - diagnostics (sessions, ffmpeg state)
//	GET /gst/remove?hash=                      - stop a session
//	GET /gst/{hash}/master.m3u8?index=&audio=  - start a session, get the playlist
//	GET /gst/{hash}/video.m3u8                 - video rendition (several audio tracks / subtitles)
//	GET /gst/{hash}/audio/{n}.m3u8             - playlist of audio track n
//	GET /gst/{hash}/audio/{n}/{i}.ts           - segment i of audio track n
//	GET /gst/{hash}/subs/{n}.m3u8              - subtitle track n (WebVTT pieces subs/{n}/{w}.vtt)
//	GET /gst/{hash}/seg/{i}.ts                 - video segment i
//
// ffmpeg reads the torrent file from TorrServer's own /stream endpoint. Video that
// a browser can play is copied, other video is re-encoded to H.264, audio becomes AAC.
//
// Two modes exist. When a keyframe index is available (Matroska Cues, MP4 sample tables) or the video is
// re-encoded anyway, the whole movie is announced as a complete VOD playlist and
// segments are cut on demand, so the player can seek anywhere and switch audio tracks
// (vod.go). Otherwise one ffmpeg writes a growing live-style playlist (no forward seeking).
//
// The package only uses the standard library so it can be tested on its own.
package ffhls

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config describes how the manager finds its inputs and where it writes output.
type Config struct {
	// BaseURL returns the base URL TorrServer can reach itself on,
	// e.g. "http://127.0.0.1:8090". Required.
	BaseURL func() string
	// Dir is where HLS output is written. Empty means os.TempDir()/ffhls.
	Dir string
	// FFmpeg is an explicit path to the ffmpeg binary. Empty means: look in
	// PATH, then next to the running executable.
	FFmpeg string
	// VideoMode is "auto" (default), "copy" or "h264".
	VideoMode string
	// SegmentSeconds is the HLS segment length. Default 6.
	SegmentSeconds int
	// IdleTimeout stops sessions nobody has requested anything from. Default 60m
	// (a paused movie must still be there after a long break).
	IdleTimeout time.Duration
	// AdaptAfter is how long the player may starve for video that is being re-encoded
	// before the picture is scaled down. Default 15s.
	AdaptAfter time.Duration
	// StartTimeout is how long master.m3u8 waits for the first segment. Default 90s.
	StartTimeout time.Duration
	// MaxSessions is how many files can be transcoded at the same time. Default 3.
	MaxSessions int
	// ExtraDirs are searched for ffmpeg after PATH and the executable's folder;
	// the first writable one is also where a missing ffmpeg is downloaded to.
	ExtraDirs []string
	// DownloadURL is a zip with an ffmpeg binary, fetched when none is found.
	// Empty means a built-in static build for this CPU; "off" disables it.
	DownloadURL string
	// Files lists the files of a torrent (nil when unknown). It is used to join
	// the parts of a DVD (VTS_01_1.VOB, VTS_01_2.VOB ...) into one film.
	Files func(hash string) []FileInfo
}

// FileInfo is one file of a torrent.
type FileInfo struct {
	ID   int // the "index" TorrServer's /stream/file takes
	Path string
	Size int64
}

// Manager owns all transcoding sessions.
type Manager struct {
	cfg Config

	reqMu    sync.Mutex
	reqLog   []string
	starts   int
	ffVer    sync.Map // ffmpeg binary path -> major version
	dlMu     sync.Mutex
	dlState  string // "", "downloading", "failed: ..."
	startMu  sync.Mutex
	mu       sync.Mutex
	sessions map[sessionKey]*session
	seq      int // numbers the session folders, guarded by startMu
	stopJan  chan struct{}
}

type session struct {
	hash   string
	index  int
	audio  int
	dir    string
	cmd    *exec.Cmd
	cancel context.CancelFunc

	mu       sync.Mutex
	lastUsed time.Time
	started  time.Time
	done     bool
	err      error
	stderr   *tailBuffer
	viewers  map[string]bool // devices watching this file, guarded by mu

	// seekable (VOD) mode, see vod.go
	plan                 *vodPlan
	input                string
	info                 mediaInfo
	jobMu                sync.Mutex
	streams              map[string]*vstream
	closed               bool          // stop() was called; no new ffmpeg may be started
	subMu                sync.Mutex    // one subtitle extraction at a time
	probeTook, indexTook time.Duration // startup timings, for /gst/status
	vheight              int           // re-encoded picture height (0: as in the file); lowered when the device is too slow
}

// New creates a manager and starts its idle-session janitor.
func New(cfg Config) *Manager {
	if cfg.VideoMode == "" {
		cfg.VideoMode = envOr("FFHLS_VIDEO", "auto")
	}
	if cfg.SegmentSeconds <= 0 {
		cfg.SegmentSeconds = 6
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 60 * time.Minute
	}
	if cfg.AdaptAfter <= 0 {
		cfg.AdaptAfter = 15 * time.Second
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 90 * time.Second
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 3
	}
	if cfg.Dir == "" {
		cfg.Dir = envOr("FFHLS_DIR", filepath.Join(os.TempDir(), "ffhls"))
	}
	m := &Manager{cfg: cfg, sessions: map[sessionKey]*session{}, stopJan: make(chan struct{})}
	m.removeStaleDirs()
	go m.janitor()
	return m
}

// removeStaleDirs deletes session folders a previous run left behind (after a crash or
// a kill). Only folders named like a torrent hash are touched.
func (m *Manager) removeStaleDirs() {
	ents, err := os.ReadDir(m.cfg.Dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.IsDir() && validHash(e.Name()) {
			_ = os.RemoveAll(filepath.Join(m.cfg.Dir, e.Name()))
		}
	}
}

// Stop kills every running ffmpeg and removes their output.
func (m *Manager) Stop() {
	select {
	case <-m.stopJan:
	default:
		close(m.stopJan)
	}
	m.mu.Lock()
	all := m.sessions
	m.sessions = map[sessionKey]*session{}
	m.mu.Unlock()
	for _, s := range all {
		s.stop()
	}
}

// Remove stops every session of a torrent. It reports whether one existed.
func (m *Manager) Remove(hash string) bool {
	var found []*session
	m.mu.Lock()
	for k, s := range m.sessions {
		if k.hash == hash {
			delete(m.sessions, k)
			found = append(found, s)
		}
	}
	m.mu.Unlock()
	for _, s := range found {
		s.stop()
	}
	return len(found) > 0
}

func (m *Manager) logReq(r *http.Request) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	line := time.Now().Format("15:04:05") + " " + r.Method + " " + r.URL.Path
	if q := r.URL.Query(); q.Get("index") != "" || q.Get("audio") != "" {
		line += "?index=" + q.Get("index") + "&audio=" + q.Get("audio")
	}
	if rg := r.Header.Get("Range"); rg != "" {
		line += " " + rg
	}
	m.reqLog = append(m.reqLog, line)
	if len(m.reqLog) > 60 {
		m.reqLog = m.reqLog[len(m.reqLog)-60:]
	}
}

func (m *Manager) janitor() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-m.stopJan:
			return
		case <-t.C:
			var stale []*session
			m.mu.Lock()
			for _, s := range m.sessions {
				s.mu.Lock()
				idle := time.Since(s.lastUsed)
				s.mu.Unlock()
				if idle > m.cfg.IdleTimeout {
					stale = append(stale, s)
				}
			}
			m.mu.Unlock()
			for _, s := range stale {
				log.Printf("ffhls: stopping idle session %s index=%d", s.hash, s.index)
				m.drop(s)
			}
		}
	}
}

func (s *session) touch() {
	s.mu.Lock()
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

func (s *session) stop() {
	s.cancel()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	s.jobMu.Lock()
	s.closed = true
	for _, st := range s.streams {
		if st.job != nil {
			if st.job.stopped {
				_ = resumeProc(st.job.cmd.Process)
			}
			st.job.cancel()
			if st.job.cmd.Process != nil {
				_ = st.job.cmd.Process.Kill()
			}
			st.job = nil
		}
	}
	s.jobMu.Unlock()
	_ = os.RemoveAll(s.dir)
}

func (s *session) finished() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done, s.err
}

// ---------------------------------------------------------------- ffmpeg lookup

// FindFFmpeg returns the ffmpeg binary path, or "" when it is not available.
func (m *Manager) FindFFmpeg() string {
	if m.cfg.FFmpeg != "" {
		if _, err := os.Stat(m.cfg.FFmpeg); err == nil {
			return m.cfg.FFmpeg
		}
		return ""
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	for _, dir := range m.searchDirs() {
		for _, name := range ffmpegNames() {
			p := filepath.Join(dir, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// ffmpegMajor returns the major version of an ffmpeg binary (0 when unknown or a git build,
// which is newer than any release); the answer is cached per binary.
func (m *Manager) ffmpegMajor(bin string) int {
	if v, ok := m.ffVer.Load(bin); ok {
		return v.(int)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, bin, "-hide_banner", "-version").CombinedOutput()
	major := parseFFmpegMajor(string(out))
	m.ffVer.Store(bin, major)
	return major
}

var ffVersionRe = regexp.MustCompile(`(?m)^ffmpeg version n?(\d+)\.\d+`)

// parseFFmpegMajor reads "ffmpeg version 4.4.1-static ..." or "ffmpeg version n6.1".
func parseFFmpegMajor(out string) int {
	if m := ffVersionRe.FindStringSubmatch(out); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// segmentTimesBase is what has to be added to the cut times given to ffmpeg's segment muxer
// when the job starts at ss seconds (-ss with -output_ts_offset). Since ffmpeg 6.0 the times
// are measured from the first packet; older versions compare them with the absolute output
// timestamps, which carry the offset.
func (m *Manager) segmentTimesBase(ss float64) float64 {
	if ss == 0 {
		return 0
	}
	if bin := m.FindFFmpeg(); bin != "" {
		if v := m.ffmpegMajor(bin); v > 0 && v < 6 {
			return ss
		}
	}
	return 0
}

func ffmpegNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"ffmpeg.exe"}
	}
	return []string{"ffmpeg"}
}

func (m *Manager) searchDirs() []string {
	var dirs []string
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	dirs = append(dirs, filepath.Dir(exe))
	return append(dirs, m.cfg.ExtraDirs...)
}

// defaultDownloadURL returns a static ffmpeg build for the running CPU.
func defaultDownloadURL() string {
	if v := os.Getenv("FFHLS_FFMPEG_URL"); v != "" {
		return v
	}
	if runtime.GOOS == "android" {
		// Static glibc builds are killed by Android's seccomp filter ("bad system call"),
		// so Android uses a bionic build produced by .github/workflows/ffmpeg_android.yml.
		if runtime.GOARCH == "arm64" {
			return "https://github.com/iddram/TorrServer/releases/download/ffmpeg-android/ffmpeg-arm64"
		}
		return ""
	}
	const base = "https://github.com/ffbinaries/ffbinaries-prebuilt/releases/download/v4.4.1/ffmpeg-4.4.1-"
	if runtime.GOOS == "windows" {
		if runtime.GOARCH == "amd64" {
			return base + "win-64.zip"
		}
		return "" // no static build for other Windows CPUs: put ffmpeg.exe next to the server
	}
	switch runtime.GOARCH {
	case "arm64":
		return base + "linux-arm-64.zip"
	case "arm":
		return base + "linux-armhf-32.zip"
	case "386":
		return base + "linux-32.zip"
	case "amd64":
		return base + "linux-64.zip"
	}
	return ""
}

// EnsureFFmpeg downloads ffmpeg in the background when it cannot be found.
func (m *Manager) EnsureFFmpeg() {
	if m.FindFFmpeg() != "" || m.cfg.DownloadURL == "off" {
		return
	}
	m.dlMu.Lock()
	if m.dlState == "downloading" {
		m.dlMu.Unlock()
		return
	}
	m.dlState = "downloading"
	m.dlMu.Unlock()
	go func() {
		err := m.download()
		m.dlMu.Lock()
		defer m.dlMu.Unlock()
		if err != nil {
			m.dlState = "failed: " + err.Error()
			log.Printf("ffhls: cannot download ffmpeg: %v", err)
			return
		}
		m.dlState = ""
		log.Printf("ffhls: ffmpeg downloaded and ready")
	}()
}

// ownsBinary reports whether bin sits in one of the folders ffmpeg is downloaded to.
func (m *Manager) ownsBinary(bin string) bool {
	for _, dir := range m.searchDirs() {
		if filepath.Dir(bin) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}

func (m *Manager) downloadState() string {
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	return m.dlState
}

func (m *Manager) download() error {
	link := m.cfg.DownloadURL
	if link == "" {
		link = defaultDownloadURL()
	}
	if link == "" {
		return errors.New("no ffmpeg build for this CPU")
	}
	log.Printf("ffhls: ffmpeg not found, downloading %s", link)
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(link)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download status %s", resp.Status)
	}
	tmp, err := os.CreateTemp("", "ffmpeg-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	head := make([]byte, 2)
	if f, err := os.Open(tmp.Name()); err == nil {
		_, _ = io.ReadFull(f, head)
		f.Close()
	}
	var lastErr error
	if string(head) != "PK" {
		// not a zip: the download is the ffmpeg binary itself
		for _, dir := range m.searchDirs() {
			f, err := os.Open(tmp.Name())
			if err != nil {
				return err
			}
			err = writeExec(f, filepath.Join(dir, ffmpegNames()[0]))
			f.Close()
			if err != nil {
				lastErr = err
				continue
			}
			return nil
		}
		if lastErr == nil {
			lastErr = errors.New("no folder to save ffmpeg to")
		}
		return lastErr
	}
	zr, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return err
	}
	defer zr.Close()
	var zf *zip.File
	for _, f := range zr.File {
		base := strings.ToLower(path.Base(f.Name))
		if base == "ffmpeg" || base == "ffmpeg.exe" {
			zf = f
			break
		}
	}
	if zf == nil {
		return errors.New("no ffmpeg in the archive")
	}
	for _, dir := range m.searchDirs() {
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		err = writeExec(rc, filepath.Join(dir, ffmpegNames()[0]))
		rc.Close()
		if err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no folder to save ffmpeg to")
	}
	return lastErr
}

// writeExec saves r as an executable file at dst (via a temporary name).
func writeExec(r io.Reader, dst string) error {
	part := dst + ".part"
	out, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		os.Remove(part)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(part)
		return err
	}
	if err := os.Chmod(part, 0o755); err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, dst)
}

// ---------------------------------------------------------------- HTTP handlers

// Echo answers /gst/echo. Lampa treats any successful answer as "transcoder
// works", so a missing ffmpeg is reported with an error status instead.
func (m *Manager) Echo(w http.ResponseWriter, r *http.Request) {
	bin := m.FindFFmpeg()
	if bin == "" {
		m.EnsureFFmpeg()
		msg := "ffmpeg binary not found"
		if st := m.downloadState(); st != "" {
			msg += " (" + st + ")"
		}
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": msg})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-version").CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 500 {
			detail = detail[:500]
		}
		// A binary we put there ourselves that cannot run (e.g. a build for the
		// wrong libc) is removed and fetched again from the current download URL.
		replaced := false
		if runtime.GOOS == "android" && m.cfg.DownloadURL != "off" && m.ownsBinary(bin) && m.downloadState() == "" {
			if os.Remove(bin) == nil {
				replaced = true
				m.EnsureFFmpeg()
			}
		}
		var st string
		if fi, serr := os.Stat(bin); serr == nil {
			st = fmt.Sprintf("size=%d mode=%v", fi.Size(), fi.Mode())
		} else {
			st = serr.Error()
		}
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
			"error":    "ffmpeg does not run",
			"path":     bin,
			"stat":     st,
			"goarch":   runtime.GOARCH,
			"goos":     runtime.GOOS,
			"cause":    err.Error(),
			"output":   detail,
			"replaced": replaced,
		})
		return
	}
	version := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	writeJSON(w, map[string]any{
		"transcoder": "ffmpeg",
		"ffmpeg":     map[string]any{"found": true, "works": true, "path": bin, "version": version},
	})
}

// Status answers /gst/status with the state of every transcoding session; it is
// meant for finding out why a stream stops.
func (m *Manager) Status(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	all := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	list := []map[string]any{}
	for _, s := range all {
		done, err := s.finished()
		segs := 0
		if ents, derr := os.ReadDir(filepath.Join(s.dir, "seg")); derr == nil {
			segs = len(ents)
		}
		s.mu.Lock()
		idle := time.Since(s.lastUsed).Round(time.Second).String()
		s.mu.Unlock()
		item := map[string]any{
			"hash": s.hash, "index": s.index, "audio": s.audio,
			"done": done, "segments": segs, "idle": idle, "viewers": s.viewerList(),
			"age":           time.Since(s.started).Round(time.Second).String(),
			"ffmpeg_stderr": tailOf(s.stderr.String(), 3500),
		}
		if err != nil {
			item["error"] = err.Error()
		}
		if s.plan != nil {
			item["seekable"] = true
			item["plan_segments"] = len(s.plan.segs)
			item["plan_duration"] = int(s.plan.duration)
			s.jobMu.Lock()
			item["audio_tracks"] = len(s.info.audios)
			streams := []map[string]any{}
			for _, st := range s.streams {
				e := map[string]any{"stream": st.key, "last_requested": st.lastReq}
				if st.job != nil {
					e["job_start"] = st.job.start
					e["job_paused"] = st.job.stopped
					e["job_done"] = st.job.done
					if st.job.err != nil {
						e["job_error"] = st.job.err.Error()
					}
					e["ffmpeg_stderr"] = tailOf(st.job.stderr.String(), 2500)
				}
				streams = append(streams, e)
			}
			item["streams"] = streams
			s.jobMu.Unlock()
		}
		list = append(list, item)
	}
	m.reqMu.Lock()
	reqs := append([]string(nil), m.reqLog...)
	starts := m.starts
	m.reqMu.Unlock()
	writeJSON(w, map[string]any{"sessions": list, "ffmpeg_starts": starts, "recent_requests": reqs})
}

// RemoveHandler answers /gst/remove?hash=. The player sends it when its list of files
// is closed, so only what no other device is watching is stopped.
func (m *Manager) RemoveHandler(w http.ResponseWriter, r *http.Request) {
	m.logReq(r)
	hash := r.URL.Query().Get("hash")
	if hash == "" {
		hash = r.URL.Query().Get("id")
	}
	if hash == "" {
		http.Error(w, "hash is required", http.StatusBadRequest)
		return
	}
	m.release(hash, clientID(r), -1)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok")
}

// master answers /gst/{hash}/master.m3u8?index=&audio= and starts ffmpeg when
// needed. It waits until the first segment exists.
func (m *Manager) master(w http.ResponseWriter, r *http.Request, hash string) {
	m.logReq(r)
	q := r.URL.Query()
	index := atoiDefault(q.Get("index"), 1)
	audio := atoiDefault(q.Get("audio"), 0)

	client := clientID(r)
	s, err := m.session(hash, index, audio, client)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.touch()
	s.watchedBy(client)
	folder := fmt.Sprintf("f%d/", s.index)

	if s.plan != nil {
		if s.hasMaster() {
			writePlaylist(w, prefixURIs(s.multivariant(), folder))
		} else {
			writePlaylist(w, prefixURIs(s.plan.playlist(), folder))
		}
		return
	}

	deadline := time.Now().Add(m.cfg.StartTimeout)
	playlist := filepath.Join(s.dir, "index.m3u8")
	for {
		if data, err := os.ReadFile(playlist); err == nil && bytes.Contains(data, []byte("#EXTINF")) {
			writePlaylist(w, prefixURIs(fixPlaylist(data), folder))
			return
		}
		if done, derr := s.finished(); done {
			msg := "ffmpeg stopped before producing video"
			if derr != nil {
				msg += ": " + derr.Error()
			}
			if tail := s.stderr.String(); tail != "" {
				msg += "\n" + tail
			}
			m.drop(s)
			http.Error(w, msg, http.StatusBadGateway)
			return
		}
		if time.Now().After(deadline) {
			http.Error(w, "timeout waiting for the first segment", http.StatusGatewayTimeout)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// serveFile serves init.mp4, segments, and playlist refreshes of a session.
// name is the path after the file folder, e.g. "init.mp4" or "seg/00001.ts".
func (m *Manager) serveFile(w http.ResponseWriter, r *http.Request, s *session, name string) {

	if s.plan != nil {
		base := strings.TrimSuffix(path.Base(name), ".ts")
		n, err := strconv.Atoi(base)
		if err != nil || !strings.HasPrefix(name, "seg/") {
			http.NotFound(w, r)
			return
		}
		s.jobMu.Lock()
		st := s.videoStream()
		s.jobMu.Unlock()
		m.vodServe(w, r, s, st, n)
		return
	}

	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name == "" || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(s.dir, filepath.FromSlash(name))
	if rel, err := filepath.Rel(s.dir, full); err != nil || strings.HasPrefix(rel, "..") {
		http.NotFound(w, r)
		return
	}

	// A segment may be requested a moment before ffmpeg has finished writing it.
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err := os.Open(full)
		if err == nil {
			defer f.Close()
			st, serr := f.Stat()
			if serr == nil && !st.IsDir() {
				switch {
				case strings.HasSuffix(name, ".m3u8"):
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					w.Header().Set("Cache-Control", "no-store")
				case strings.HasSuffix(name, ".ts"):
					w.Header().Set("Content-Type", "video/mp2t")
				case strings.HasSuffix(name, ".m4s"):
					w.Header().Set("Content-Type", "video/iso.segment")
				case strings.HasSuffix(name, ".mp4"):
					w.Header().Set("Content-Type", "video/mp4")
				}
				http.ServeContent(w, r, name, st.ModTime(), f)
				return
			}
		}
		if done, _ := s.finished(); done || time.Now().After(deadline) {
			http.NotFound(w, r)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------- sessions

func (m *Manager) session(hash string, index, audio int, client string) (*session, error) {
	if !validHash(hash) {
		return nil, errors.New("bad hash")
	}
	bin := m.FindFFmpeg()
	if bin == "" {
		return nil, errors.New("ffmpeg binary not found (put ffmpeg next to the server or into PATH)")
	}

	// startMu serialises session creation (probing can take a while) without
	// blocking requests for other torrents, which only need m.mu briefly.
	m.startMu.Lock()
	defer m.startMu.Unlock()

	// every part of a DVD title set plays the whole film, so they share one session
	var dvd []FileInfo
	if m.cfg.Files != nil {
		if parts := dvdParts(m.cfg.Files(hash), index); len(parts) > 1 {
			dvd, index = parts, parts[0].ID
		}
	}

	// this device has moved on from whatever else of this torrent it was watching
	m.release(hash, client, index)

	m.mu.Lock()
	old := m.sessions[sessionKey{hash, index}]
	m.mu.Unlock()
	if old != nil {
		done, derr := old.finished()
		// A session that ended cleanly keeps its complete output, so reuse it.
		// Only a failed one (or one for another audio track) is restarted.
		if old.audio == audio && (!done || derr == nil) {
			return old, nil
		}
		m.drop(old)
	}

	base := ""
	if m.cfg.BaseURL != nil {
		base = strings.TrimRight(m.cfg.BaseURL(), "/")
	}
	if base == "" {
		return nil, errors.New("server address is unknown")
	}
	fileURL := func(id int) string {
		return fmt.Sprintf("%s/stream/file?link=%s&index=%d&play", base, url.QueryEscape(hash), id)
	}
	input := fileURL(index)
	if len(dvd) > 1 {
		// the parts are one MPEG program stream cut into 1 GB pieces: joining the bytes is
		// how a DVD player reads them, and ffmpeg's concat protocol does exactly that
		urls := make([]string, len(dvd))
		for i, f := range dvd {
			urls[i] = fileURL(f.ID)
		}
		input = "concat:" + strings.Join(urls, "|")
		log.Printf("ffhls: %s is a DVD title set: %d parts joined into one film", hash, len(dvd))
	}

	m.makeRoom()
	// every session gets a folder of its own, so that one being closed cannot delete
	// the files of the one that replaces it
	m.seq++
	dir := filepath.Join(m.cfg.Dir, hash, fmt.Sprintf("%d-%d", index, m.seq))
	if err := os.MkdirAll(filepath.Join(dir, "seg"), 0o755); err != nil {
		return nil, err
	}

	var (
		info mediaInfo
		idx  *mkvIndex
		ierr error
		wg   sync.WaitGroup
	)
	wantSeek := strings.ToLower(os.Getenv("FFHLS_SEEK")) != "off"
	var probeTook, indexTook time.Duration
	t0 := time.Now()
	wg.Add(2)
	go func() { defer wg.Done(); info = probe(bin, input); probeTook = time.Since(t0) }()
	go func() {
		defer wg.Done()
		defer func() { indexTook = time.Since(t0) }()
		if !wantSeek {
			ierr = errors.New("disabled")
			return
		}
		if len(dvd) > 1 {
			ierr = errors.New("DVD has no keyframe index") // MPEG-PS: seek on a fixed grid
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		idx, ierr = fetchIndex(ctx, input)
	}()
	wg.Wait()

	if ierr == nil && idx != nil {
		return m.startVod(hash, index, audio, dir, input, info, buildPlan(idx.keyframes, idx.duration, vodTargetSeconds), "keyframe index", probeTook, indexTook)
	}
	// No keyframe index (AVI, MP4, Matroska without Cues). When the video is re-encoded
	// anyway, keyframes can be forced on a fixed grid and the file cut accordingly.
	if wantSeek && info.duration > 30 && m.videoMode(info) == "h264" {
		return m.startVod(hash, index, audio, dir, input, info, gridPlan(info.duration, vodTargetSeconds), "fixed grid", probeTook, indexTook)
	}
	if wantSeek {
		log.Printf("ffhls: %s has no usable index (%v); streaming without seeking", hash, ierr)
	}

	args := m.buildArgs(input, info, audio)

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	tail := &tailBuffer{max: 8000}
	cmd.Stderr = tail
	log.Printf("ffhls: start %s index=%d audio=%d video=%q audio=%q", hash, index, audio, info.video, info.audioCodec(audio))
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}

	s := &session{hash: hash, index: index, audio: audio, dir: dir, cmd: cmd, cancel: cancel, lastUsed: time.Now(), started: time.Now(), stderr: tail}
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.done = true
		if err != nil && ctx.Err() == nil {
			s.err = err
			log.Printf("ffhls: ffmpeg for %s ended with error: %v\n%s", hash, err, tail.String())
		}
		s.mu.Unlock()
	}()
	m.mu.Lock()
	m.sessions[sessionKey{hash, index}] = s
	m.mu.Unlock()
	m.reqMu.Lock()
	m.starts++
	m.reqMu.Unlock()
	return s, nil
}

// startVod creates a seekable session whose segments are cut on demand (see vod.go).
func (m *Manager) startVod(hash string, index, audio int, dir, input string, info mediaInfo, plan *vodPlan, how string, probeTook, indexTook time.Duration) (*session, error) {
	gctx, gcancel := context.WithCancel(context.Background())
	s := &session{hash: hash, index: index, audio: audio, dir: dir, cancel: gcancel,
		lastUsed: time.Now(), started: time.Now(), stderr: &tailBuffer{max: 10},
		plan: plan, input: input, info: info, vheight: startHeight(info),
		probeTook: probeTook, indexTook: indexTook}
	log.Printf("ffhls: seekable (%s) %s index=%d: %d segments, %.0fs, video=%q, %d audio track(s)",
		how, hash, index, len(plan.segs), plan.duration, info.video, len(info.audios))
	s.jobMu.Lock()
	err := m.startJob(s, s.videoStream(), 0)
	s.jobMu.Unlock()
	if err != nil {
		gcancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	go m.vodGovernor(s, gctx)
	m.mu.Lock()
	m.sessions[sessionKey{hash, index}] = s
	m.mu.Unlock()
	return s, nil
}

func (m *Manager) buildArgs(input string, info mediaInfo, audio int) []string {
	args := []string{
		"-hide_banner", "-loglevel", "info", "-stats_period", "5", "-nostdin",
		"-fflags", "+genpts",
	}
	args = append(args, inputArgs(input)...)
	args = append(args,
		"-map", "0:v:0",
		"-map", fmt.Sprintf("0:a:%d?", audio),
	)

	// video
	switch m.videoMode(info) {
	case "h264":
		if vf := videoFilter(info, startHeight(info)); vf != "" {
			args = append(args, "-vf", vf)
		}
		args = append(args, "-c:v", "libx264", "-preset", x264Preset(), "-crf", "23", "-pix_fmt", "yuv420p",
			"-g", "50", "-sc_threshold", "0")
	default:
		args = append(args, "-c:v", "copy")
	}

	// audio: AAC is kept as is, everything else becomes stereo AAC
	if strings.EqualFold(info.audioCodec(audio), "aac") {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "192k", "-ac", "2")
	}

	args = append(args,
		"-sn", "-dn",
		"-f", "hls",
		"-hls_time", strconv.Itoa(m.cfg.SegmentSeconds),
		"-hls_playlist_type", "event",
		"-hls_list_size", "0",
		// MPEG-TS segments: every browser/TV player handles them, and ffmpeg's fMP4
		// muxer failed to advance its segment counter on Android (every segment was
		// written over seg/00001 and the playlist never grew past the first entry).
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", "seg/%05d.ts",
		"-hls_flags", "independent_segments",
		"index.m3u8",
	)
	return args
}

// inputArgs is "-i input"; a joined DVD ("concat:url|url") needs the protocols
// it reads through allowed, because ffmpeg only lets concat open file and subfile.
func inputArgs(input string) []string {
	if strings.HasPrefix(input, "concat:") {
		return []string{"-protocol_whitelist", "concat,file,http,https,tcp,tls,crypto", "-i", input}
	}
	return []string{"-i", input}
}

// videoFilter is the filter chain for re-encoded video: interlaced pictures (DVD) are
// deinterlaced, and the picture is scaled down to height h (0: not scaled).
func videoFilter(info mediaInfo, h int) string {
	var f []string
	if info.interlaced {
		// only frames flagged as interlaced are processed; one output frame per input frame
		f = append(f, "yadif=0:-1:1")
	}
	if h > 0 && (info.height == 0 || h < info.height) {
		f = append(f, fmt.Sprintf("scale=-2:%d", h))
	}
	return strings.Join(f, ",")
}

// dvdRe matches the video files of a DVD title set; the menu (VTS_01_0) is left out.
var dvdRe = regexp.MustCompile(`(?i)^vts_(\d\d)_([1-9]\d*)\.vob$`)

// dvdParts returns the parts (in playing order) of the DVD title set the file with the
// given ID belongs to, or nil when it is not part of one.
func dvdParts(files []FileInfo, id int) []FileInfo {
	norm := func(p string) (dir, name string) {
		p = strings.ReplaceAll(p, "\\", "/")
		if i := strings.LastIndex(p, "/"); i >= 0 {
			return strings.ToLower(p[:i]), p[i+1:]
		}
		return "", p
	}
	var cur *FileInfo
	for i := range files {
		if files[i].ID == id {
			cur = &files[i]
			break
		}
	}
	if cur == nil {
		return nil
	}
	dir, name := norm(cur.Path)
	m := dvdRe.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	type part struct {
		n int
		f FileInfo
	}
	var parts []part
	for _, f := range files {
		d, nm := norm(f.Path)
		if x := dvdRe.FindStringSubmatch(nm); x != nil && d == dir && x[1] == m[1] {
			n, _ := strconv.Atoi(x[2])
			parts = append(parts, part{n, f})
		}
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].n < parts[j].n })
	out := make([]FileInfo, len(parts))
	for i, p := range parts {
		out[i] = p.f
	}
	return out
}

// x264Preset is the encoder speed setting; FFHLS_X264_PRESET overrides it.
func x264Preset() string { return envOr("FFHLS_X264_PRESET", "veryfast") }

// scaleSteps are the picture heights re-encoded video can be scaled down to.
var scaleSteps = []int{720, 576, 480, 360}

// startHeight is the height re-encoded video starts with: full HD is too heavy for a phone.
func startHeight(info mediaInfo) int {
	if info.height > 720 {
		return 720
	}
	return 0
}

// nextHeight is the next smaller picture height, 0 when there is none.
func nextHeight(cur, source int) int {
	if cur <= 0 {
		cur = source
	}
	for _, h := range scaleSteps {
		if h < cur {
			return h
		}
	}
	return 0
}

func (m *Manager) videoMode(info mediaInfo) string {
	switch strings.ToLower(m.cfg.VideoMode) {
	case "copy":
		return "copy"
	case "h264":
		return "h264"
	}
	return autoVideoMode(info)
}

// autoVideoMode decides between copying the video and re-encoding it to 8-bit H.264,
// the format every browser, phone and TV decodes.
func autoVideoMode(info mediaInfo) string {
	pix := strings.ToLower(info.pixFmt)
	deep := strings.Contains(pix, "10le") || strings.Contains(pix, "12le") ||
		strings.Contains(pix, "10be") || strings.Contains(pix, "12be")
	chroma := strings.Contains(pix, "422") || strings.Contains(pix, "444") || strings.HasPrefix(pix, "gbr")
	switch strings.ToLower(info.video) {
	case "":
		return "copy"
	case "h264":
		// browsers and most hardware decoders handle only 8-bit 4:2:0 H.264
		// (High 10, e.g. anime releases, and 4:2:2/4:4:4 fail)
		if deep || chroma {
			return "h264"
		}
		return "copy"
	case "hevc":
		// HEVC is copied (modern devices decode it); only the exotic variants are converted
		if chroma || strings.Contains(pix, "12le") || strings.Contains(pix, "12be") {
			return "h264"
		}
		return "copy"
	default:
		// mpeg4 (xvid/divx), msmpeg4, mpeg2video, wmv, vc1 ... browsers cannot play these;
		// vp9 and av1 cannot be carried in MPEG-TS segments at all
		return "h264"
	}
}

// fixPlaylist makes segment URIs point into seg/ (ffmpeg writes bare file
// names into the playlist while the files live in the seg subdirectory).
func fixPlaylist(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") || strings.Contains(t, "/") {
			continue
		}
		lines[i] = "seg/" + t
	}
	return []byte(strings.Join(lines, "\n"))
}

// ---------------------------------------------------------------- probing

type mediaInfo struct {
	video      string
	videoProf  string // e.g. "High 10", "Main 10"; empty if unknown
	pixFmt     string // e.g. "yuv420p", "yuv420p10le"; empty if unknown
	width      int    // 0 if unknown
	height     int
	fps        float64 // 0 if unknown
	interlaced bool    // fields are stored interlaced (DVD, old TV recordings)
	audios     []string
	audioMeta  []audioMeta // same order as audios
	subs       []subMeta   // every subtitle stream, in file order
	duration   float64     // seconds, 0 if unknown
	bitrate    int         // kb/s of the whole file, 0 if unknown
}

// audioMeta describes an audio track the way a player lists it.
type audioMeta struct {
	lang, title, codec, layout string
}

// subMeta describes a subtitle stream. Only text formats can be turned into WebVTT.
type subMeta struct {
	lang, title, codec string
	text               bool
}

// textSubCodecs are the subtitle formats ffmpeg can convert to WebVTT.
var textSubCodecs = map[string]bool{
	"subrip": true, "srt": true, "ass": true, "ssa": true, "mov_text": true,
	"webvtt": true, "text": true, "subviewer": true, "microdvd": true,
}

// textSubs returns the numbers (among all subtitle streams) of the convertible ones.
func (i mediaInfo) textSubs() []int {
	var out []int
	for n, sm := range i.subs {
		if sm.text {
			out = append(out, n)
		}
	}
	return out
}

func (i mediaInfo) audioCodec(n int) string {
	if n >= 0 && n < len(i.audios) {
		return i.audios[n]
	}
	if len(i.audios) > 0 {
		return i.audios[0]
	}
	return ""
}

var streamRe = regexp.MustCompile(`Stream #\d+:\d+[^:]*: (Video|Audio|Subtitle): ([A-Za-z0-9_]+)`)

// probe asks ffmpeg itself (no ffprobe needed) which codecs the input has.
func probe(bin, input string) mediaInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, bin, append([]string{"-hide_banner", "-nostdin"}, inputArgs(input)...)...).CombinedOutput()
	return parseProbe(string(out))
}

var probeDurRe = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)

var (
	probeVProfRe   = regexp.MustCompile(`Video: \w+ \(([^)]*)\)`)
	probePixRe     = regexp.MustCompile(`Video: [^,]+, ([a-z0-9_]+)`)
	probeSizeRe    = regexp.MustCompile(`, (\d{2,5})x(\d{2,5})[ ,\[]`)
	probeFpsRe     = regexp.MustCompile(`, (\d+(?:\.\d+)?) fps`)
	probeBitrateRe = regexp.MustCompile(`bitrate: (\d+) kb/s`)
	// ffmpeg prints the field order in the pixel format brackets: "yuv420p(tv, top first)"
	probeInterlacedRe = regexp.MustCompile(`\((?:[^)]*, )?(?:top|bottom) first\)`)
	probeLangRe       = regexp.MustCompile(`Stream #\d+:\d+\((\w+)\)`)
	probeLayoutRe     = regexp.MustCompile(`Audio: [^,]+, \d+ Hz, ([^,]+)`)
	probeTitleRe      = regexp.MustCompile(`^\s+title\s*:\s*(.+?)\s*$`)
)

func parseProbe(out string) mediaInfo {
	var info mediaInfo
	if d := probeDurRe.FindStringSubmatch(out); d != nil {
		h, _ := strconv.ParseFloat(d[1], 64)
		m, _ := strconv.ParseFloat(d[2], 64)
		sec, _ := strconv.ParseFloat(d[3], 64)
		info.duration = h*3600 + m*60 + sec
	}
	if b := probeBitrateRe.FindStringSubmatch(out); b != nil {
		info.bitrate, _ = strconv.Atoi(b[1])
	}
	cur := -1 // stream whose metadata is being read (index in audioMeta or subs)
	curKind := ""
	for _, line := range strings.Split(out, "\n") {
		if m := streamRe.FindStringSubmatch(line); m != nil {
			cur, curKind = -1, ""
			switch m[1] {
			case "Subtitle":
				sm := subMeta{codec: strings.ToLower(m[2]), text: textSubCodecs[strings.ToLower(m[2])]}
				if l := probeLangRe.FindStringSubmatch(line); l != nil && l[1] != "und" {
					sm.lang = l[1]
				}
				info.subs = append(info.subs, sm)
				cur, curKind = len(info.subs)-1, "sub"
			case "Video":
				if info.video == "" {
					info.video = m[2]
					if v := probeVProfRe.FindStringSubmatch(line); v != nil {
						info.videoProf = v[1]
					}
					if v := probePixRe.FindStringSubmatch(line); v != nil {
						info.pixFmt = v[1]
					}
					if v := probeSizeRe.FindStringSubmatch(line); v != nil {
						info.width, _ = strconv.Atoi(v[1])
						info.height, _ = strconv.Atoi(v[2])
					}
					if v := probeFpsRe.FindStringSubmatch(line); v != nil {
						info.fps, _ = strconv.ParseFloat(v[1], 64)
					}
					info.interlaced = probeInterlacedRe.MatchString(line)
				}
			case "Audio":
				meta := audioMeta{codec: m[2]}
				if l := probeLangRe.FindStringSubmatch(line); l != nil && l[1] != "und" {
					meta.lang = l[1]
				}
				if l := probeLayoutRe.FindStringSubmatch(line); l != nil {
					meta.layout = strings.TrimSpace(l[1])
				}
				info.audios = append(info.audios, m[2])
				info.audioMeta = append(info.audioMeta, meta)
				cur, curKind = len(info.audioMeta)-1, "audio"
			}
			continue
		}
		if cur >= 0 {
			if t := probeTitleRe.FindStringSubmatch(line); t != nil {
				switch {
				case curKind == "audio" && info.audioMeta[cur].title == "":
					info.audioMeta[cur].title = t[1]
				case curKind == "sub" && info.subs[cur].title == "":
					info.subs[cur].title = t[1]
				}
			}
		}
	}
	return info
}

// ---------------------------------------------------------------- helpers

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

var hashRe = regexp.MustCompile(`^[A-Za-z0-9]{8,64}$`)

func validHash(h string) bool { return hashRe.MatchString(h) }

func tailOf(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return n
	}
	return def
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
