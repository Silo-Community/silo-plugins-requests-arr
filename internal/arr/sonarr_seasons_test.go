package arr

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// fakeSeason is one season of a fake Sonarr series. Files counts the aired
// episodes on disk; every episode counts as aired.
type fakeSeason struct {
	Number    int
	Monitored bool
	Episodes  int
	Files     int
	// FirstAired dates the season's first episode (YYYY-MM-DD); the rest air
	// weekly after it. Empty leaves the episodes undated.
	FirstAired string
}

type fakeEpisode struct {
	ID        int
	Season    int
	Number    int
	Monitored bool
	AirDate   string
}

// fakeSonarr is a small stateful Sonarr v4 for season requests: it applies
// adds, series updates and episode monitoring the way Sonarr does, and records
// what the plugin sent.
type fakeSonarr struct {
	status string
	t      *testing.T
	mu     sync.Mutex

	tvdbID          int
	seriesID        int // 0 until the series exists
	monitored       bool
	monitorNewItems string
	seasons         []fakeSeason
	episodes        []fakeEpisode
	queue           string
	// downloadClientConfig answers GET /api/v3/config/downloadclient.
	downloadClientConfig string
	// refreshPolls is how many series reads after an add still show its
	// addOptions, the way Sonarr keeps them until its refresh, disk scan and
	// add handling of a new series end. Until then episode reads answer
	// empty.
	refreshPolls int
	addWait      time.Duration

	posted       map[string]any
	configReads  int
	puts         []map[string]any
	monitorCalls [][]int
	commands     []map[string]any
}

// newFakeSonarr describes a series with the given seasons. exists controls
// whether Sonarr already has it; lookup always offers it with every season
// monitored, as Sonarr's lookup does.
func newFakeSonarr(t *testing.T, exists bool, seasons ...fakeSeason) *fakeSonarr {
	f := &fakeSonarr{
		t: t, tvdbID: 121361, seasons: seasons, monitored: true, monitorNewItems: "all", queue: `[]`,
		downloadClientConfig: `{"autoRedownloadFailed":true}`,
	}
	if exists {
		f.seriesID = 24
		f.resetEpisodes()
	}
	return f
}

// resetEpisodes creates each season's episodes, monitored with their season.
func (f *fakeSonarr) resetEpisodes() {
	f.episodes = nil
	id := 100
	for _, s := range f.seasons {
		first, _ := time.Parse(time.DateOnly, s.FirstAired)
		for n := range s.Episodes {
			id++
			e := fakeEpisode{ID: id, Season: s.Number, Number: n + 1, Monitored: s.Monitored}
			if s.FirstAired != "" {
				e.AirDate = first.AddDate(0, 0, 7*n).Format(time.DateOnly)
			}
			f.episodes = append(f.episodes, e)
		}
	}
}

// statistics mirrors Sonarr: episodeCount counts monitored episodes and
// episodes with a file.
func (f *fakeSonarr) statistics(s fakeSeason) map[string]any {
	monitored := 0
	for _, e := range f.episodes {
		if e.Season == s.Number && e.Monitored {
			monitored++
		}
	}
	count := max(monitored, s.Files)
	return map[string]any{"episodeCount": count, "episodeFileCount": s.Files}
}

func (f *fakeSonarr) seriesJSON() map[string]any {
	var seasons []any
	for _, s := range f.seasons {
		seasons = append(seasons, map[string]any{
			"seasonNumber": s.Number, "monitored": s.Monitored, "statistics": f.statistics(s),
		})
	}
	series := map[string]any{
		"id": f.seriesID, "tvdbId": f.tvdbID, "title": "Game of Thrones", "monitored": f.monitored, "status": f.status,
		"seasons": seasons,
		// Fields the plugin does not model must survive a read-modify-write.
		"path": "/tv/Game of Thrones", "qualityProfileId": 7, "monitorNewItems": f.monitorNewItems,
	}
	if f.posted != nil {
		series["qualityProfileId"] = f.posted["qualityProfileId"]
	}
	if f.refreshPolls > 0 {
		series["addOptions"] = map[string]any{"searchForMissingEpisodes": false}
	}
	return series
}

func (f *fakeSonarr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	write := func(v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			f.t.Errorf("encode: %v", err)
		}
	}
	decode := func() map[string]any {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Fatalf("decode %s %s: %v", r.Method, r.URL.Path, err)
		}
		return body
	}
	seriesPath := "/api/v3/series/" + strconv.Itoa(f.seriesID)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series":
		if f.seriesID == 0 {
			write([]any{})
			return
		}
		write([]any{f.seriesJSON()})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
		var seasons []any
		for _, s := range f.seasons {
			seasons = append(seasons, map[string]any{"seasonNumber": s.Number, "monitored": s.Number > 0})
		}
		write([]any{map[string]any{"title": "Game of Thrones", "tvdbId": f.tvdbID, "titleSlug": "game-of-thrones", "seasons": seasons, "monitorNewItems": "all"}})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
		f.posted = decode()
		f.seriesID = 24
		monitoredSeasons := map[int]bool{}
		if seasons, ok := f.posted["seasons"].([]any); ok {
			for _, entry := range seasons {
				s := entry.(map[string]any)
				monitoredSeasons[int(s["seasonNumber"].(float64))] = s["monitored"].(bool)
			}
		}
		for i := range f.seasons {
			f.seasons[i].Monitored = monitoredSeasons[f.seasons[i].Number]
		}
		f.resetEpisodes()
		write(map[string]any{"id": f.seriesID, "tvdbId": f.tvdbID})
	case r.Method == http.MethodGet && f.seriesID != 0 && r.URL.Path == seriesPath:
		write(f.seriesJSON())
		if f.refreshPolls > 0 {
			f.refreshPolls--
		}
	case r.Method == http.MethodPut && f.seriesID != 0 && r.URL.Path == seriesPath:
		body := decode()
		f.puts = append(f.puts, body)
		f.monitored = body["monitored"].(bool)
		for _, entry := range body["seasons"].([]any) {
			s := entry.(map[string]any)
			n, monitored := int(s["seasonNumber"].(float64)), s["monitored"].(bool)
			for i := range f.seasons {
				if f.seasons[i].Number != n || f.seasons[i].Monitored == monitored {
					continue
				}
				// Sonarr sets every episode of a season whose flag changes.
				f.seasons[i].Monitored = monitored
				for j := range f.episodes {
					if f.episodes[j].Season == n {
						f.episodes[j].Monitored = monitored
					}
				}
			}
		}
		w.WriteHeader(http.StatusAccepted)
		write(f.seriesJSON())
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/episode":
		if got := r.URL.Query().Get("seriesId"); got != strconv.Itoa(f.seriesID) {
			f.t.Fatalf("episode seriesId = %q", got)
		}
		// The episode list of a series with 1,000+ episodes is larger than
		// the plugin can read in one response, so reads name a season.
		season := r.URL.Query().Get("seasonNumber")
		if season == "" {
			f.t.Fatalf("episode read without seasonNumber: %s", r.URL.String())
		}
		out := []any{}
		if f.refreshPolls > 0 {
			write(out)
			return
		}
		files := 0
		for _, s := range f.seasons {
			if season == strconv.Itoa(s.Number) {
				files = s.Files
			}
		}
		for _, e := range f.episodes {
			if season == strconv.Itoa(e.Season) {
				episode := map[string]any{"id": e.ID, "seasonNumber": e.Season, "episodeNumber": e.Number, "monitored": e.Monitored, "hasFile": e.Number <= files}
				if e.AirDate != "" {
					episode["airDate"] = e.AirDate
				}
				out = append(out, episode)
			}
		}
		write(out)
	case r.Method == http.MethodPut && r.URL.Path == "/api/v3/episode/monitor":
		body := decode()
		var ids []int
		for _, id := range body["episodeIds"].([]any) {
			ids = append(ids, int(id.(float64)))
		}
		f.monitorCalls = append(f.monitorCalls, ids)
		for j := range f.episodes {
			if slices.Contains(ids, f.episodes[j].ID) {
				f.episodes[j].Monitored = body["monitored"].(bool)
			}
		}
		w.WriteHeader(http.StatusAccepted)
		write([]any{})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/command":
		write([]any{})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v3/command":
		f.commands = append(f.commands, decode())
		w.WriteHeader(http.StatusCreated)
		write(map[string]any{"id": len(f.commands), "status": "queued"})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/queue/details":
		_, _ = w.Write([]byte(f.queue))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v3/config/downloadclient":
		f.configReads++
		_, _ = w.Write([]byte(f.downloadClientConfig))
	default:
		f.t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
	}
}

// searchedSeasons lists the seasons the plugin asked Sonarr to search.
func (f *fakeSonarr) searchedSeasons() []int {
	var out []int
	for _, c := range f.commands {
		if c["name"] == "EpisodeSearch" {
			for _, id := range episodeIDs(c) {
				i := slices.IndexFunc(f.episodes, func(e fakeEpisode) bool { return e.ID == id })
				if i < 0 {
					f.t.Fatalf("unknown episode %d", id)
				}
				out = append(out, f.episodes[i].Season)
			}
			continue
		}
		if c["name"] != "SeasonSearch" || int(c["seriesId"].(float64)) != f.seriesID {
			f.t.Fatalf("unexpected command %v", c)
		}
		out = append(out, int(c["seasonNumber"].(float64)))
	}
	return slices.Compact(out)
}

func (f *fakeSonarr) seasonMonitored() map[int]bool {
	out := map[int]bool{}
	for _, s := range f.seasons {
		out[s.Number] = s.Monitored
	}
	return out
}

func (f *fakeSonarr) submit(t *testing.T, seasons []int, options map[string]any) FulfillmentResult {
	t.Helper()
	return f.submitRequest(t, Request{Seasons: seasons}, options)
}

// submitRequest submits req for the fake's series.
func (f *fakeSonarr) submitRequest(t *testing.T, req Request, options map[string]any) FulfillmentResult {
	t.Helper()
	server := httptest.NewServer(sonarrV4(f.ServeHTTP))
	defer server.Close()
	result, err := f.submitWith(server, req, options)
	if err != nil {
		t.Fatalf("SubmitSeries returned error: %v", err)
	}
	if result.ExternalID != "24" {
		t.Fatalf("result = %+v, want Sonarr series 24", result)
	}
	return result
}

// submitWith submits req to the fake behind server, polling for Sonarr to
// finish adding a new series every millisecond.
func (f *fakeSonarr) submitWith(server *httptest.Server, req Request, options map[string]any) (FulfillmentResult, error) {
	return f.submitWithContext(context.Background(), server, req, options)
}

func (f *fakeSonarr) submitWithContext(ctx context.Context, server *httptest.Server, req Request, options map[string]any) (FulfillmentResult, error) {
	qualityProfileID := 3
	tvdbID := f.tvdbID
	req.MediaType, req.TVDBID, req.Title = MediaTypeSeries, &tvdbID, "Game of Thrones"
	client := NewSonarrClient(server.Client())
	client.addPoll = time.Millisecond
	client.addWait = f.addWait
	return client.SubmitSeries(ctx, req, Instance{
		Kind:             "sonarr",
		BaseURL:          server.URL,
		APIKeyRef:        "sonarr-key",
		RootFolder:       "/series",
		QualityProfileID: &qualityProfileID,
		Options:          options,
	})
}

func fourSeasons() []fakeSeason {
	return []fakeSeason{
		{Number: 0, Episodes: 2},
		{Number: 1, Episodes: 10},
		{Number: 2, Episodes: 10},
		{Number: 3, Episodes: 10},
	}
}

// A new series requested for some seasons is added with only those seasons
// monitored, whatever the connection's monitor policy, and Sonarr's add-time
// search then covers just them.
func TestSubmitSeriesWithSeasonsMonitorsOnlyRequestedSeasons(t *testing.T) {
	f := newFakeSonarr(t, false, fourSeasons()...)
	f.submit(t, []int{0, 2}, map[string]any{"monitor": "all", "search_on_add": true})

	var seasons []map[string]any
	for _, entry := range f.posted["seasons"].([]any) {
		seasons = append(seasons, entry.(map[string]any))
	}
	want := map[int]bool{0: true, 1: false, 2: true, 3: false}
	if len(seasons) != len(want) {
		t.Fatalf("posted seasons = %v, want all four", seasons)
	}
	for _, s := range seasons {
		n := int(s["seasonNumber"].(float64))
		if s["monitored"] != want[n] {
			t.Errorf("season %d monitored = %v, want %v", n, s["monitored"], want[n])
		}
		if _, ok := s["statistics"]; ok {
			t.Errorf("season %d carries statistics in the add payload", n)
		}
	}
	addOptions := f.posted["addOptions"].(map[string]any)
	if _, ok := addOptions["monitor"]; ok {
		t.Fatalf("addOptions.monitor = %v; a season request must leave it unset so Sonarr keeps the season flags", addOptions["monitor"])
	}
	if addOptions["searchForMissingEpisodes"] != true {
		t.Fatalf("addOptions.searchForMissingEpisodes = %v, want true", addOptions["searchForMissingEpisodes"])
	}
	if f.posted["monitorNewItems"] != "none" || f.posted["monitored"] != true {
		t.Fatalf("monitorNewItems = %v, monitored = %v; want none, true", f.posted["monitorNewItems"], f.posted["monitored"])
	}
	if len(f.commands) != 0 {
		t.Fatalf("commands = %v; the add searches, no separate search wanted", f.commands)
	}
}

// Adding seasons to a series Sonarr already has monitors them, episodes
// included, searches them, and leaves the other seasons alone.
func TestSubmitSeriesWithSeasonsExtendsExistingSeries(t *testing.T) {
	f := newFakeSonarr(t, true,
		fakeSeason{Number: 0, Episodes: 2},
		fakeSeason{Number: 1, Monitored: true, Episodes: 10, Files: 10},
		fakeSeason{Number: 2, Episodes: 10, FirstAired: "2020-05-01"},
		fakeSeason{Number: 3, Monitored: true, Episodes: 10, Files: 2, FirstAired: "2020-06-01"},
		fakeSeason{Number: 4, Monitored: true, Episodes: 10},
	)
	// A "future" policy left season 3's aired episodes unmonitored.
	for i := range f.episodes {
		if f.episodes[i].Season == 3 && i%2 == 0 {
			f.episodes[i].Monitored = false
		}
	}
	f.queue = `[{"seriesId":24,"episodeId":115}]`
	f.submit(t, []int{2, 3}, map[string]any{"search_on_add": true})

	if len(f.puts) != 1 {
		t.Fatalf("series updates = %d, want 1", len(f.puts))
	}
	put := f.puts[0]
	if put["path"] != "/tv/Game of Thrones" || put["qualityProfileId"] != float64(7) || put["monitorNewItems"] != "all" {
		t.Fatalf("series update dropped fields it does not own: %v", put)
	}
	want := map[int]bool{0: false, 1: true, 2: true, 3: true, 4: true}
	if got := f.seasonMonitored(); !maps.Equal(got, want) {
		t.Fatalf("season monitored = %v, want %v", got, want)
	}
	for _, e := range f.episodes {
		if (e.Season == 2 || e.Season == 3) && !e.Monitored {
			t.Fatalf("episode %d of season %d left unmonitored", e.ID, e.Season)
		}
	}
	if len(f.monitorCalls) != 1 || len(f.monitorCalls[0]) != 5 {
		t.Fatalf("episode monitor calls = %v, want season 3's five unmonitored episodes", f.monitorCalls)
	}
	if len(f.commands) != 1 || f.commands[0]["name"] != "EpisodeSearch" || !slices.Equal(episodeIDs(f.commands[0]), []int{113, 114, 116, 117, 118, 119, 120, 121, 122, 125, 126, 127, 128, 129, 130, 131, 132}) {
		t.Fatalf("wanted only missing episodes outside queue, got %v", f.commands)
	}
}

// Repeating a season request changes nothing more and searches only a season
// that is still missing episodes.
func TestSubmitSeriesWithSeasonsConvergesOnRepeat(t *testing.T) {
	f := newFakeSonarr(t, false, fourSeasons()...)
	f.seasons[2].FirstAired = "2020-02-01"
	f.submit(t, []int{1, 2}, map[string]any{"search_on_add": true})
	if f.posted == nil {
		t.Fatal("first request did not add the series")
	}
	f.seasons[1].Files = 10 // season 1 finished downloading
	f.posted = nil

	f.submit(t, []int{1, 2}, map[string]any{"search_on_add": true})
	if f.posted != nil || len(f.puts) != 0 || len(f.monitorCalls) != 0 {
		t.Fatalf("repeat changed the series: posted=%v puts=%d monitor calls=%v", f.posted, len(f.puts), f.monitorCalls)
	}
	if got := f.searchedSeasons(); !slices.Equal(got, []int{2}) {
		t.Fatalf("searched seasons = %v, want only the incomplete season 2", got)
	}
	if got, want := f.seasonMonitored(), map[int]bool{0: false, 1: true, 2: true, 3: false}; !maps.Equal(got, want) {
		t.Fatalf("season monitored = %v, want %v", got, want)
	}
}

// With search on add off, seasons are monitored but not searched.
func TestSubmitSeriesWithSeasonsHonoursSearchOnAdd(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 5}, fakeSeason{Number: 2, Episodes: 5})
	f.submit(t, []int{2}, map[string]any{"search_on_add": false})
	if !f.seasonMonitored()[2] {
		t.Fatal("season 2 not monitored")
	}
	if len(f.commands) != 0 {
		t.Fatalf("commands = %v, want none with search on add off", f.commands)
	}
}

func TestSubmitSeriesWholeSeriesPolicy(t *testing.T) {
	f := newFakeSonarr(t, false, fourSeasons()...)
	f.submit(t, nil, map[string]any{"monitor": "lastSeason"})
	addOptions := f.posted["addOptions"].(map[string]any)
	if addOptions["monitor"] != "lastSeason" {
		t.Fatalf("addOptions.monitor = %v, want lastSeason", addOptions["monitor"])
	}
	if _, ok := f.posted["seasons"]; ok {
		t.Fatalf("whole-series add sent seasons %v", f.posted["seasons"])
	}
	if _, ok := f.posted["monitorNewItems"]; ok {
		t.Fatalf("whole-series add sent monitorNewItems %v", f.posted["monitorNewItems"])
	}

	existing := newFakeSonarr(t, true, fourSeasons()...)
	existing.monitored = false
	result := existing.submit(t, nil, map[string]any{"monitor": "lastSeason", "search_on_add": false})
	if result.ExternalStatus != "existing" || !existing.monitored || !maps.Equal(existing.seasonMonitored(), map[int]bool{0: false, 1: false, 2: false, 3: true}) || len(existing.commands) != 0 {
		t.Fatalf("whole series adoption: %+v, monitoring %v, searches %v", result, existing.seasonMonitored(), existing.commands)
	}
}

func TestReuseUpcomingSeries(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1})
	f.monitored = false
	f.monitorNewItems = "none"
	f.status = "upcoming"
	f.submit(t, nil, map[string]any{"monitor": "future"})
	if !f.monitored || len(f.puts) != 1 || f.puts[0]["monitorNewItems"] != "all" || !f.seasons[0].Monitored || len(f.commands) > 0 {
		t.Fatalf("upcoming series: %+v commands %v", f.puts, f.commands)
	}
}

func TestReuseSeriesPolicy(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		policy string
		want   []int
		search []int
	}{
		{"all", []int{102, 103, 104, 105, 106}, []int{102, 103, 104}},
		{"firstSeason", []int{102, 103}, []int{102, 103}},
		{"lastSeason", []int{104, 105, 106}, []int{104}},
		{"pilot", []int{102}, []int{102}},
		{"future", []int{105, 106}, nil},
		{"recent", []int{103, 104, 105, 106}, []int{103, 104}},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			f := newFakeSonarr(t, true, fakeSeason{Number: 0, Episodes: 1}, fakeSeason{Number: 2, Episodes: 2}, fakeSeason{Number: 4, Episodes: 3})
			f.monitored = false
			for i, days := range []int{-10, -95, -85, -1, 1} {
				f.episodes[i].AirDate = now.AddDate(0, 0, days).Format(time.DateOnly)
			}
			result := f.submit(t, nil, map[string]any{"monitor": tc.policy})
			var monitored []int
			for _, e := range f.episodes {
				if e.Monitored {
					monitored = append(monitored, e.ID)
				}
			}
			if result.ExternalStatus != "existing" || !f.monitored || !slices.Equal(monitored, tc.want) {
				t.Fatalf("got %+v monitored %v, want %v", result, monitored, tc.want)
			}
			var searched []int
			for _, cmd := range f.commands {
				if cmd["name"] != "EpisodeSearch" {
					t.Fatalf("broad search %v", cmd)
				}
				searched = append(searched, episodeIDs(cmd)...)
			}
			if !slices.Equal(searched, tc.search) {
				t.Fatalf("search %v want %v", searched, tc.search)
			}
		})
	}
}

// A request for seasons Sonarr does not know yet fails instead of adding a
// series that would acquire nothing.
func TestSubmitSeriesWithUnknownSeasonsFails(t *testing.T) {
	for _, exists := range []bool{false, true} {
		f := newFakeSonarr(t, exists, fakeSeason{Number: 1, Episodes: 5})
		server := httptest.NewServer(sonarrV4(f.ServeHTTP))
		qualityProfileID := 3
		tvdbID := f.tvdbID
		_, err := NewSonarrClient(server.Client()).SubmitSeries(context.Background(), Request{
			MediaType: MediaTypeSeries, TVDBID: &tvdbID, Seasons: []int{5},
		}, Instance{Kind: "sonarr", BaseURL: server.URL, APIKeyRef: "k", RootFolder: "/series", QualityProfileID: &qualityProfileID})
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "none of the requested seasons (5)") {
			t.Fatalf("exists=%v: error = %v, want none of the requested seasons", exists, err)
		}
		if f.posted != nil || len(f.puts) != 0 {
			t.Fatalf("exists=%v: series changed despite the error", exists)
		}
	}
}

func TestSubmitSeriesRejectsPartiallyKnownSeasons(t *testing.T) {
	for _, exists := range []bool{false, true} {
		f := newFakeSonarr(t, exists, fakeSeason{Number: 1, Episodes: 5})
		server := httptest.NewServer(sonarrV4(f.ServeHTTP))
		_, err := f.submitWith(server, Request{Seasons: []int{1, 2}}, nil)
		server.Close()
		if err == nil || f.posted != nil || len(f.puts)+len(f.monitorCalls)+len(f.commands) != 0 {
			t.Fatalf("exists=%v: partial season selection changed monitoring or was accepted: %v", exists, err)
		}
	}
}

func TestCheckSeriesStatusRequiresEntireSelection(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 1, Files: 1, FirstAired: "2024-01-01"})
	for _, req := range []Request{
		{Seasons: []int{1, 2}},
		{Seasons: []int{1}, SeasonDetails: []SeasonDetail{{Number: 1, FirstAirDate: "2024-01-01", EpisodeCount: 2}}},
	} {
		if got := checkRequest(t, f, req); got.Status != StatusQueued {
			t.Fatalf("only one of the requested episodes is known: %+v", got)
		}
		f.seasons = append(f.seasons, fakeSeason{Number: 2, Monitored: true, Episodes: 1, Files: 1, FirstAired: "2024-01-08"})
		f.resetEpisodes()
		if got := checkRequest(t, f, req); got.Status != StatusCompleted {
			t.Fatalf("entire selection was imported: %+v", got)
		}
		f.seasons = f.seasons[:1]
		f.resetEpisodes()
	}
}

func checkSeasons(t *testing.T, f *fakeSonarr, seasons []int) FulfillmentStatus {
	t.Helper()
	return checkRequest(t, f, Request{Seasons: seasons})
}

// checkRequest checks req's status against the fake's series 24.
func checkRequest(t *testing.T, f *fakeSonarr, req Request) FulfillmentStatus {
	t.Helper()
	server := httptest.NewServer(sonarrV4(f.ServeHTTP))
	defer server.Close()
	req.MediaType, req.ExternalID = MediaTypeSeries, "24"
	status, err := NewSonarrClient(server.Client()).CheckSeriesStatus(context.Background(), req, Instance{Kind: "sonarr", BaseURL: server.URL, APIKeyRef: "sonarr-key"})
	if err != nil {
		t.Fatalf("CheckSeriesStatus: %v", err)
	}
	return status
}

// Completion of a season request looks only at its seasons: other monitored
// seasons still downloading do not hold it back, and its own missing episodes
// do.
func TestCheckSeriesStatusScopesCompletionToRequestedSeasons(t *testing.T) {
	f := newFakeSonarr(t, true,
		fakeSeason{Number: 1, Monitored: true, Episodes: 10, Files: 3},
		fakeSeason{Number: 2, Monitored: true, Episodes: 10, Files: 10},
	)
	if got := checkSeasons(t, f, []int{2}); got.Status != StatusCompleted {
		t.Fatalf("season 2 request status = %+v, want completed", got)
	}
	if got := checkSeasons(t, f, []int{1, 2}); got.Status != StatusQueued {
		t.Fatalf("seasons 1-2 request status = %+v, want queued", got)
	}
	if got := checkSeasons(t, f, nil); got.Status != StatusQueued {
		t.Fatalf("whole-series request status = %+v, want queued", got)
	}
}

// Queue entries for other seasons are not the request's downloads. A failed
// download that Sonarr will not replace fails the requests for its season and
// the whole series, and a request for another season does not even read the
// setting that decides it.
func TestCheckSeriesStatusIgnoresOtherSeasonsInQueue(t *testing.T) {
	f := newFakeSonarr(t, true,
		fakeSeason{Number: 1, Monitored: true, Episodes: 10},
		fakeSeason{Number: 2, Monitored: true, Episodes: 10, Files: 10},
	)
	f.queue = `[{"seriesId":24,"seasonNumber":1,"status":"failed","title":"S01 pack"}]`
	f.downloadClientConfig = `{"autoRedownloadFailed":false}`
	if got := checkSeasons(t, f, []int{2}); got.Status != StatusCompleted {
		t.Fatalf("season 2 request status = %+v, want completed despite season 1's failed download", got)
	}
	if f.configReads != 0 {
		t.Fatalf("season 2 request read the download client settings %d times, want none", f.configReads)
	}
	const message = "external queue failed for S01 pack: failed"
	if got := checkSeasons(t, f, []int{1}); got.Status != StatusFailed || got.Message != message {
		t.Fatalf("season 1 request status = %+v, want failed with %q", got, message)
	}
	if got := checkSeasons(t, f, nil); got.Status != StatusFailed || got.Message != message {
		t.Fatalf("whole-series request status = %+v, want failed with %q", got, message)
	}

	// While Sonarr looks for another release, the season stays queued.
	f.downloadClientConfig = `{"autoRedownloadFailed":true}`
	if got := checkSeasons(t, f, []int{1}); got.Status != StatusQueued || got.Message != message+"; Sonarr is looking for another release" {
		t.Fatalf("season 1 request status = %+v, want queued while Sonarr looks for another release", got)
	}
}

// Sonarr v5 lists a release it is holding back once, with no season. It cannot
// be tied to a season, so it neither keeps another season's request from
// completing nor counts as that request's download; a whole-series request
// still sees it.
func TestCheckSeriesStatusIgnoresHeldReleaseWithoutSeason(t *testing.T) {
	f := newFakeSonarr(t, true,
		fakeSeason{Number: 1, Monitored: true, Episodes: 10},
		fakeSeason{Number: 2, Monitored: true, Episodes: 10, Files: 10},
	)
	for _, status := range []string{"delay", "downloadClientUnavailable"} {
		t.Run(status, func(t *testing.T) {
			f.queue = `[{"id":7,"seriesId":24,"status":"` + status + `","title":"S01E03","size":900,"sizeleft":900}]`
			if got := checkSeasons(t, f, []int{2}); got.Status != StatusCompleted {
				t.Fatalf("season 2 request status = %+v, want completed despite a held release", got)
			}
			if got := checkSeasons(t, f, []int{1}); got.Status != StatusQueued || got.Progress != nil {
				t.Fatalf("season 1 request status = %+v, want queued with no progress", got)
			}
			got := checkSeasons(t, f, nil)
			if got.Status != StatusQueued || got.Progress == nil || got.Progress.Downloads != 1 {
				t.Fatalf("whole-series request status = %+v, want queued with the held release", got)
			}
		})
	}

	// A download with no season is still the request's: only held releases
	// are set aside.
	f.queue = `[{"id":8,"seriesId":24,"status":"downloading","trackedDownloadState":"downloading","downloadId":"x","size":900,"sizeleft":300}]`
	if got := checkSeasons(t, f, []int{2}); got.Status != StatusDownloading {
		t.Fatalf("season 2 request status = %+v, want downloading", got)
	}
}

// Progress covers only the request's seasons, and a season pack that Sonarr
// lists under each of its episodes counts once.
func TestCheckSeriesStatusReportsProgressForRequestedSeasons(t *testing.T) {
	f := newFakeSonarr(t, true,
		fakeSeason{Number: 1, Monitored: true, Episodes: 3},
		fakeSeason{Number: 2, Monitored: true, Episodes: 10},
		fakeSeason{Number: 3, Monitored: true, Episodes: 10, Files: 10},
	)
	f.queue = `[
	  {"id":1,"seriesId":24,"seasonNumber":1,"status":"downloading","trackedDownloadState":"downloading","downloadId":"s01","size":3000,"sizeleft":1200,"estimatedCompletionTime":"2026-09-28T12:30:00Z"},
	  {"id":2,"seriesId":24,"seasonNumber":1,"status":"downloading","trackedDownloadState":"downloading","downloadId":"s01","size":3000,"sizeleft":1200,"estimatedCompletionTime":"2026-09-28T12:30:00Z"},
	  {"id":3,"seriesId":24,"seasonNumber":1,"status":"downloading","trackedDownloadState":"downloading","downloadId":"s01","size":3000,"sizeleft":1200,"estimatedCompletionTime":"2026-09-28T12:30:00Z"},
	  {"id":4,"seriesId":24,"seasonNumber":2,"status":"paused","trackedDownloadState":"downloading","downloadId":"s02e01","size":500,"sizeleft":500,"estimatedCompletionTime":"2026-09-28T14:00:00Z"}
	]`
	cases := []struct {
		name    string
		seasons []int
		want    *Progress
		eta     string
	}{
		{"season 1", []int{1}, &Progress{Phase: PhaseDownloading, BytesTotal: 3000, BytesLeft: 1200, Downloads: 1}, "2026-09-28T12:30:00Z"},
		{"season 2", []int{2}, &Progress{Phase: PhasePaused, BytesTotal: 500, BytesLeft: 500, Downloads: 1}, "2026-09-28T14:00:00Z"},
		{"whole series", nil, &Progress{Phase: PhaseDownloading, BytesTotal: 3500, BytesLeft: 1700, Downloads: 2}, "2026-09-28T14:00:00Z"},
		{"completed season", []int{3}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkSeasons(t, f, tc.seasons).Progress
			if tc.want == nil {
				if got != nil {
					t.Fatalf("progress = %+v, want none", got)
				}
				return
			}
			if got == nil || got.Phase != tc.want.Phase || got.BytesTotal != tc.want.BytesTotal ||
				got.BytesLeft != tc.want.BytesLeft || got.Downloads != tc.want.Downloads {
				t.Fatalf("progress = %+v, want %+v", got, tc.want)
			}
			eta, err := time.Parse(time.RFC3339, tc.eta)
			if err != nil {
				t.Fatal(err)
			}
			if got.EstimatedCompletion == nil || !got.EstimatedCompletion.Equal(eta) {
				t.Fatalf("estimated completion = %v, want %v", got.EstimatedCompletion, eta)
			}
		})
	}
}

// splitCour is a series TMDB files as one 24-episode season and Sonarr as two
// 12-episode seasons, the way DAN DA DAN is.
func splitCour(t *testing.T, exists bool) *fakeSonarr {
	return newFakeSonarr(t, exists,
		fakeSeason{Number: 0, Episodes: 2, FirstAired: "2024-09-01"},
		fakeSeason{Number: 1, Episodes: 12, FirstAired: "2024-10-04"},
		fakeSeason{Number: 2, Episodes: 12, FirstAired: "2025-07-04"},
		fakeSeason{Number: 3, Episodes: 12, FirstAired: "2027-01-08"},
	)
}

// tmdbSeasonOne is a request for TMDB's season 1: 24 episodes from
// 2024-10-03, a day before Sonarr dates the first one, as when the two sit
// in different time zones.
var tmdbSeasonOne = Request{Seasons: []int{1}, SeasonDetails: []SeasonDetail{{Number: 1, FirstAirDate: "2024-10-03", EpisodeCount: 24}}}

// A season request with TMDB's air dates and episode counts gets the same
// episodes on Sonarr when Sonarr numbers the seasons differently, for a new
// series and one Sonarr already has. A new series lists no episodes until
// Sonarr's refresh ends, so it is added with nothing monitored and the
// seasons are monitored and searched once the episodes appear.
func TestSubmitSeriesMatchesSeasonsByAirDate(t *testing.T) {
	for _, exists := range []bool{false, true} {
		f := splitCour(t, exists)
		if !exists {
			f.refreshPolls = 2
		}
		f.submitRequest(t, tmdbSeasonOne, map[string]any{"search_on_add": true})

		want := map[int]bool{0: false, 1: true, 2: true, 3: false}
		if got := f.seasonMonitored(); !maps.Equal(got, want) {
			t.Fatalf("exists %v: monitored seasons = %v, want %v", exists, got, want)
		}
		if got := f.searchedSeasons(); !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("exists %v: searched seasons = %v, want [1 2]", exists, got)
		}
		if !exists && f.posted["addOptions"].(map[string]any)["searchForMissingEpisodes"] != false {
			t.Fatalf("add searched before the seasons were known: %v", f.posted["addOptions"])
		}
	}
}

// Without usable details (no date, no count, or no matching episodes) a
// season is matched by number, as before.
func TestSubmitSeriesFallsBackToSeasonNumbers(t *testing.T) {
	for name, detail := range map[string]SeasonDetail{
		"no date":     {Number: 2, EpisodeCount: 12},
		"no count":    {Number: 2, FirstAirDate: "2025-07-04"},
		"not on file": {Number: 2, FirstAirDate: "2030-01-01", EpisodeCount: 12},
	} {
		f := splitCour(t, true)
		f.submitRequest(t, Request{Seasons: []int{2}, SeasonDetails: []SeasonDetail{detail}}, nil)
		if got := f.seasonMonitored(); !maps.Equal(got, map[int]bool{0: false, 1: false, 2: true, 3: false}) {
			t.Fatalf("%s: monitored seasons = %v, want only 2", name, got)
		}
	}
}

// Completion of a season request matched by air date counts the Sonarr
// seasons it maps to.
func TestCheckSeriesStatusMatchesSeasonsByAirDate(t *testing.T) {
	f := splitCour(t, true)
	f.seasons[1].Monitored, f.seasons[1].Files = true, 12
	f.seasons[2].Monitored, f.seasons[2].Files = true, 5
	f.resetEpisodes()
	if got := checkRequest(t, f, tmdbSeasonOne); got.Status != StatusQueued {
		t.Fatalf("status = %+v, want queued while Sonarr season 2 is missing episodes", got)
	}
	f.seasons[2].Files = 12
	if got := checkRequest(t, f, tmdbSeasonOne); got.Status != StatusCompleted {
		t.Fatalf("status = %+v, want completed", got)
	}
}

// A 60-episode TMDB season spans two complete Sonarr seasons and half
// of a third. A smaller split can consist of just one or two episodes.
func TestSubmitSeriesPartialSeason(t *testing.T) {
	for _, count := range []int{49, 50, 60} {
		f := newFakeSonarr(t, false,
			fakeSeason{Number: 1, Episodes: 24, FirstAired: "2020-01-01"},
			fakeSeason{Number: 2, Episodes: 24, FirstAired: "2021-01-01"},
			fakeSeason{Number: 3, Episodes: 24, FirstAired: "2022-01-01"},
		)
		req := Request{Seasons: []int{1}, SeasonDetails: []SeasonDetail{{Number: 1, FirstAirDate: "2020-01-01", EpisodeCount: count}}}
		f.submitRequest(t, req, nil)
		if got := f.seasonMonitored(); !maps.Equal(got, map[int]bool{1: true, 2: true, 3: false}) {
			t.Errorf("request for %d episodes enabled whole seasons %v", count, got)
		}
		var want []int
		for i, e := range f.episodes {
			if e.Monitored != (i < count) {
				t.Errorf("request for %d episodes: episode %d monitored = %v", count, i+1, e.Monitored)
				break
			}
			if e.Season == 3 && i < count {
				want = append(want, e.ID)
			}
		}
		if len(f.commands) != 3 || f.commands[0]["seasonNumber"] != float64(1) || f.commands[1]["seasonNumber"] != float64(2) || f.commands[2]["name"] != "EpisodeSearch" {
			t.Errorf("request for %d episodes: searches = %v", count, f.commands)
			continue
		}
		if got := episodeIDs(f.commands[2]); !slices.Equal(got, want) {
			t.Fatalf("episode search = %v, want %v", got, want)
		}
	}
}

func episodeIDs(command map[string]any) []int {
	var ids []int
	for _, id := range command["episodeIds"].([]any) {
		ids = append(ids, int(id.(float64)))
	}
	return ids
}

// The middle of an existing Sonarr season can be a complete TMDB season.
// Preserve earlier monitoring and don't search again for files on disk.
func TestSubmitSeriesPartialSeasonAlreadyTracked(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Episodes: 5, Files: 2, FirstAired: "2020-01-01"})
	f.episodes[0].Monitored = true
	req := Request{Seasons: []int{2}, SeasonDetails: []SeasonDetail{{Number: 2, FirstAirDate: "2020-01-08", EpisodeCount: 2}}}
	f.submitRequest(t, req, map[string]any{"search_on_add": false})
	if !f.episodes[0].Monitored || len(f.monitorCalls) != 1 || !slices.Equal(f.monitorCalls[0], []int{102, 103}) || len(f.commands) != 0 {
		t.Fatalf("episodes = %v, monitor calls = %v, searches = %v", f.episodes, f.monitorCalls, f.commands)
	}
	f.submitRequest(t, req, nil)
	if len(f.monitorCalls) != 1 || len(f.commands) != 1 || f.commands[0]["name"] != "EpisodeSearch" || !slices.Equal(episodeIDs(f.commands[0]), []int{103}) {
		t.Fatalf("monitor calls = %v, searches = %v, want only episode 103 searched", f.monitorCalls, f.commands)
	}
}

// Two requested seasons share one Sonarr season. Their overlapping dates
// must not duplicate an ID or enable the last, undated episode.
func TestSubmitSeriesOverlappingPartialSeasons(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Episodes: 5, FirstAired: "2020-01-01"})
	f.episodes[4].AirDate = ""
	req := Request{Seasons: []int{1, 2}, SeasonDetails: []SeasonDetail{
		{Number: 1, FirstAirDate: "2020-01-01", EpisodeCount: 3},
		{Number: 2, FirstAirDate: "2020-01-15", EpisodeCount: 2},
	}}
	f.submitRequest(t, req, nil)
	want := []int{101, 102, 103, 104}
	if f.seasons[0].Monitored || len(f.monitorCalls) != 1 || !slices.Equal(f.monitorCalls[0], want) {
		t.Fatalf("monitor calls = %v, want only %v", f.monitorCalls, want)
	}
	if len(f.commands) != 1 || f.commands[0]["name"] != "EpisodeSearch" || !slices.Equal(episodeIDs(f.commands[0]), want) {
		t.Fatalf("searches = %v, want one search for %v", f.commands, want)
	}
}

func TestCheckSeriesStatusPartialSeason(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 5, Files: 2, FirstAired: "2020-01-01"})
	req := Request{Seasons: []int{2}, SeasonDetails: []SeasonDetail{{Number: 2, FirstAirDate: "2020-01-08", EpisodeCount: 2}}}
	f.downloadClientConfig = `{"autoRedownloadFailed":false}`
	f.queue = `[{"episodeId":104,"seasonNumber":1,"status":"failed"},
		{"episodeId":103,"seasonNumber":1,"status":"downloading","size":100,"sizeleft":30}]`
	if got := checkRequest(t, f, req); got.Status != StatusDownloading || got.Progress == nil || got.Progress.BytesLeft != 30 {
		t.Errorf("progress = %+v, want only episode 103", got)
	}
	f.queue = `[{"episodeId":104,"seasonNumber":1,"status":"failed"}]`
	if got := checkRequest(t, f, req); got.Status != StatusQueued {
		t.Errorf("missing episode 103: got %+v, want queued", got)
	}
	f.seasons[0].Files = 3
	if got := checkRequest(t, f, req); got.Status != StatusCompleted {
		t.Errorf("episodes 102 and 103 imported: got %+v, want completed", got)
	}
	f.queue = `[{"episodeId":103,"seasonNumber":1,"status":"failed"}]`
	if got := checkRequest(t, f, req); got.Status != StatusFailed {
		t.Errorf("selected episode failed: got %+v", got)
	}
}

// When Sonarr has not finished adding a new series within the wait, the
// submission fails rather than guessing by number, and the host's retry
// finds the series and matches it by air date.
func TestSubmitSeriesRetriesWhenSonarrIsStillAddingTheSeries(t *testing.T) {
	f := splitCour(t, false)
	f.refreshPolls = 1 << 20
	f.addWait = 50 * time.Millisecond
	server := httptest.NewServer(sonarrV4(f.ServeHTTP))
	_, err := f.submitWith(server, tmdbSeasonOne, map[string]any{"search_on_add": true})
	server.Close() // Wait for the last canceled poll before changing refreshPolls.
	if !errors.Is(err, ErrStillAdding) {
		t.Fatalf("SubmitSeries error = %v, want ErrStillAdding", err)
	}
	if got := f.seasonMonitored(); !maps.Equal(got, map[int]bool{0: false, 1: false, 2: false, 3: false}) {
		t.Fatalf("monitored seasons = %v after the failed wait, want none", got)
	}
	f.refreshPolls, f.addWait = 0, 0
	f.submitRequest(t, tmdbSeasonOne, map[string]any{"search_on_add": true})
	if got := f.seasonMonitored(); !maps.Equal(got, map[int]bool{0: false, 1: true, 2: true, 3: false}) {
		t.Fatalf("monitored seasons = %v after the retry, want 1 and 2", got)
	}
}

// A series Sonarr is still adding when the request arrives (a retry, or a
// lost add response) is matched only once Sonarr has finished adding it.
func TestSubmitSeriesWaitsForASeriesSonarrIsStillAdding(t *testing.T) {
	f := splitCour(t, true)
	f.refreshPolls = 2
	f.submitRequest(t, tmdbSeasonOne, map[string]any{"search_on_add": true})
	if got := f.seasonMonitored(); !maps.Equal(got, map[int]bool{0: false, 1: true, 2: true, 3: false}) {
		t.Fatalf("monitored seasons = %v, want 1 and 2", got)
	}
}

func TestSubmitSeriesMatchesPremiere(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    int
		seasons []fakeSeason
	}{
		{"previous finale yesterday", 2, []fakeSeason{
			{Number: 1, Episodes: 2, FirstAired: "2024-01-02"},
			{Number: 2, Episodes: 2, FirstAired: "2024-01-10"},
		}},
		{"premiere a day early", 3, []fakeSeason{
			{Number: 2, Episodes: 2, FirstAired: "2023-01-01"},
			{Number: 3, Episodes: 2, FirstAired: "2024-01-09"},
		}},
		{"undated season before another premiere", 2, []fakeSeason{
			{Number: 2, Episodes: 2},
			{Number: 3, Episodes: 2, FirstAired: "2025-01-10"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, true, tc.seasons...)
			f.submitRequest(t, Request{Seasons: []int{2}, SeasonDetails: []SeasonDetail{
				{Number: 2, FirstAirDate: "2024-01-10", EpisodeCount: 2},
			}}, nil)
			if !f.seasonMonitored()[tc.want] || len(f.puts) != 1 {
				t.Fatalf("monitored seasons = %v, want %d", f.seasonMonitored(), tc.want)
			}
		})
	}
}

func TestSubmitSeriesRecoversDatedAdd(t *testing.T) {
	for _, failure := range []string{"missing ID", "temporary refresh error", "temporary episode error"} {
		t.Run(failure, func(t *testing.T) {
			f := splitCour(t, false)
			failed := false
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				if failure == "missing ID" && r.Method == http.MethodPost && r.URL.Path == "/api/v3/series" {
					f.ServeHTTP(httptest.NewRecorder(), r)
					w.WriteHeader(http.StatusCreated)
					return
				}
				if !failed && f.seriesID != 0 && r.Method == http.MethodGet && (failure != "temporary episode error" || r.URL.Path == "/api/v3/episode") {
					failed = true
					http.Error(w, "refreshing", http.StatusServiceUnavailable)
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			result, err := f.submitWith(server, tmdbSeasonOne, nil)
			if errors.Is(err, ErrStillAdding) {
				result, err = f.submitWith(server, tmdbSeasonOne, nil)
			}
			if err != nil || result.ExternalID != "24" || !slices.Equal(f.searchedSeasons(), []int{1, 2}) {
				t.Fatalf("result = %+v, err = %v, searched = %v", result, err, f.commands)
			}
		})
	}
}

func TestCheckSeriesStatusDetectsUnmonitoredSplit(t *testing.T) {
	f := splitCour(t, true)
	f.seasons[1].Monitored, f.seasons[1].Files = true, 12
	// Sonarr listed the second half only after submission, leaving it unmonitored.
	f.resetEpisodes()
	if got := checkRequest(t, f, tmdbSeasonOne); got.Status != StatusFailed {
		t.Fatalf("status = %+v, want a failed target an admin can retry", got)
	}
}

func TestRecoverSeriesVerifiesEpisodeMonitoring(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 2, FirstAired: "2020-05-01"})
	f.episodes[1].Monitored = false
	server := httptest.NewServer(sonarrV4(f.ServeHTTP))
	defer server.Close()
	profile := 7
	req := Request{MediaType: MediaTypeSeries, TVDBID: &f.tvdbID}
	in := Instance{QualityProfileID: &profile, BaseURL: server.URL, APIKeyRef: "sonarr-key"}
	for _, seasons := range [][]int{nil, {1}} {
		req.Seasons = seasons
		if id, err := RecoverOrder(t.Context(), req, in); err != nil || id != "" {
			t.Fatalf("unmonitored episode was accepted: %q, %v", id, err)
		}
	}
	req.Seasons = nil
	in.Options = map[string]any{"monitor": "pilot"}
	if id, err := RecoverOrder(t.Context(), req, in); err != nil || id != "24" {
		t.Fatalf("pilot: %q, %v", id, err)
	}
	if len(f.puts)+len(f.monitorCalls)+len(f.commands) != 0 {
		t.Fatal("recovery modified Sonarr")
	}
}

func TestSeriesLostAddDoesNotSearchAgain(t *testing.T) {
	f := newFakeSonarr(t, false, fakeSeason{Number: 1, Episodes: 2, FirstAired: "2020-05-01"})
	server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v3/series" {
			f.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	result, err := f.submitWith(server, Request{Seasons: []int{1}}, nil)
	if err != nil || result.ExternalID != "24" || result.ExternalStatus != "queued" || len(f.commands)+len(f.puts)+len(f.monitorCalls) != 0 {
		t.Fatalf("recovered %+v %v, commands %v, edits %v %v", result, err, f.commands, f.puts, f.monitorCalls)
	}
}

func TestRecoverWholeSeriesWaitsForMonitoring(t *testing.T) {
	for _, tc := range []struct {
		name, monitorNewItems string
		refreshPolls          int
	}{
		{"disabled new seasons", "none", 0}, {"refresh pending", "all", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 1, FirstAired: "2020-05-01"})
			f.monitorNewItems, f.refreshPolls = tc.monitorNewItems, tc.refreshPolls
			server := httptest.NewServer(sonarrV4(f.ServeHTTP))
			defer server.Close()
			profile := 7
			in := Instance{QualityProfileID: &profile, BaseURL: server.URL, APIKeyRef: "sonarr-key", Options: map[string]any{"monitor": "future"}}
			if id, err := RecoverOrder(t.Context(), Request{MediaType: MediaTypeSeries, TVDBID: &f.tvdbID}, in); err != nil || id != "" {
				t.Fatalf("incomplete order accepted: %q, %v", id, err)
			}
		})
	}
}

func TestSeriesConcurrentSeasonAdd(t *testing.T) {
	const duplicate = `[{"propertyName":"TvdbId","errorCode":"SeriesExistsValidator","attemptedValue":121361}]`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		reuse  bool
	}{
		{"duplicate series", 400, duplicate, true},
		{"uncertain response", 502, duplicate, false},
		{"different validation error", 400, `[{"errorCode":"RootFolderExistsValidator"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, false, fakeSeason{Number: 1, Monitored: true, Episodes: 2, FirstAired: "2020-05-01"}, fakeSeason{Number: 2, Episodes: 2, FirstAired: "2021-05-01"}, fakeSeason{Number: 3, Episodes: 2, FirstAired: "2022-05-01"})
			var lookups atomic.Int32
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				// The series is still invisible on the first read after the POST.
				if tc.reuse && r.Method == http.MethodGet && r.URL.Path == "/api/v3/series" && lookups.Add(1) == 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/api/v3/series" {
					// Season 1 won a simultaneous add. Its refresh is still running.
					f.mu.Lock()
					f.seriesID = 24
					f.resetEpisodes()
					f.refreshPolls = 1
					f.mu.Unlock()
					http.Error(w, tc.body, tc.status)
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			result, err := f.submitWith(server, Request{Seasons: []int{2}}, nil)
			if !tc.reuse {
				if err == nil || len(f.commands)+len(f.puts)+len(f.monitorCalls) != 0 {
					t.Fatalf("expected read-only failure: %v, commands %v, edits %v %v", err, f.commands, f.puts, f.monitorCalls)
				}
				return
			}
			if err != nil || result.ExternalID != "24" || result.ExternalStatus != EntryReused ||
				!maps.Equal(f.seasonMonitored(), map[int]bool{1: true, 2: true, 3: false}) ||
				len(f.commands) != 1 || !slices.Equal(episodeIDs(f.commands[0]), []int{103, 104}) {
				t.Fatalf("recovered %+v %v, commands %v, seasons %v", result, err, f.commands, f.seasonMonitored())
			}
		})
	}
}

func TestSeriesLostDatedAddFinishesSetup(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusRequestTimeout, http.StatusTooManyRequests, 0} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := splitCour(t, false)
			f.refreshPolls = 1
			var lookups atomic.Int32
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				// The series is still invisible on the first read after the POST.
				if status == 0 && r.Method == http.MethodGet && r.URL.Path == "/api/v3/series" && lookups.Add(1) == 2 {
					_, _ = w.Write([]byte("[]"))
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/api/v3/series" {
					f.ServeHTTP(httptest.NewRecorder(), r)
					if status == 0 {
						// Sonarr applied the add, but the reply stalls beyond the POST deadline.
						<-r.Context().Done()
						return
					}
					w.WriteHeader(status)
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result, err := f.submitWithContext(ctx, server, tmdbSeasonOne, nil)
			if ctx.Err() != nil || err != nil || result.ExternalID != "24" || f.posted["addOptions"].(map[string]any)["searchForMissingEpisodes"] != false ||
				!maps.Equal(f.seasonMonitored(), map[int]bool{0: false, 1: true, 2: true, 3: false}) ||
				len(f.commands) != 1 || f.commands[0]["name"] != "EpisodeSearch" || len(episodeIDs(f.commands[0])) != 24 {
				t.Fatalf("recovered %+v %v, commands %v, seasons %v", result, err, f.commands, f.seasonMonitored())
			}
		})
	}
}

func TestDatedAddNeverAppears(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		retry  bool
	}{
		{"duplicate", http.StatusBadRequest, true},
		{"ambiguous", http.StatusTooManyRequests, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := splitCour(t, false)
			var posts atomic.Int32
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v3/series" {
					posts.Add(1)
					http.Error(w, `[{"errorCode":"SeriesExistsValidator"}]`, tc.status)
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 1300*time.Millisecond)
			defer cancel()
			_, err := f.submitWithContext(ctx, server, tmdbSeasonOne, nil)
			_, definitive := errors.AsType[*httpclient.StatusError](err)
			if err == nil || definitive || errors.Is(err, ErrStillAdding) != tc.retry || ctx.Err() != nil || posts.Load() != 1 || len(f.puts)+len(f.monitorCalls)+len(f.commands) != 0 {
				t.Fatalf("got %v with parent %v, posts %d, writes %v %v %v", err, ctx.Err(), posts.Load(), f.puts, f.monitorCalls, f.commands)
			}
		})
	}
}

func TestDatedSeriesSetupLeavesTimeToRetry(t *testing.T) {
	for _, path := range []string{"/api/v3/series/24", "/api/v3/episode"} {
		t.Run(path, func(t *testing.T) {
			f := splitCour(t, false)
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == path {
					<-r.Context().Done()
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()
			_, err := f.submitWithContext(ctx, server, tmdbSeasonOne, nil)
			if !errors.Is(err, ErrStillAdding) || ctx.Err() != nil || f.seriesID != 24 || len(f.puts)+len(f.monitorCalls)+len(f.commands) != 0 {
				t.Fatalf("setup returned %v with parent %v, series %d, writes %v %v %v", err, ctx.Err(), f.seriesID, f.puts, f.monitorCalls, f.commands)
			}
		})
	}
}

func TestReuseSeriesPolicyRestoresSeasonFlags(t *testing.T) {
	for _, tc := range []struct {
		name, policy, status string
		want                 []int
		flags                map[int]bool
	}{
		{"future continuing", "future", "continuing", []int{103, 104}, map[int]bool{0: false, 1: true, 2: true}},
		{"future upcoming", "future", "upcoming", []int{103, 104}, map[int]bool{0: false, 1: true, 2: true}},
		{"future ended", "future", "ended", []int{103, 104}, map[int]bool{0: false, 1: true, 2: false}},
		{"recent ended", "recent", "ended", []int{103, 104, 106}, map[int]bool{0: false, 1: true, 2: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, true, fakeSeason{Number: 0, Episodes: 1}, fakeSeason{Number: 1, Episodes: 3, Files: 1}, fakeSeason{Number: 2, Episodes: 2})
			f.status = tc.status
			f.episodes[2].Monitored = true
			for i, days := range []int{1, -120, -130, 8, -180, -1} {
				f.episodes[i].AirDate = time.Now().UTC().AddDate(0, 0, days).Format(time.DateOnly)
			}
			f.submit(t, nil, map[string]any{"monitor": tc.policy})
			var got []int
			for _, ep := range f.episodes {
				if ep.Monitored {
					got = append(got, ep.ID)
				}
			}
			if !maps.Equal(f.seasonMonitored(), tc.flags) || !slices.Equal(got, tc.want) {
				t.Fatalf("season flags %v, monitored episodes %v", f.seasonMonitored(), got)
			}
			if tc.policy == "future" && len(f.commands) > 0 || tc.policy == "recent" && (len(f.commands) != 1 || !slices.Equal(episodeIDs(f.commands[0]), []int{106})) {
				t.Fatalf("searches %v", f.commands)
			}
		})
	}
}

func TestRecoverFutureWaitsForSeasonFlag(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Episodes: 2, FirstAired: "2000-01-01"})
	f.status = "continuing"
	server := httptest.NewServer(sonarrV4(f.ServeHTTP))
	defer server.Close()
	profile := 7
	in := Instance{QualityProfileID: &profile, BaseURL: server.URL, APIKeyRef: "sonarr-key", Options: map[string]any{"monitor": "future"}}
	if id, err := RecoverOrder(t.Context(), Request{MediaType: MediaTypeSeries, TVDBID: &f.tvdbID}, in); err != nil || id != "" {
		t.Fatalf("unmonitored last season accepted: %q, %v", id, err)
	}
}

func TestReuseInterruptedSeasonUpdate(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		applied, failRestore bool
	}{
		{"reply lost after update", true, false},
		{"update not applied", false, false},
		{"restore failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, true, fakeSeason{Number: 1, Episodes: 3, FirstAired: "2000-01-01"})
			f.episodes[1].Monitored = true
			f.episodes[2].AirDate = time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
			server := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && r.URL.Path == "/api/v3/series/24" && !tc.failRestore {
					if tc.applied {
						f.ServeHTTP(httptest.NewRecorder(), r)
					}
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if r.URL.Path == "/api/v3/episode/monitor" && tc.failRestore {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				f.ServeHTTP(w, r)
			}))
			defer server.Close()
			_, err := f.submitWith(server, Request{}, map[string]any{"monitor": "recent"})
			if err == nil || len(f.commands) > 0 || !f.episodes[1].Monitored {
				t.Fatalf("err %v, unexpected edits or search: %v, %v", err, f.episodes, f.commands)
			}
			if tc.failRestore && !errors.Is(err, ErrMonitoringRestore) {
				t.Fatalf("restore failure: %v", err)
			}
			if !tc.failRestore && (f.episodes[0].Monitored || (!tc.applied && len(f.monitorCalls) > 0)) {
				t.Fatalf("wrong compensation: %v %v", f.episodes, f.monitorCalls)
			}
		})
	}
}
