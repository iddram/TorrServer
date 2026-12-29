package ffhls

import (
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Several devices can watch at the same time. Every file of a torrent has its own
// session, the file number is part of its addresses:
//
//	/gst/{hash}/master.m3u8?index=3  ->  /gst/{hash}/f3/video.m3u8, f3/seg/00000.ts, ...
//
// A device (told apart by its IP address) watches one file of a torrent at a time.
// A session nobody watches any more is stopped.

// sessionKey identifies a session: one file of one torrent.
type sessionKey struct {
	hash  string
	index int
}

// clientID names the device a request came from.
func clientID(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return "local" // 127.0.0.1 and ::1 are the same computer
	}
	return host
}

// Serve answers everything below /gst/{hash}/; name is the path after the hash.
func (m *Manager) Serve(w http.ResponseWriter, r *http.Request, hash, name string) {
	name = strings.TrimPrefix(name, "/")
	switch name {
	case "master.m3u8":
		m.master(w, r, hash)
		return
	case "heartbeat": // the player only checks that the server is there
		w.WriteHeader(http.StatusOK)
		return
	}
	m.logReq(r)
	file, rest, _ := strings.Cut(name, "/")
	index, err := strconv.Atoi(strings.TrimPrefix(file, "f"))
	if err != nil || !strings.HasPrefix(file, "f") {
		http.NotFound(w, r)
		return
	}
	s := m.lookup(hash, index)
	if s == nil {
		http.NotFound(w, r)
		return
	}
	s.watchedBy(clientID(r))
	switch {
	case rest == "video.m3u8":
		s.serveVideo(w, r)
	case strings.HasPrefix(rest, "audio/"):
		m.serveAudio(w, r, s, strings.TrimPrefix(rest, "audio/"))
	case strings.HasPrefix(rest, "subs/"):
		m.serveSub(w, r, s, strings.TrimPrefix(rest, "subs/"))
	default:
		m.serveFile(w, r, s, rest)
	}
}

func (s *session) watchedBy(client string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewers == nil {
		s.viewers = map[string]bool{}
	}
	s.viewers[client] = true
}

// forget removes client and reports whether it was the only viewer.
func (s *session) forget(client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.viewers[client] {
		return false
	}
	delete(s.viewers, client)
	return len(s.viewers) == 0
}

func (s *session) viewerList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []string{}
	for c := range s.viewers {
		list = append(list, c)
	}
	sort.Strings(list)
	return list
}

// release takes client off the sessions of a torrent (all but file keep) and stops
// those nobody else watches.
func (m *Manager) release(hash, client string, keep int) {
	var unused []*session
	m.mu.Lock()
	for k, s := range m.sessions {
		if k.hash == hash && k.index != keep && s.forget(client) {
			delete(m.sessions, k)
			unused = append(unused, s)
		}
	}
	m.mu.Unlock()
	for _, s := range unused {
		s.stop()
	}
}

// makeRoom stops the longest idle sessions until one more may be started.
func (m *Manager) makeRoom() {
	for {
		var oldest *session
		var oldestUse time.Time
		m.mu.Lock()
		if len(m.sessions) < m.cfg.MaxSessions {
			m.mu.Unlock()
			return
		}
		for _, s := range m.sessions {
			s.mu.Lock()
			used := s.lastUsed
			s.mu.Unlock()
			if oldest == nil || used.Before(oldestUse) {
				oldest, oldestUse = s, used
			}
		}
		m.mu.Unlock()
		log.Printf("ffhls: %d viewings at once is the limit, closing the longest idle one (%s index=%d)",
			m.cfg.MaxSessions, oldest.hash, oldest.index)
		m.drop(oldest)
	}
}

// drop stops one session.
func (m *Manager) drop(s *session) {
	k := sessionKey{s.hash, s.index}
	m.mu.Lock()
	if m.sessions[k] == s {
		delete(m.sessions, k)
	}
	m.mu.Unlock()
	s.stop()
}

// prefixURIs puts the folder of a file in front of every address in a playlist.
func prefixURIs(playlist []byte, prefix string) []byte {
	lines := strings.Split(string(playlist), "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "#"):
			lines[i] = strings.Replace(l, `URI="`, `URI="`+prefix, 1)
		case strings.TrimSpace(l) != "":
			lines[i] = prefix + l
		}
	}
	return []byte(strings.Join(lines, "\n"))
}
