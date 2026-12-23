// Package arrtest has fake Radarr and Sonarr servers for tests. They answer
// the calls the plugins make the way the real ones do, checked against the
// source of Radarr (develop) and Sonarr (main) in December 2026, and they fail
// a test that calls anything else.
package arrtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// Key is the API key the servers accept.
const Key = "secret-key"

// Quality profiles every server has.
const (
	ProfileHD  = 1 // up to 1080p
	ProfileUHD = 2 // only 2160p
	ProfileAny = 3 // both
)

// Folder is the root folder every server has.
const Folder = "/media"

// Command is an entry of the command list.
type Command struct {
	Name   string
	Body   map[string]any
	Queued time.Time
	// Manual: sent through the API, so it ignores release dates.
	Manual bool
}

// Download is an entry of the queue.
type Download struct {
	ID        string
	EntryID   int
	EpisodeID int
	Season    int
	Status    string // "downloading", "failed", ...
	State     string // tracked download state
	Size      int64
	Left      int64
}

// Service is what both servers have in common.
type Service struct {
	URL string

	t        testing.TB
	now      func() time.Time
	app      string
	mu       sync.Mutex
	server   *httptest.Server
	commands []Command
	queue    []Download
	writes   []string
	keepsOff bool

	intercept func(w http.ResponseWriter, r *http.Request) bool
	applied   func(write string) bool
}

// Intercept makes f see every request first. f answers one itself by returning
// true. nil ends it.
func (s *Service) Intercept(f func(w http.ResponseWriter, r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intercept = f
}

// Applied makes f hear of each write after it took effect and before it is
// answered. The answer is lost when f returns false. nil ends it.
func (s *Service) Applied(f func(write string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied = f
}

type handler func(r *http.Request, body map[string]any) (status int, answer any)

func (s *Service) start(t testing.TB, app string, now func() time.Time, routes map[string]handler) {
	s.t, s.app, s.now = t, app, now
	routes["GET /api/v3/system/status"] = func(*http.Request, map[string]any) (int, any) {
		return 200, map[string]any{"appName": s.app, "version": "6.0.0.1"}
	}
	routes["GET /api/v3/qualityprofile"] = func(*http.Request, map[string]any) (int, any) { return 200, profiles() }
	routes["GET /api/v3/rootfolder"] = func(*http.Request, map[string]any) (int, any) {
		return 200, []any{map[string]any{"id": 1, "path": Folder, "accessible": true, "freeSpace": int64(1) << 40}}
	}
	routes["GET /api/v3/tag"] = func(*http.Request, map[string]any) (int, any) {
		return 200, []any{map[string]any{"id": 7, "label": "silo"}}
	}
	routes["GET /api/v3/config/downloadclient"] = func(*http.Request, map[string]any) (int, any) {
		return 200, map[string]any{"autoRedownloadFailed": !s.keepsOff}
	}
	routes["GET /api/v3/command"] = func(*http.Request, map[string]any) (int, any) {
		out := []any{}
		for _, command := range s.commands {
			status := "completed" // each takes a minute and stays listed for five
			switch age := s.now().Sub(command.Queued); {
			case age < time.Minute:
				status = "started"
			case age > 6*time.Minute:
				continue
			}
			out = append(out, map[string]any{"name": command.Name, "status": status, "queued": command.Queued.UTC(), "body": command.Body})
		}
		return 200, out
	}
	mux := http.NewServeMux()
	for pattern, handle := range routes {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, handle) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s has no %s %s", app, r.Method, r.URL)
		http.NotFound(w, r)
	})
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		intercept := s.intercept
		s.mu.Unlock()
		if intercept != nil && intercept(w, r) {
			return
		}
		if r.Header.Get("X-Api-Key") != Key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	s.URL = s.server.URL
	t.Cleanup(s.server.Close)
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request, handle handler) {
	var body map[string]any
	if r.Method != http.MethodGet {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Errorf("%s %s: %v", r.Method, r.URL, err)
		}
	}
	s.mu.Lock()
	status, answer := handle(r, body)
	write := r.Method + " " + r.URL.Path
	if r.Method != http.MethodGet {
		s.writes = append(s.writes, write)
	}
	applied := s.applied
	s.mu.Unlock()
	if r.Method != http.MethodGet && status < 300 && applied != nil && !applied(write) {
		Drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer)
}

// Drop closes the connection without an answer.
func Drop(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// Move changes the server's address, as if it moved to another host.
func (s *Service) Move() {
	handler := s.server.Config.Handler
	s.server.Close()
	s.server = httptest.NewServer(handler)
	s.URL = s.server.URL
	s.t.Cleanup(s.server.Close)
}

// Writes returns the method and path of every write, refused ones included.
func (s *Service) Writes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

// Count returns how many of the writes are this one.
func (s *Service) Count(write string) int {
	n := 0
	for _, w := range s.Writes() {
		if w == write {
			n++
		}
	}
	return n
}

// Commands returns the searches so far as "name detail" strings.
func (s *Service) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, command := range s.commands {
		detail := command.Body["seasonNumber"]
		if detail == nil {
			detail = command.Body["episodeIds"]
		}
		if detail == nil {
			detail = command.Body["movieIds"]
		}
		if detail == nil {
			detail = "all"
		}
		out = append(out, fmt.Sprint(command.Name, " ", detail))
	}
	return out
}

// SetQueue replaces the queue.
func (s *Service) SetQueue(downloads ...Download) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = downloads
}

// StopRedownloads turns the service's search after a failed download off.
func (s *Service) StopRedownloads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keepsOff = true
}

// push queues a command unless the same one is waiting or running.
func (s *Service) push(name string, manual bool, body map[string]any) {
	same := func(c Command) bool {
		return c.Name == name && s.now().Sub(c.Queued) < time.Minute && fmt.Sprint(c.Body) == fmt.Sprint(body)
	}
	if !slices.ContainsFunc(s.commands, same) {
		s.commands = append(s.commands, Command{Name: name, Body: body, Queued: s.now(), Manual: manual})
	}
}

func (s *Service) queueAnswer(entry, season string, id int) []any {
	out := []any{}
	for i, d := range s.queue {
		if d.EntryID != id {
			continue
		}
		item := map[string]any{
			"id": i + 1, entry: d.EntryID, "title": d.ID, "downloadId": d.ID, "status": d.Status,
			"trackedDownloadStatus": "ok", "trackedDownloadState": d.State, "size": d.Size, "sizeleft": d.Left,
		}
		if season != "" {
			item[season], item["episodeId"] = d.Season, d.EpisodeID
		}
		out = append(out, item)
	}
	return out
}

// refusal is a failed validation as FluentValidation reports it.
func refusal(code, message string) (int, any) {
	return http.StatusBadRequest, []any{map[string]any{"propertyName": "", "errorMessage": message, "errorCode": code, "severity": "error"}}
}

func profiles() []any {
	quality := func(name string, resolution int, allowed bool) map[string]any {
		return map[string]any{"quality": map[string]any{"name": name, "resolution": resolution}, "items": []any{}, "allowed": allowed}
	}
	group := func(allowed bool, items ...any) map[string]any {
		return map[string]any{"name": "group", "items": items, "allowed": allowed}
	}
	profile := func(id int, name string, hd, uhd bool) map[string]any {
		return map[string]any{"id": id, "name": name, "items": []any{
			quality("Unknown", 0, false), quality("DVD", 0, hd), quality("HDTV-720p", 720, hd),
			// The switches of the qualities in a group do not count.
			group(hd, quality("WEBDL-1080p", 1080, true), quality("WEBRip-1080p", 1080, true)),
			group(uhd, quality("WEBDL-2160p", 2160, true)), quality("Bluray-2160p", 2160, uhd),
		}}
	}
	return []any{profile(ProfileHD, "HD-1080p", true, false), profile(ProfileUHD, "Ultra-HD", false, true), profile(ProfileAny, "Any", true, true)}
}

func num(v any) int {
	n, _ := v.(float64)
	return int(n)
}

func yes(v any) bool {
	b, _ := v.(bool)
	return b
}
