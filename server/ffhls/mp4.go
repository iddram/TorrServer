package ffhls

// Keyframe index of an MP4/MOV file (the sample tables inside the "moov" box), so that
// such files can be cut into segments and sought in like Matroska ones.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const mp4MoovLimit = 96 << 20 // largest moov box that is read (a 2 h film has a few MB)

// fetchIndex reads the keyframe times and duration of a Matroska or MP4 file at url.
func fetchIndex(ctx context.Context, url string) (*mkvIndex, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	head, err := fetchRange(ctx, client, url, 0, 16)
	if err != nil {
		return nil, err
	}
	switch {
	case len(head) >= 4 && binary.BigEndian.Uint32(head) == idEBML:
		return fetchMkvIndex(ctx, url)
	case len(head) >= 8 && isMp4Box(string(head[4:8])):
		return fetchMp4Index(ctx, client, url)
	}
	return nil, errors.New("no keyframe index for this container")
}

func isMp4Box(t string) bool {
	switch t {
	case "ftyp", "moov", "mdat", "free", "skip", "wide", "pnot":
		return true
	}
	return false
}

// mp4Boxes calls fn for every box in buf (size, type, body).
func mp4Boxes(buf []byte, fn func(typ string, body []byte)) {
	for pos := 0; pos+8 <= len(buf); {
		size := int64(binary.BigEndian.Uint32(buf[pos:]))
		typ := string(buf[pos+4 : pos+8])
		hdr := 8
		if size == 1 {
			if pos+16 > len(buf) {
				return
			}
			size = int64(binary.BigEndian.Uint64(buf[pos+8:]))
			hdr = 16
		} else if size == 0 {
			size = int64(len(buf) - pos)
		}
		if size < int64(hdr) || size > int64(len(buf)-pos) {
			return
		}
		fn(typ, buf[pos+hdr:pos+int(size)])
		pos += int(size)
	}
}

func fetchMp4Index(ctx context.Context, client *http.Client, url string) (*mkvIndex, error) {
	// walk the top-level boxes with small range requests until "moov" is found
	var moov []byte
	var off int64
	for i := 0; i < 64 && moov == nil; i++ {
		h, err := fetchRange(ctx, client, url, off, 16)
		if err != nil || len(h) < 8 {
			return nil, fmt.Errorf("moov not found: %v", err)
		}
		size := int64(binary.BigEndian.Uint32(h))
		typ := string(h[4:8])
		if size == 1 {
			if len(h) < 16 {
				return nil, errors.New("short box header")
			}
			size = int64(binary.BigEndian.Uint64(h[8:]))
		}
		if size < 8 {
			return nil, errors.New("moov not found (last box reached)")
		}
		if typ == "moov" {
			if size > mp4MoovLimit {
				return nil, fmt.Errorf("moov is too large (%d bytes)", size)
			}
			moov, err = fetchRange(ctx, client, url, off, size)
			if err != nil || int64(len(moov)) != size {
				return nil, fmt.Errorf("reading moov: %v", err)
			}
			break
		}
		off += size
	}
	if moov == nil {
		return nil, errors.New("moov not found")
	}
	return parseMoov(moov)
}

func parseMoov(moov []byte) (*mkvIndex, error) {
	var (
		movieScale uint32
		movieDur   float64
		found      *mkvIndex
	)
	mp4Boxes(moov, func(typ string, body []byte) {
		if typ != "moov" {
			return
		}
		mp4Boxes(body, func(typ string, b []byte) {
			switch typ {
			case "mvhd":
				if len(b) >= 20 {
					if b[0] == 1 && len(b) >= 32 {
						movieScale = binary.BigEndian.Uint32(b[20:])
						movieDur = float64(binary.BigEndian.Uint64(b[24:]))
					} else {
						movieScale = binary.BigEndian.Uint32(b[12:])
						movieDur = float64(binary.BigEndian.Uint32(b[16:]))
					}
				}
			case "trak":
				if found == nil {
					found = parseTrak(b, movieScale)
				}
			}
		})
	})
	if found == nil {
		return nil, errors.New("no usable video track in moov")
	}
	if movieScale > 0 && movieDur > 0 {
		found.duration = movieDur / float64(movieScale)
	}
	if found.duration <= 0 {
		found.duration = found.keyframes[len(found.keyframes)-1] + 10
	}
	return found, nil
}

// parseTrak returns the keyframe index of a video track, nil for any other track.
func parseTrak(trak []byte, movieScale uint32) *mkvIndex {
	var (
		handler    string
		mediaScale uint32
		mediaDur   float64
		stss, stts []byte
		ctts       []byte
		elst       []byte
	)
	mp4Boxes(trak, func(typ string, b []byte) {
		switch typ {
		case "edts":
			mp4Boxes(b, func(typ string, b []byte) {
				if typ == "elst" {
					elst = b
				}
			})
		case "mdia":
			mp4Boxes(b, func(typ string, b []byte) {
				switch typ {
				case "mdhd":
					if b[0] == 1 && len(b) >= 32 {
						mediaScale = binary.BigEndian.Uint32(b[20:])
						mediaDur = float64(binary.BigEndian.Uint64(b[24:]))
					} else if len(b) >= 20 {
						mediaScale = binary.BigEndian.Uint32(b[12:])
						mediaDur = float64(binary.BigEndian.Uint32(b[16:]))
					}
				case "hdlr":
					if len(b) >= 12 {
						handler = string(b[8:12])
					}
				case "minf":
					mp4Boxes(b, func(typ string, b []byte) {
						if typ != "stbl" {
							return
						}
						mp4Boxes(b, func(typ string, b []byte) {
							switch typ {
							case "stss":
								stss = b
							case "stts":
								stts = b
							case "ctts":
								ctts = b
							}
						})
					})
				}
			})
		}
	})
	if handler != "vide" || mediaScale == 0 || stss == nil || stts == nil || len(stss) < 8 || len(stts) < 8 {
		return nil
	}

	// presentation shift from the edit list: an empty edit delays the start, a media_time
	// skips the first part (that is how the B-frame delay is hidden)
	shift := 0.0
	if len(elst) >= 8 {
		n := int(binary.BigEndian.Uint32(elst[4:]))
		ver := elst[0]
		pos := 8
		for i := 0; i < n; i++ {
			var segDur uint64
			var mt int64
			if ver == 1 {
				if pos+20 > len(elst) {
					break
				}
				segDur = binary.BigEndian.Uint64(elst[pos:])
				mt = int64(binary.BigEndian.Uint64(elst[pos+8:]))
				pos += 20
			} else {
				if pos+12 > len(elst) {
					break
				}
				segDur = uint64(binary.BigEndian.Uint32(elst[pos:]))
				mt = int64(int32(binary.BigEndian.Uint32(elst[pos+4:])))
				pos += 12
			}
			if mt == -1 {
				if movieScale > 0 {
					shift += float64(segDur) / float64(movieScale)
				}
				continue
			}
			shift -= float64(mt) / float64(mediaScale)
			break
		}
	}

	// sync sample numbers (1-based, ascending)
	ns := int(binary.BigEndian.Uint32(stss[4:]))
	if ns < 3 || 8+4*ns > len(stss) {
		return nil
	}
	nt := int(binary.BigEndian.Uint32(stts[4:]))
	if 8+8*nt > len(stts) {
		return nil
	}
	type run struct{ count, val int64 }
	runs := func(b []byte, signed bool) []run {
		if len(b) < 8 {
			return nil
		}
		n := int(binary.BigEndian.Uint32(b[4:]))
		if 8+8*n > len(b) {
			n = (len(b) - 8) / 8
		}
		out := make([]run, n)
		for i := range out {
			c := int64(binary.BigEndian.Uint32(b[8+8*i:]))
			v := int64(binary.BigEndian.Uint32(b[12+8*i:]))
			if signed && b[0] == 1 {
				v = int64(int32(uint32(v)))
			}
			out[i] = run{c, v}
		}
		return out
	}
	tt := runs(stts, false)
	cc := runs(ctts, true)

	idx := &mkvIndex{}
	// walk the time-to-sample (and composition offset) runs along the sync samples
	var (
		ti, ci       int
		tLeft, cLeft int64
		sample       int64 = 1 // number of the sample at the current position
		dts          int64
	)
	if len(tt) > 0 {
		tLeft = tt[0].count
	}
	if len(cc) > 0 {
		cLeft = cc[0].count
	}
	for k := 0; k < ns; k++ {
		want := int64(binary.BigEndian.Uint32(stss[8+4*k:]))
		for sample < want {
			// advance one sample
			for tLeft == 0 && ti+1 < len(tt) {
				ti++
				tLeft = tt[ti].count
			}
			if tLeft == 0 {
				return nil
			}
			dts += tt[ti].val
			tLeft--
			for cLeft == 0 && ci+1 < len(cc) {
				ci++
				cLeft = cc[ci].count
			}
			if cLeft > 0 {
				cLeft--
			}
			sample++
		}
		off := int64(0)
		if len(cc) > 0 {
			for cLeft == 0 && ci+1 < len(cc) {
				ci++
				cLeft = cc[ci].count
			}
			if cLeft > 0 {
				off = cc[ci].val
			}
		}
		t := float64(dts+off)/float64(mediaScale) + shift
		if t < 0 {
			t = 0
		}
		idx.keyframes = append(idx.keyframes, t)
	}
	if len(idx.keyframes) < 3 {
		return nil
	}
	// the first keyframe is at the very start
	idx.keyframes[0] = 0
	idx.duration = mediaDur / float64(mediaScale)
	return idx
}
