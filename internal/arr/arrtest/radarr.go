package arrtest

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

// Movie is a movie in the fake Radarr, or one it can look up.
type Movie struct {
	ID         int
	TMDBID     int
	Title      string
	Profile    int
	Folder     string
	Tags       []int
	Monitored  bool
	Resolution int // of its file; 0 for none
	Release    time.Time
	Japanese   bool // an animated movie in Japanese
}

// Radarr is a fake Radarr.
type Radarr struct {
	Service
	known   map[int]Movie
	movies  map[int]*Movie // by TMDB ID
	nextID  int
	Payload map[string]any // of the last add
}

// NewRadarr starts a Radarr that can look up the given movies.
func NewRadarr(t testing.TB, now func() time.Time, known ...Movie) *Radarr {
	r := &Radarr{known: map[int]Movie{}, movies: map[int]*Movie{}, nextID: 100}
	for _, movie := range known {
		r.known[movie.TMDBID] = movie
	}
	r.start(t, "Radarr", now, map[string]handler{
		"GET /api/v3/movie": func(req *http.Request, _ map[string]any) (int, any) {
			movie := r.movies[queryInt(req, "tmdbId")]
			if movie == nil {
				return 200, []any{}
			}
			return 200, []any{r.resource(movie)}
		},
		"GET /api/v3/movie/lookup/tmdb": func(req *http.Request, _ map[string]any) (int, any) {
			id := queryInt(req, "tmdbId")
			movie, ok := r.known[id]
			if !ok {
				return 500, map[string]any{"message": "Movie with tmdbId " + strconv.Itoa(id) + " was not found, it may have been removed from TMDb."}
			}
			out := r.resource(&movie)
			delete(out, "id")
			return 200, out
		},
		"POST /api/v3/movie":       func(_ *http.Request, body map[string]any) (int, any) { return r.add(body) },
		"PUT /api/v3/movie/editor": func(_ *http.Request, body map[string]any) (int, any) { return r.edit(body) },
		"GET /api/v3/queue/details": func(req *http.Request, _ map[string]any) (int, any) {
			return 200, r.queueAnswer("movieId", "", queryInt(req, "movieId"))
		},
		"POST /api/v3/command": func(_ *http.Request, body map[string]any) (int, any) {
			if body["name"] != "MoviesSearch" {
				t.Errorf("unexpected command %v", body)
			}
			r.push("MoviesSearch", true, map[string]any{"movieIds": body["movieIds"]})
			return 201, map[string]any{"id": 1}
		},
	})
	return r
}

func (r *Radarr) available(m *Movie) bool { return !m.Release.After(r.now()) }

func (r *Radarr) resource(m *Movie) map[string]any {
	out := map[string]any{
		"id": m.ID, "tmdbId": m.TMDBID, "title": m.Title, "titleSlug": strconv.Itoa(m.TMDBID), "qualityProfileId": m.Profile, "rootFolderPath": m.Folder,
		"monitored": m.Monitored, "hasFile": m.Resolution > 0, "isAvailable": r.available(m), "minimumAvailability": "released",
		"digitalRelease": m.Release, "genres": []string{"Drama"}, "originalLanguage": map[string]any{"id": 1, "name": "English"}, "tags": m.Tags,
	}
	if m.Japanese {
		out["genres"], out["originalLanguage"] = []string{"Animation"}, map[string]any{"id": 8, "name": "Japanese"}
	}
	if m.Resolution > 0 {
		out["movieFile"] = map[string]any{"quality": map[string]any{"quality": map[string]any{"resolution": m.Resolution}}}
	}
	return out
}

func (r *Radarr) add(body map[string]any) (int, any) {
	r.Payload = body
	id := num(body["tmdbId"])
	switch {
	case r.movies[id] != nil:
		return refusal("MovieExistsValidator", "This movie has already been added")
	case num(body["qualityProfileId"]) < 1 || num(body["qualityProfileId"]) > ProfileAny:
		return refusal("QualityProfileExistsValidator", "Quality Profile does not exist")
	case body["rootFolderPath"] == "/gone":
		return refusal("RootFolderExistsValidator", "Root folder '/gone' does not exist")
	}
	movie := r.known[id]
	r.nextID++
	movie.ID, movie.Profile, movie.Folder, movie.Monitored = r.nextID, num(body["qualityProfileId"]), body["rootFolderPath"].(string), yes(body["monitored"])
	for _, tag := range list(body["tags"]) {
		movie.Tags = append(movie.Tags, num(tag))
	}
	r.movies[id] = &movie
	options, _ := body["addOptions"].(map[string]any)
	// Radarr's own search after an add keeps to the release date.
	if yes(options["searchForMovie"]) && movie.Monitored && r.available(&movie) {
		r.push("MoviesSearch", false, map[string]any{"movieIds": []int{movie.ID}})
	}
	return 201, r.resource(&movie)
}

func (r *Radarr) edit(body map[string]any) (int, any) {
	for _, id := range list(body["movieIds"]) {
		for _, movie := range r.movies {
			if monitored, ok := body["monitored"].(bool); ok && movie.ID == num(id) {
				movie.Monitored = monitored
			}
		}
	}
	return 200, []any{}
}

// Put stores a movie without a request, as someone using Radarr would.
func (r *Radarr) Put(movie Movie) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if movie.ID == 0 {
		r.nextID++
		movie.ID = r.nextID
	}
	r.movies[movie.TMDBID] = &movie
}

// Change edits a stored movie.
func (r *Radarr) Change(tmdbID int, change func(*Movie)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r.movies[tmdbID])
}

// Delete removes a movie.
func (r *Radarr) Delete(tmdbID int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.movies, tmdbID)
}

// Movie returns a stored movie, or nil.
func (r *Radarr) Movie(tmdbID int) *Movie {
	r.mu.Lock()
	defer r.mu.Unlock()
	if movie := r.movies[tmdbID]; movie != nil {
		out := *movie
		return &out
	}
	return nil
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}
