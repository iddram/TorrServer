package ffhls

// Seekable ("VOD") mode.
//
// For Matroska files the keyframe positions are read from the file's own index (Cues).
// With them the whole movie can be announced to the player as a complete playlist, so
// the player knows the duration and can seek anywhere. The segments are cut by ffmpeg
// on demand: one running ffmpeg job produces consecutive segments, and a new job is
// started when the player jumps somewhere the current job will not reach soon.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	vodTargetSeconds = 6.0 // wanted segment length; real segments end on keyframes
	vodAheadStop     = 10  // pause ffmpeg when it is this many segments ahead of the player
	vodAheadResume   = 5   // ... and resume when it is closer than this
	vodJumpAhead     = 14  // a request further ahead than this restarts ffmpeg there
)

type vodSeg struct{ start, end float64 }

type vodPlan struct {
	segs     []vodSeg
	duration float64
	kf       []float64 // all keyframe times, sorted
	grid     bool      // fixed-length segments, keyframes forced by the encoder
}

// gridPlan splits the duration into equal segments (video is re-encoded, so cuts are free).
func gridPlan(duration, step float64) *vodPlan {
	p := &vodPlan{duration: duration, grid: true}
	for t := 0.0; t < duration-0.5; t += step {
		end := t + step
		if end > duration || duration-end < 0.5 {
			end = duration
		}
		p.segs = append(p.segs, vodSeg{start: t, end: end})
		if end >= duration {
			break
		}
	}
	return p
}

// seekMargin says how far after a keyframe to aim -ss. The demuxer needs some room
// (reordered frames) to land on that keyframe and not on the previous one, but the
// target must stay before the next keyframe.
func (p *vodPlan) seekMargin(t float64) float64 {
	m := 0.5
	i := sort.SearchFloat64s(p.kf, t+0.001)
	if i < len(p.kf) {
		if g := (p.kf[i] - t) / 2; g < m {
			m = g
		}
	}
	return m
}

func (p *vodPlan) playlist() []byte {
	var maxd float64
	for _, s := range p.segs {
		if d := s.end - s.start; d > maxd {
			maxd = d
		}
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", int(math.Ceil(maxd)))
	for i, s := range p.segs {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nseg/%05d.ts\n", s.end-s.start, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}

// buildPlan groups keyframe times into segments of at least target seconds.
func buildPlan(kf []float64, duration, target float64) *vodPlan {
	sort.Float64s(kf)
	starts := []float64{0}
	last := 0.0
	for _, t := range kf {
		if t <= 0.001 || t >= duration-0.5 {
			continue
		}
		if t-last >= target {
			starts = append(starts, t)
			last = t
		}
	}
	p := &vodPlan{duration: duration, kf: kf}
	for i, s := range starts {
		end := duration
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		p.segs = append(p.segs, vodSeg{start: s, end: end})
	}
	return p
}

// ------------------------------------------------------------- Matroska index

const (
	idEBML        = 0x1A45DFA3
	idSegment     = 0x18538067
	idSeekHead    = 0x114D9B74
	idSeek        = 0x4DBB
	idSeekID      = 0x53AB
	idSeekPos     = 0x53AC
	idInfo        = 0x1549A966
	idTimecodeSc  = 0x2AD7B1
	idDuration    = 0x4489
	idTracks      = 0x1654AE6B
	idTrackEntry  = 0xAE
	idTrackNumber = 0xD7
	idTrackType   = 0x83
	idCues        = 0x1C53BB6B
	idCuePoint    = 0xBB
	idCueTime     = 0xB3
	idCueTrackPos = 0xB7
	idCueTrack    = 0xF7
	idCluster     = 0x1F43B675
)

// elemAt parses an EBML element header at buf[pos:].
func elemAt(buf []byte, pos int) (id uint32, hdr int, size int64, unknown, ok bool) {
	if pos >= len(buf) {
		return
	}
	b0 := buf[pos]
	il := 1
	for mask := byte(0x80); il <= 4 && b0&mask == 0; il++ {
		mask >>= 1
	}
	if il > 4 || pos+il >= len(buf) {
		return
	}
	for i := 0; i < il; i++ {
		id = id<<8 | uint32(buf[pos+i])
	}
	sp := pos + il
	s0 := buf[sp]
	sl := 1
	for mask := byte(0x80); sl <= 8 && s0&mask == 0; sl++ {
		mask >>= 1
	}
	if sl > 8 || sp+sl > len(buf) {
		return
	}
	v := uint64(s0) & (0xFF >> uint(sl))
	allOnes := v == uint64(0xFF>>uint(sl))
	for i := 1; i < sl; i++ {
		v = v<<8 | uint64(buf[sp+i])
		if buf[sp+i] != 0xFF {
			allOnes = false
		}
	}
	return id, il + sl, int64(v), allOnes, true
}

func uintOf(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v
}

func floatOf(b []byte) float64 {
	switch len(b) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	}
	return 0
}

// children calls fn for every child element that lies completely inside buf.
func children(buf []byte, fn func(id uint32, data []byte)) {
	pos := 0
	for pos < len(buf) {
		id, h, sz, unk, ok := elemAt(buf, pos)
		if !ok || unk {
			return
		}
		end := pos + h + int(sz)
		if sz < 0 || end > len(buf) {
			return
		}
		fn(id, buf[pos+h:end])
		pos = end
	}
}

type mkvIndex struct {
	keyframes []float64
	duration  float64
}

func fetchRange(ctx context.Context, client *http.Client, url string, off, n int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == http.StatusOK && off == 0 {
			// server ignored Range: fine for the start of the file
		} else {
			return nil, fmt.Errorf("range request: %s", resp.Status)
		}
	}
	return io.ReadAll(io.LimitReader(resp.Body, n))
}

// fetchMkvIndex reads keyframe times and the duration from a Matroska file served at url.
func fetchMkvIndex(ctx context.Context, url string) (*mkvIndex, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	head, err := fetchRange(ctx, client, url, 0, 1<<18)
	if err != nil {
		return nil, err
	}
	id, h, sz, _, ok := elemAt(head, 0)
	if !ok || id != idEBML {
		return nil, errors.New("not a Matroska file")
	}
	pos := h + int(sz)
	id, h, _, _, ok = elemAt(head, pos)
	if !ok || id != idSegment {
		return nil, errors.New("no Segment")
	}
	segData := int64(pos + h)

	var (
		seeks    = map[uint32]int64{}
		scale    = uint64(1000000)
		duration float64
		video    = uint64(0)
		cues     []byte
		haveInfo bool
		haveTrk  bool
	)
	parseInfo := func(b []byte) {
		haveInfo = true
		children(b, func(id uint32, d []byte) {
			switch id {
			case idTimecodeSc:
				scale = uintOf(d)
			case idDuration:
				duration = floatOf(d)
			}
		})
	}
	parseTracks := func(b []byte) {
		haveTrk = true
		children(b, func(id uint32, d []byte) {
			if id != idTrackEntry {
				return
			}
			var num, typ uint64
			children(d, func(id uint32, v []byte) {
				switch id {
				case idTrackNumber:
					num = uintOf(v)
				case idTrackType:
					typ = uintOf(v)
				}
			})
			if typ == 1 && video == 0 {
				video = num
			}
		})
	}
	parseSeekHead := func(b []byte) {
		children(b, func(id uint32, d []byte) {
			if id != idSeek {
				return
			}
			var sid uint32
			var sp int64 = -1
			children(d, func(id uint32, v []byte) {
				switch id {
				case idSeekID:
					sid = uint32(uintOf(v))
				case idSeekPos:
					sp = int64(uintOf(v))
				}
			})
			if sp >= 0 {
				seeks[sid] = sp
			}
		})
	}

	// walk the top-level elements that fit in the first chunk
	p := int(segData)
	for p < len(head) {
		id, h, sz, unk, ok := elemAt(head, p)
		if !ok || id == idCluster || unk {
			break
		}
		end := p + h + int(sz)
		if end <= len(head) {
			body := head[p+h : end]
			switch id {
			case idSeekHead:
				parseSeekHead(body)
			case idInfo:
				parseInfo(body)
			case idTracks:
				parseTracks(body)
			case idCues:
				cues = body
			}
		}
		p = end
	}

	fetchElem := func(sid uint32, limit int64) ([]byte, error) {
		sp, ok := seeks[sid]
		if !ok {
			return nil, errors.New("element not found in SeekHead")
		}
		hb, err := fetchRange(ctx, client, url, segData+sp, 16)
		if err != nil {
			return nil, err
		}
		id, h, sz, _, ok := elemAt(hb, 0)
		if !ok || id != sid || sz > limit {
			return nil, errors.New("bad element header")
		}
		return fetchRange(ctx, client, url, segData+sp+int64(h), sz)
	}
	if !haveInfo {
		if b, err := fetchElem(idInfo, 1<<20); err == nil {
			parseInfo(b)
		}
	}
	if !haveTrk {
		if b, err := fetchElem(idTracks, 4<<20); err == nil {
			parseTracks(b)
		}
	}
	if cues == nil {
		b, err := fetchElem(idCues, 32<<20)
		if err != nil {
			return nil, fmt.Errorf("no Cues: %w", err)
		}
		cues = b
	}

	type cue struct {
		t     uint64
		track uint64
	}
	var all []cue
	children(cues, func(id uint32, d []byte) {
		if id != idCuePoint {
			return
		}
		var t uint64
		var tracks []uint64
		children(d, func(id uint32, v []byte) {
			switch id {
			case idCueTime:
				t = uintOf(v)
			case idCueTrackPos:
				children(v, func(id uint32, w []byte) {
					if id == idCueTrack {
						tracks = append(tracks, uintOf(w))
					}
				})
			}
		})
		for _, tr := range tracks {
			all = append(all, cue{t, tr})
		}
	})
	if len(all) == 0 {
		return nil, errors.New("empty Cues")
	}
	if video == 0 {
		video = all[0].track
	}
	idx := &mkvIndex{}
	toSec := float64(scale) / 1e9
	for _, c := range all {
		if c.track == video {
			idx.keyframes = append(idx.keyframes, float64(c.t)*toSec)
		}
	}
	idx.duration = duration * toSec
	if len(idx.keyframes) < 3 {
		return nil, errors.New("too few keyframes in Cues")
	}
	if idx.duration <= 0 {
		idx.duration = idx.keyframes[len(idx.keyframes)-1] + 10
	}
	return idx, nil
}

// ------------------------------------------------------------- jobs

type vodJob struct {
	start   int
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	stderr  *tailBuffer
	stopped bool // SIGSTOPped
	cleaned int  // segments below this number are already deleted
	done    bool
	err     error
}

func segPath(s *session, i int) string {
	return filepath.Join(s.dir, "seg", fmt.Sprintf("%05d.ts", i))
}

// scanSegments returns the highest segment number present in the seg folder (-1 if none).
func scanSegments(s *session) int {
	ents, err := os.ReadDir(filepath.Join(s.dir, "seg"))
	if err != nil {
		return -1
	}
	max := -1
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".ts")
		if n, err := strconv.Atoi(name); err == nil && n > max {
			max = n
		}
	}
	return max
}

func (m *Manager) jobArgs(s *session, start int) []string {
	plan := s.plan
	args := []string{"-hide_banner", "-loglevel", "info", "-stats_period", "5", "-nostdin"}
	// Seeking exactly onto a keyframe time makes the Matroska demuxer land on the
	// previous keyframe, so aim a little after it. -output_ts_offset puts the
	// timestamps back to the original timeline.
	ss := 0.0
	if start > 0 {
		ss = plan.segs[start].start
		if m.videoMode(s.info) != "h264" {
			// stream copy starts at a keyframe, so aim just after it
			ss += plan.seekMargin(ss)
		}
		args = append(args, "-ss", fmt.Sprintf("%.3f", ss))
	}
	args = append(args, "-i", s.input,
		"-map", "0:v:0", "-map", fmt.Sprintf("0:a:%d?", s.audio))

	// cut points relative to the seek position; slightly early so that the keyframe
	// that starts a planned segment is the one that triggers the cut
	var cuts []string
	if !plan.grid {
		for i := start + 1; i < len(plan.segs); i++ {
			cuts = append(cuts, fmt.Sprintf("%.3f", plan.segs[i].start-ss-0.05))
		}
	}
	if m.videoMode(s.info) == "h264" {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-sc_threshold", "0")
		if plan.grid {
			args = append(args, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%g)", vodTargetSeconds))
		} else if len(cuts) > 0 {
			args = append(args, "-force_key_frames", strings.Join(cuts, ","))
		}
	} else {
		args = append(args, "-c:v", "copy")
	}
	if strings.EqualFold(s.info.audioCodec(s.audio), "aac") {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "192k", "-ac", "2")
	}
	args = append(args, "-sn", "-dn")
	if ss > 0 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", ss))
	}
	args = append(args, "-f", "segment", "-segment_format", "mpegts",
		"-segment_start_number", strconv.Itoa(start), "-reset_timestamps", "0",
		"-muxdelay", "0", "-muxpreload", "0")
	if plan.grid {
		args = append(args, "-segment_time", fmt.Sprintf("%g", vodTargetSeconds), "-segment_time_delta", "0.05")
	} else if len(cuts) > 0 {
		args = append(args, "-segment_times", strings.Join(cuts, ","))
	}
	args = append(args, "seg/%05d.ts")
	return args
}

// startJob (re)starts ffmpeg so that it produces segments from number start on.
// The caller holds s.jobMu.
func (m *Manager) startJob(s *session, start int) error {
	m.killJobLocked(s)
	segDir := filepath.Join(s.dir, "seg")
	_ = os.RemoveAll(segDir)
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		return err
	}
	bin := m.FindFFmpeg()
	if bin == "" {
		return errors.New("ffmpeg binary not found")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, m.jobArgs(s, start)...)
	cmd.Dir = s.dir
	tail := &tailBuffer{max: 8000}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	job := &vodJob{start: start, cleaned: start, cmd: cmd, cancel: cancel, stderr: tail}
	s.job = job
	m.reqMu.Lock()
	m.starts++
	m.reqMu.Unlock()
	go func() {
		err := cmd.Wait()
		s.jobMu.Lock()
		job.done = true
		if err != nil && ctx.Err() == nil {
			job.err = err
		}
		s.jobMu.Unlock()
	}()
	return nil
}

func (m *Manager) killJobLocked(s *session) {
	if s.job == nil {
		return
	}
	if s.job.stopped {
		_ = resumeProc(s.job.cmd.Process)
	}
	s.job.cancel()
	if s.job.cmd.Process != nil {
		_ = s.job.cmd.Process.Kill()
	}
	s.job = nil
}

// vodServe serves segment idx of a seekable session.
func (m *Manager) vodServe(w http.ResponseWriter, r *http.Request, s *session, idx int) {
	if idx < 0 || idx >= len(s.plan.segs) {
		http.NotFound(w, r)
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		s.jobMu.Lock()
		s.lastReq = idx
		job := s.job
		max := scanSegments(s)
		reach := max
		if job != nil && max < job.start {
			reach = job.start - 1
		}
		_, statErr := os.Stat(segPath(s, idx))
		exists := statErr == nil
		complete := exists && (idx < max || (job != nil && job.done && job.err == nil))
		switch {
		case complete:
			s.jobMu.Unlock()
			f, err := os.Open(segPath(s, idx))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			st, _ := f.Stat()
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeContent(w, r, "seg.ts", st.ModTime(), f)
			return
		case job == nil, idx < job.start,
			!exists && idx <= max,
			job.done && !exists,
			idx > reach+vodJumpAhead,
			job.done && job.err != nil:
			if job != nil && job.done && job.err != nil && s.restartsFor(idx) > 3 {
				s.jobMu.Unlock()
				http.Error(w, "ffmpeg keeps failing: "+job.err.Error()+"\n"+job.stderr.String(), http.StatusBadGateway)
				return
			}
			s.noteRestart(idx)
			if err := m.startJob(s, idx); err != nil {
				s.jobMu.Unlock()
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
		default:
			if job.stopped {
				_ = resumeProc(job.cmd.Process)
				job.stopped = false
			}
		}
		s.jobMu.Unlock()

		if time.Now().After(deadline) {
			http.Error(w, "timeout waiting for the segment", http.StatusGatewayTimeout)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (s *session) noteRestart(idx int) {
	if s.restarts == nil {
		s.restarts = map[int]int{}
	}
	s.restarts[idx]++
}

func (s *session) restartsFor(idx int) int { return s.restarts[idx] }

// vodGovernor pauses ffmpeg when it is far ahead of the player and removes old segments.
func (m *Manager) vodGovernor(s *session, ctx context.Context) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.jobMu.Lock()
		job := s.job
		if job != nil && !job.done {
			ahead := scanSegments(s) - s.lastReq
			if ahead >= vodAheadStop && !job.stopped {
				if pauseProc(job.cmd.Process) == nil {
					job.stopped = true
				}
			} else if ahead <= vodAheadResume && job.stopped {
				if resumeProc(job.cmd.Process) == nil {
					job.stopped = false
				}
			}
		}
		if job != nil {
			for ; job.cleaned < s.lastReq-3; job.cleaned++ {
				_ = os.Remove(segPath(s, job.cleaned))
			}
		}
		s.jobMu.Unlock()
	}
}
