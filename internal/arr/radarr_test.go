package arr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSubmitMovieAddsLookupResult(t *testing.T) {
	qualityProfileID := 7
	var posted movieResource
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Api-Key"); got != "radarr-key" {
			t.Fatalf("X-Api-Key = %q, want radarr-key", got)
		}
		switch r.URL.Path {
		case "/api/v3/movie":
			if r.Method == http.MethodGet {
				if got := r.URL.Query().Get("tmdbId"); got != "550" {
					t.Fatalf("tmdbId = %q, want 550", got)
				}
				w.Write([]byte(`[]`))
				return
			}
			if r.Method == http.MethodPost {
				if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
					t.Fatalf("decode posted movie: %v", err)
				}
				w.Write([]byte(`{"id":42,"tmdbId":550}`))
				return
			}
		case "/api/v3/movie/lookup/tmdb":
			if got := r.URL.Query().Get("tmdbId"); got != "550" {
				t.Fatalf("lookup tmdbId = %q, want 550", got)
			}
			w.Write([]byte(`{"title":"Fight Club","tmdbId":550,"titleSlug":"fight-club"}`))
			return
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	result, err := client.SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
		Title:     "Fight Club",
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
		Options: map[string]any{
			"search_on_add": false,
		},
	})
	if err != nil {
		t.Fatalf("SubmitMovie returned error: %v", err)
	}
	if result.ExternalID != "42" || result.IntegrationKind != "radarr" {
		t.Fatalf("result = %+v, want radarr external id 42", result)
	}
	if posted.RootFolderPath != "/movies" || posted.QualityProfileID != qualityProfileID {
		t.Fatalf("posted movie = %+v, missing root folder/quality profile", posted)
	}
	if posted.AddOptions.SearchForMovie {
		t.Fatalf("searchForMovie = true, want false")
	}
}

func TestSubmitMovieAdoptsExistingMovie(t *testing.T) {
	qualityProfileID := 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v3/movie" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
		if got := r.URL.Query().Get("tmdbId"); got != "550" {
			t.Fatalf("tmdbId = %q, want 550", got)
		}
		_, _ = w.Write([]byte(`[{"id":42,"tmdbId":550,"qualityProfileId":99,"rootFolderPath":"/existing","monitored":true,"hasFile":true}]`))
	}))
	defer server.Close()

	result, err := NewRadarrClient(server.Client()).SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
	})
	if err != nil {
		t.Fatalf("SubmitMovie returned error: %v", err)
	}
	if result.ExternalID != "42" || result.ExternalStatus != "existing" {
		t.Fatalf("result = %+v, want adopted Radarr movie 42", result)
	}
}

func TestSubmitMovieFailsWhenPreflightFails(t *testing.T) {
	qualityProfileID := 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v3/movie" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	_, err := NewRadarrClient(server.Client()).SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		QualityProfileID: &qualityProfileID,
	})
	if err == nil {
		t.Fatal("expected preflight error")
	}
}

func TestSubmitMovieRecoversWhenConcurrentAddWins(t *testing.T) {
	qualityProfileID := 7
	lookupCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie":
			if r.Method == http.MethodGet {
				lookupCount++
				if lookupCount == 1 {
					w.Write([]byte(`[]`))
					return
				}
				w.Write([]byte(`[{"id":42,"tmdbId":550,"monitored":true,"qualityProfileId":7}]`))
				return
			}
			http.Error(w, "already added", http.StatusBadRequest)
		case "/api/v3/movie/lookup/tmdb":
			w.Write([]byte(`{"title":"Fight Club","tmdbId":550,"titleSlug":"fight-club"}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	result, err := NewRadarrClient(server.Client()).SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
	})
	if err != nil {
		t.Fatalf("SubmitMovie returned error: %v", err)
	}
	if result.ExternalID != "42" || lookupCount != 2 {
		t.Fatalf("result = %+v, lookups = %d; want movie 42 after two lookups", result, lookupCount)
	}
}

func TestSubmitMoviePreservesPostErrorWhenRecoveryFindsNothing(t *testing.T) {
	qualityProfileID := 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie":
			if r.Method == http.MethodGet {
				w.Write([]byte(`[]`))
				return
			}
			http.Error(w, "add failed", http.StatusInternalServerError)
		case "/api/v3/movie/lookup/tmdb":
			w.Write([]byte(`{"title":"Fight Club","tmdbId":550,"titleSlug":"fight-club"}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	_, err := NewRadarrClient(server.Client()).SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("error = %v, want original HTTP 500 error", err)
	}
}

func TestSubmitMovieRecoversFromEmptyAddResponse(t *testing.T) {
	qualityProfileID := 7
	lookupCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie/lookup/tmdb":
			w.Write([]byte(`{"title":"Fight Club","tmdbId":550,"titleSlug":"fight-club"}`))
		case "/api/v3/movie":
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				return
			}
			if r.Method == http.MethodGet {
				lookupCount++
				if got := r.URL.Query().Get("tmdbId"); got != "550" {
					t.Fatalf("tmdbId = %q, want 550", got)
				}
				if lookupCount == 1 {
					w.Write([]byte(`[]`))
					return
				}
				w.Write([]byte(`[{"id":99,"tmdbId":550,"title":"Fight Club","monitored":true,"qualityProfileId":7}]`))
				return
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	result, err := client.SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
		Title:     "Fight Club",
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
	})
	if err != nil {
		t.Fatalf("SubmitMovie returned error: %v", err)
	}
	if result.ExternalID != "99" {
		t.Fatalf("ExternalID = %q, want 99 (recovered after empty 201)", result.ExternalID)
	}
	if result.ExternalStatus != "queued" {
		t.Fatalf("ExternalStatus = %q, want queued", result.ExternalStatus)
	}
}

func TestSubmitMovieFallsBackWhenEmptyResponseAndLookupFails(t *testing.T) {
	qualityProfileID := 7
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/movie/lookup/tmdb":
			w.Write([]byte(`{"title":"Fight Club","tmdbId":550,"titleSlug":"fight-club"}`))
		case "/api/v3/movie":
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				return
			}
			if r.Method == http.MethodGet {
				w.Write([]byte(`[]`))
				return
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	result, err := client.SubmitMovie(context.Background(), Request{
		MediaType: MediaTypeMovie,
		TMDBID:    550,
		Title:     "Fight Club",
	}, Instance{
		Kind:             "radarr",
		BaseURL:          server.URL,
		APIKeyRef:        "radarr-key",
		RootFolder:       "/movies",
		QualityProfileID: &qualityProfileID,
	})
	if err != nil {
		t.Fatalf("SubmitMovie returned error: %v", err)
	}
	if result.ExternalStatus != "accepted_without_response" {
		t.Fatalf("ExternalStatus = %q, want accepted_without_response", result.ExternalStatus)
	}
}

func TestCheckMovieStatusReadsQueueDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Api-Key"); got != "radarr-key" {
			t.Fatalf("X-Api-Key = %q, want radarr-key", got)
		}
		if r.URL.Path != "/api/v3/queue/details" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("movieId"); got != "42" {
			t.Fatalf("movieId = %q, want 42", got)
		}
		w.Write([]byte(`[{"movieId":42,"status":"downloading","trackedDownloadState":"downloading"}]`))
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	status, err := client.CheckMovieStatus(context.Background(), Request{
		MediaType:  MediaTypeMovie,
		TMDBID:     550,
		ExternalID: "42",
	}, Instance{
		Kind:      "radarr",
		BaseURL:   server.URL,
		APIKeyRef: "radarr-key",
	})
	if err != nil {
		t.Fatalf("CheckMovieStatus returned error: %v", err)
	}
	if status.Status != StatusDownloading || status.ExternalStatus != "downloading/downloading" {
		t.Fatalf("status = %+v, want downloading", status)
	}
}

// A movie in the queue reports how far its download is.
func TestCheckMovieStatusReportsDownloadProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/queue/details" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`[{"id":9,"movieId":42,"status":"downloading","trackedDownloadStatus":"ok","trackedDownloadState":"downloading",
			"downloadId":"abc","size":2000000000.0,"sizeleft":500000000.0,"estimatedCompletionTime":"2026-09-28T12:10:00Z"}]`))
	}))
	defer server.Close()

	status, err := NewRadarrClient(server.Client()).CheckMovieStatus(context.Background(), Request{
		MediaType:  MediaTypeMovie,
		TMDBID:     550,
		ExternalID: "42",
	}, Instance{Kind: "radarr", BaseURL: server.URL, APIKeyRef: "radarr-key"})
	if err != nil {
		t.Fatalf("CheckMovieStatus returned error: %v", err)
	}
	want := time.Date(2026, 9, 28, 12, 10, 0, 0, time.UTC)
	got := status.Progress
	if status.Status != StatusDownloading || got == nil {
		t.Fatalf("status = %+v, want downloading with progress", status)
	}
	if got.Phase != PhaseDownloading || got.BytesTotal != 2000000000 || got.BytesLeft != 500000000 || got.Downloads != 1 {
		t.Fatalf("progress = %+v, want downloading 500000000/2000000000 left over 1 download", got)
	}
	if got.EstimatedCompletion == nil || !got.EstimatedCompletion.Equal(want) {
		t.Fatalf("estimated completion = %v, want %v", got.EstimatedCompletion, want)
	}
}

// A finished download Radarr cannot import stays in the queue, either as
// completed but still in the downloading state with a warning, or in the
// importBlocked state. That is an import that needs attention, not a download
// waiting to start, so the target stays downloading.
func TestCheckMovieStatusReportsDownloadAwaitingImportFix(t *testing.T) {
	cases := []struct {
		name  string
		state string
	}{
		{"completed but still downloading", "downloading"},
		{"import blocked", "importBlocked"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v3/queue/details" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(`[{"id":9,"movieId":42,"status":"completed","trackedDownloadStatus":"warning","trackedDownloadState":"` + tc.state + `",
					"statusMessages":[{"title":"Movie.2026.1080p","messages":["[C:\\downloads\\Movie.2026.1080p] is not a valid local path. You may need a Remote Path Mapping."]}],
					"downloadId":"abc","size":2000.0,"sizeleft":0.0}]`))
			}))
			defer server.Close()

			status, err := NewRadarrClient(server.Client()).CheckMovieStatus(context.Background(), Request{
				MediaType:  MediaTypeMovie,
				TMDBID:     550,
				ExternalID: "42",
			}, Instance{Kind: "radarr", BaseURL: server.URL, APIKeyRef: "radarr-key"})
			if err != nil {
				t.Fatalf("CheckMovieStatus returned error: %v", err)
			}
			got := status.Progress
			if status.Status != StatusDownloading || got == nil {
				t.Fatalf("status = %+v, want downloading with progress", status)
			}
			if got.Phase != PhaseImportBlocked || got.BytesTotal != 2000 || got.BytesLeft != 0 {
				t.Fatalf("progress = %+v, want import_blocked with 0/2000 left", got)
			}
		})
	}
}

// An imported movie is gone from the queue, so an empty queue plus hasFile is
// the only signal that the request was actually fulfilled.
func TestCheckMovieStatusCompletesWhenImported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/queue/details":
			w.Write([]byte(`[]`))
		case "/api/v3/movie/42":
			w.Write([]byte(`{"id":42,"hasFile":true}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	status, err := client.CheckMovieStatus(context.Background(), Request{
		MediaType:  MediaTypeMovie,
		TMDBID:     550,
		ExternalID: "42",
	}, Instance{
		Kind:      "radarr",
		BaseURL:   server.URL,
		APIKeyRef: "radarr-key",
	})
	if err != nil {
		t.Fatalf("CheckMovieStatus returned error: %v", err)
	}
	if status.Status != StatusCompleted || status.ExternalStatus != "imported" {
		t.Fatalf("status = %+v, want completed/imported", status)
	}
	if status.ExternalID != "42" {
		t.Fatalf("ExternalID = %q, want 42", status.ExternalID)
	}
}

// An empty queue with no file means nothing was grabbed yet — still queued.
func TestCheckMovieStatusStaysQueuedWithoutFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/queue/details":
			w.Write([]byte(`[]`))
		case "/api/v3/movie/42":
			w.Write([]byte(`{"id":42,"hasFile":false}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	status, err := client.CheckMovieStatus(context.Background(), Request{
		MediaType:  MediaTypeMovie,
		TMDBID:     550,
		ExternalID: "42",
	}, Instance{Kind: "radarr", BaseURL: server.URL, APIKeyRef: "radarr-key"})
	if err != nil {
		t.Fatalf("CheckMovieStatus returned error: %v", err)
	}
	if status.Status != StatusQueued || status.ExternalStatus != "not_in_queue" {
		t.Fatalf("status = %+v, want queued/not_in_queue", status)
	}
}

// A non-empty queue is authoritative; the movie record is not fetched at all.
func TestCheckMovieStatusSkipsMovieLookupWhileQueued(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/queue/details" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Write([]byte(`[{"movieId":42,"status":"queued"}]`))
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	status, err := client.CheckMovieStatus(context.Background(), Request{
		MediaType:  MediaTypeMovie,
		TMDBID:     550,
		ExternalID: "42",
	}, Instance{Kind: "radarr", BaseURL: server.URL, APIKeyRef: "radarr-key"})
	if err != nil {
		t.Fatalf("CheckMovieStatus returned error: %v", err)
	}
	if status.Status != StatusQueued {
		t.Fatalf("status = %+v, want queued", status)
	}
}

func TestListMovieIntegrationOptionsLoadsChoices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Api-Key"); got != "radarr-key" {
			t.Fatalf("X-Api-Key = %q, want radarr-key", got)
		}
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			w.Write([]byte(`[{"path":"/movies","freeSpace":123,"totalSpace":456,"accessible":true}]`))
		case "/api/v3/qualityprofile":
			w.Write([]byte(`[{"id":7,"name":"HD-1080p"}]`))
		case "/api/v3/tag":
			w.Write([]byte(`[{"id":2,"label":"requests"}]`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewRadarrClient(server.Client())
	options, err := client.ListMovieIntegrationOptions(context.Background(), Instance{
		Kind:      "radarr",
		BaseURL:   server.URL,
		APIKeyRef: "radarr-key",
	})
	if err != nil {
		t.Fatalf("ListMovieIntegrationOptions returned error: %v", err)
	}
	if options.Kind != "radarr" {
		t.Fatalf("kind = %q, want radarr", options.Kind)
	}
	if len(options.RootFolders) != 1 || options.RootFolders[0].Path != "/movies" {
		t.Fatalf("root folders = %+v, want /movies", options.RootFolders)
	}
	if len(options.QualityProfiles) != 1 || options.QualityProfiles[0].ID != 7 {
		t.Fatalf("quality profiles = %+v, want id 7", options.QualityProfiles)
	}
	if len(options.Tags) != 1 || options.Tags[0].ID != 2 {
		t.Fatalf("tags = %+v, want id 2", options.Tags)
	}
}

func TestReuseMovieEnablesMonitoring(t *testing.T) {
	for _, tc := range []struct {
		name    string
		monitor bool
		code    int
	}{{"enabled", true, 200}, {"disabled", false, 200}, {"refused", true, 403}} {
		t.Run(tc.name, func(t *testing.T) {
			var writes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v3/movie":
					_, _ = w.Write([]byte(`[{"id":42,"tmdbId":550,"qualityProfileId":99,"rootFolderPath":"/existing","monitored":false,"hasFile":false}]`))
				case "PUT /api/v3/movie/editor":
					writes++
					var editor map[string]any
					if err := json.NewDecoder(r.Body).Decode(&editor); err != nil || len(editor) != 2 || editor["monitored"] != true || !reflect.DeepEqual(editor["movieIds"], []any{float64(42)}) {
						t.Errorf("unexpected edit %v (%v)", editor, err)
					}
					w.WriteHeader(tc.code)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			profile := 7
			got, err := NewRadarrClient(server.Client()).SubmitMovie(t.Context(), Request{MediaType: MediaTypeMovie, TMDBID: 550}, Instance{BaseURL: server.URL, APIKeyRef: "key", QualityProfileID: &profile, Options: map[string]any{"monitored": tc.monitor, "search_on_add": false}})
			if (err != nil) != (tc.code != 200) || tc.monitor != (writes == 1) || err == nil && got.ExternalID != "42" {
				t.Fatalf("writes %d, result %+v, error %v", writes, got, err)
			}
		})
	}
}

func TestReuseMovieSearch(t *testing.T) {
	for _, tc := range []struct {
		name, queue, commands string
		search, warning       bool
	}{
		{name: "missing", queue: "[]", commands: `[{"name":"MoviesSearch","status":"completed","body":{"movieIds":[42]}},{"name":"MoviesSearch","status":"started","body":{"movieIds":[1]}}]`, search: true},
		{name: "downloading", queue: `[{"movieId":42,"status":"downloading"}]`},
		{name: "pending search", queue: "[]", commands: `[{"name":"MoviesSearch","status":"queued","body":{"movieIds":[1,42]}}]`},
		{name: "running search", queue: "[]", commands: `[{"name":"MoviesSearch","status":"started","body":{"movieIds":[42]}}]`},
		{name: "queue unavailable", warning: true},
		{name: "commands unavailable", queue: "[]", warning: true},
		{name: "lost command reply", queue: "[]", commands: "[]", search: true, warning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v3/movie":
					_, _ = w.Write([]byte(`[{"id":42,"tmdbId":550,"qualityProfileId":99,"rootFolderPath":"/existing","monitored":true,"hasFile":false}]`))
				case "GET /api/v3/queue/details":
					if r.URL.Query().Get("movieId") != "42" {
						t.Errorf("wrong queue %s", r.URL)
					}
					if tc.queue == "" {
						w.WriteHeader(503)
						return
					}
					_, _ = w.Write([]byte(tc.queue))
				case "GET /api/v3/command":
					if tc.commands == "" {
						w.WriteHeader(503)
						return
					}
					_, _ = w.Write([]byte(tc.commands))
				case "POST /api/v3/command":
					posts++
					var cmd map[string]any
					if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil || len(cmd) != 2 || cmd["name"] != "MoviesSearch" || !reflect.DeepEqual(cmd["movieIds"], []any{float64(42)}) {
						t.Errorf("unexpected command %v (%v)", cmd, err)
					}
					if tc.warning {
						w.WriteHeader(502)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			profile := 7
			got, err := NewRadarrClient(server.Client()).SubmitMovie(t.Context(), Request{MediaType: MediaTypeMovie, TMDBID: 550}, Instance{BaseURL: server.URL, APIKeyRef: "key", QualityProfileID: &profile})
			if err != nil || tc.search != (posts == 1) || got.ExternalID != "42" || (got.ExternalStatus == "existing_search_unconfirmed") != tc.warning {
				t.Fatalf("posts %d, result %+v, error %v", posts, got, err)
			}
		})
	}
}
