package ffhls

// Seekable ("VOD") mode.
//
// The whole movie is announced to the player as a complete playlist, so the player
// knows the duration and can seek anywhere. The segments are cut by ffmpeg on demand:
// one running ffmpeg job per stream produces consecutive segments, and a new job is
// started when the player jumps somewhere the current job will not reach soon.
//
// Segment boundaries come from either
//   - the keyframe positions of a Matroska file, read from the file's own index (Cues),
//     so that copied video can be cut without re-encoding, or
//   - a fixed 6-second grid, when the video is re-encoded anyway (keyframes are forced).
//
// A file with several audio tracks is announced as a master playlist with one video
// rendition and every audio track as an alternative rendition (EXT-X-MEDIA), so the
// player can list the tracks and switch between them while playing. Only one audio
// track is cut at a time.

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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	vodTargetSeconds = 6.0 // wanted segment length (keyframe plans make it at least this long)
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

func (p *vodPlan) playlist() []byte { return p.playlistFor("seg/") }

// playlistFor renders the complete VOD playlist; prefix is put before the segment numbers.
func (p *vodPlan) playlistFor(prefix string) []byte {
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
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%s%05d.ts\n", s.end-s.start, prefix, i)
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
		if sz < 0 || sz > int64(len(buf)-pos-h) {
			return
		}
		end := pos + h + int(sz)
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
	if sz < 0 || sz > int64(len(head)-h) {
		return nil, errors.New("bad EBML header")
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
		if sz < 0 || sz > int64(len(head)-p-h) {
			break // this element continues past the first chunk
		}
		end := p + h + int(sz)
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

// ------------------------------------------------------------- audio tracks

var attrBad = strings.NewReplacer("\"", "'", "\n", " ", "\r", " ")

// audioLabel is the name a player shows for an audio track.
func audioLabel(a audioMeta, n int) string {
	name := strings.TrimSpace(a.title)
	if name == "" {
		name = strings.TrimSpace(strings.ToUpper(a.lang) + " " + a.codec + " " + a.layout)
	}
	if name == "" {
		name = fmt.Sprintf("Audio %d", n+1)
	}
	return attrBad.Replace(name)
}

var langTagRe = regexp.MustCompile(`^[A-Za-z]{2,3}$`)

// multivariant is the master playlist of a file with several audio tracks: one video
// rendition and every audio track as an alternative the player can switch between.
func (s *session) multivariant() []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:4\n")
	defTrack := s.audio
	if defTrack >= len(s.info.audios) {
		defTrack = 0
	}
	for i := range s.info.audios {
		var meta audioMeta
		if i < len(s.info.audioMeta) {
			meta = s.info.audioMeta[i]
		}
		def := "NO"
		if i == defTrack {
			def = "YES"
		}
		lang := ""
		if langTagRe.MatchString(meta.lang) {
			lang = fmt.Sprintf(",LANGUAGE=\"%s\"", strings.ToLower(meta.lang))
		}
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"%s\"%s,DEFAULT=%s,AUTOSELECT=YES,URI=\"audio/%d.m3u8\"\n",
			audioLabel(meta, i), lang, def, i)
	}
	bw := 6000000
	if s.info.bitrate > 0 {
		bw = s.info.bitrate*1000 + 200000
	}
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AUDIO=\"aud\"\nvideo.m3u8\n", bw)
	return []byte(b.String())
}

// multi reports whether audio is delivered as separate switchable renditions.
func (s *session) multi() bool { return s.plan != nil && len(s.info.audios) > 1 }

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

// vstream is one family of segments with its own ffmpeg process: the video (with the
// audio muxed in when the file has a single track) or one separate audio track.
type vstream struct {
	key      string
	audio    int    // audio-only stream: the track number, -1 for the video
	dir      string // folder with the segments, relative to the session folder
	job      *vodJob
	lastReq  int
	restarts map[int]int
}

func (st *vstream) noteRestart(idx int) {
	if st.restarts == nil {
		st.restarts = map[int]int{}
	}
	st.restarts[idx]++
}

// videoStream returns the video stream of the session; the caller holds s.jobMu.
func (s *session) videoStream() *vstream {
	if st := s.streams["v"]; st != nil {
		return st
	}
	if s.streams == nil {
		s.streams = map[string]*vstream{}
	}
	st := &vstream{key: "v", audio: -1, dir: "seg"}
	s.streams["v"] = st
	return st
}

// audioStream returns the stream of audio track n, creating it. Only one audio
// track is cut at a time, so the others are stopped and their segments removed.
// The caller holds s.jobMu.
func (m *Manager) audioStream(s *session, n int) *vstream {
	key := "a" + strconv.Itoa(n)
	if st := s.streams[key]; st != nil {
		return st
	}
	for k, other := range s.streams {
		if other.audio >= 0 {
			m.killJobLocked(other)
			_ = os.RemoveAll(filepath.Join(s.dir, other.dir))
			delete(s.streams, k)
		}
	}
	st := &vstream{key: key, audio: n, dir: "aseg/" + strconv.Itoa(n)}
	s.streams[key] = st
	return st
}

func segPath(s *session, st *vstream, i int) string {
	return filepath.Join(s.dir, filepath.FromSlash(st.dir), fmt.Sprintf("%05d.ts", i))
}

// scanSegments returns the highest segment number present in the stream folder (-1 if none).
func scanSegments(s *session, st *vstream) int {
	ents, err := os.ReadDir(filepath.Join(s.dir, filepath.FromSlash(st.dir)))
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

func (m *Manager) jobArgs(s *session, st *vstream, start int) []string {
	plan := s.plan
	args := []string{"-hide_banner", "-loglevel", "info", "-stats_period", "5", "-nostdin"}

	if st.audio >= 0 {
		// one audio track as AAC; audio is cheap, so the seek is exact
		ss := 0.0
		if start > 0 {
			ss = plan.segs[start].start
			args = append(args, "-ss", fmt.Sprintf("%.3f", ss))
		}
		args = append(args, "-i", s.input, "-map", fmt.Sprintf("0:a:%d", st.audio),
			"-vn", "-sn", "-dn", "-c:a", "aac", "-b:a", "192k", "-ac", "2")
		if ss > 0 {
			args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", ss))
		}
		var cuts []string
		for i := start + 1; i < len(plan.segs); i++ {
			cuts = append(cuts, fmt.Sprintf("%.3f", plan.segs[i].start-ss))
		}
		args = append(args, "-f", "segment", "-segment_format", "mpegts",
			"-segment_start_number", strconv.Itoa(start), "-reset_timestamps", "0",
			"-muxdelay", "0", "-muxpreload", "0")
		if len(cuts) > 0 {
			args = append(args, "-segment_times", strings.Join(cuts, ","))
		}
		return append(args, st.dir+"/%05d.ts")
	}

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
	if s.multi() {
		args = append(args, "-i", s.input, "-map", "0:v:0", "-an")
	} else {
		args = append(args, "-i", s.input,
			"-map", "0:v:0", "-map", fmt.Sprintf("0:a:%d?", s.audio))
	}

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
	if !s.multi() {
		if strings.EqualFold(s.info.audioCodec(s.audio), "aac") {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "192k", "-ac", "2")
		}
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
	args = append(args, st.dir+"/%05d.ts")
	return args
}

// startJob (re)starts ffmpeg so that it produces the stream's segments from number
// start on. The caller holds s.jobMu.
func (m *Manager) startJob(s *session, st *vstream, start int) error {
	if s.closed {
		return errors.New("session is closed")
	}
	m.killJobLocked(st)
	segDir := filepath.Join(s.dir, filepath.FromSlash(st.dir))
	_ = os.RemoveAll(segDir)
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		return err
	}
	bin := m.FindFFmpeg()
	if bin == "" {
		return errors.New("ffmpeg binary not found")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, m.jobArgs(s, st, start)...)
	cmd.Dir = s.dir
	tail := &tailBuffer{max: 8000}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	job := &vodJob{start: start, cleaned: start, cmd: cmd, cancel: cancel, stderr: tail}
	st.job = job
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

func (m *Manager) killJobLocked(st *vstream) {
	if st == nil || st.job == nil {
		return
	}
	if st.job.stopped {
		_ = resumeProc(st.job.cmd.Process)
	}
	st.job.cancel()
	if st.job.cmd.Process != nil {
		_ = st.job.cmd.Process.Kill()
	}
	st.job = nil
}

// killAllJobs stops every ffmpeg of the session; the caller holds s.jobMu.
func (m *Manager) killAllJobs(s *session) {
	for _, st := range s.streams {
		m.killJobLocked(st)
	}
}

// vodServe serves segment idx of a stream of a seekable session.
func (m *Manager) vodServe(w http.ResponseWriter, r *http.Request, s *session, st *vstream, idx int) {
	if idx < 0 || idx >= len(s.plan.segs) {
		http.NotFound(w, r)
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		s.jobMu.Lock()
		if s.closed {
			s.jobMu.Unlock()
			http.NotFound(w, r)
			return
		}
		if s.streams[st.key] != st {
			// another audio track took over while this request was waiting
			s.jobMu.Unlock()
			http.Error(w, "audio track is no longer active", http.StatusGone)
			return
		}
		st.lastReq = idx
		job := st.job
		max := scanSegments(s, st)
		reach := max
		if job != nil && max < job.start {
			reach = job.start - 1
		}
		_, statErr := os.Stat(segPath(s, st, idx))
		exists := statErr == nil
		complete := exists && (idx < max || (job != nil && job.done && job.err == nil))
		switch {
		case complete:
			s.jobMu.Unlock()
			f, err := os.Open(segPath(s, st, idx))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			fi, _ := f.Stat()
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeContent(w, r, "seg.ts", fi.ModTime(), f)
			return
		case job == nil, idx < job.start,
			!exists && idx <= max,
			job.done && !exists,
			idx > reach+vodJumpAhead,
			job.done && job.err != nil:
			if job != nil && job.done && job.err != nil && st.restarts[idx] > 3 {
				s.jobMu.Unlock()
				http.Error(w, "ffmpeg keeps failing: "+job.err.Error()+"\n"+job.stderr.String(), http.StatusBadGateway)
				return
			}
			st.noteRestart(idx)
			if err := m.startJob(s, st, idx); err != nil {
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
		for _, st := range s.streams {
			job := st.job
			if job == nil {
				continue
			}
			if !job.done {
				ahead := scanSegments(s, st) - st.lastReq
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
			for ; job.cleaned < st.lastReq-3; job.cleaned++ {
				_ = os.Remove(segPath(s, st, job.cleaned))
			}
		}
		s.jobMu.Unlock()
	}
}

// ------------------------------------------------------------- HTTP handlers

func writePlaylist(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// lookup finds the running session of a torrent and marks it as used.
func (m *Manager) lookup(hash string) *session {
	m.mu.Lock()
	s := m.sessions[hash]
	m.mu.Unlock()
	if s != nil {
		s.touch()
	}
	return s
}

// Video serves /gst/{hash}/video.m3u8, the video rendition of a file with several audio tracks.
func (m *Manager) Video(w http.ResponseWriter, r *http.Request, hash string) {
	m.logReq(r)
	s := m.lookup(hash)
	if s == nil || s.plan == nil {
		http.NotFound(w, r)
		return
	}
	writePlaylist(w, s.plan.playlistFor("seg/"))
}

// Audio serves /gst/{hash}/audio/{name}: "N.m3u8" (playlist of track N) or "N/00012.ts" (its segments).
func (m *Manager) Audio(w http.ResponseWriter, r *http.Request, hash, name string) {
	m.logReq(r)
	s := m.lookup(hash)
	if s == nil || s.plan == nil {
		http.NotFound(w, r)
		return
	}
	name = strings.TrimPrefix(name, "/")
	if strings.HasSuffix(name, ".m3u8") {
		n, err := strconv.Atoi(strings.TrimSuffix(name, ".m3u8"))
		if err != nil || n < 0 || n >= len(s.info.audios) {
			http.NotFound(w, r)
			return
		}
		writePlaylist(w, s.plan.playlistFor(fmt.Sprintf("%d/", n)))
		return
	}
	parts := strings.Split(name, "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".ts") {
		http.NotFound(w, r)
		return
	}
	n, err1 := strconv.Atoi(parts[0])
	idx, err2 := strconv.Atoi(strings.TrimSuffix(parts[1], ".ts"))
	if err1 != nil || err2 != nil || n < 0 || n >= len(s.info.audios) {
		http.NotFound(w, r)
		return
	}
	s.jobMu.Lock()
	st := m.audioStream(s, n)
	s.jobMu.Unlock()
	m.vodServe(w, r, s, st, idx)
}
