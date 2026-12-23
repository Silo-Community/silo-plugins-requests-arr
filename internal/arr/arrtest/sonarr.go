package arrtest

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Episode is an episode in the fake Sonarr.
type Episode struct {
	ID        int
	Season    int
	Number    int
	Aired     time.Time // zero while TheTVDB has no date
	Monitored bool
	HasFile   bool
}

// Series is a series in the fake Sonarr, or one it can look up.
type Series struct {
	ID              int
	TVDBID, TMDBID  int
	Title           string
	Profile         int
	Folder          string
	Type            string
	Anime           bool
	Ended           bool
	Monitored       bool
	MonitorNewItems string
	Seasons         map[int]bool // season flags
	Episodes        []*Episode

	addOptions map[string]any // set until the add is finished
}

// Weekly returns a season's episodes, one a week from the first air date.
func Weekly(season, count int, first time.Time) []*Episode {
	var out []*Episode
	for i := range count {
		out = append(out, &Episode{ID: season*1000 + i + 1, Season: season, Number: i + 1, Aired: first.AddDate(0, 0, 7*i)})
	}
	return out
}

// Sonarr is a fake Sonarr.
type Sonarr struct {
	Service
	known  map[int]Series
	series map[int]*Series // by TVDB ID
	nextID int
	// SlowAdd leaves an added series unfinished until FinishAdds.
	SlowAdd bool
	Payload map[string]any // of the last add
}

// NewSonarr starts a Sonarr that can look up the given series.
func NewSonarr(t testing.TB, now func() time.Time, known ...Series) *Sonarr {
	s := &Sonarr{known: map[int]Series{}, series: map[int]*Series{}, nextID: 200}
	for _, series := range known {
		s.known[series.TVDBID] = series
	}
	s.start(t, "Sonarr", now, map[string]handler{
		"GET /api/v3/series": func(r *http.Request, _ map[string]any) (int, any) {
			if found := s.series[queryInt(r, "tvdbId")]; found != nil {
				return 200, []any{s.resource(found)}
			}
			return 200, []any{}
		},
		"GET /api/v3/series/{id}": func(r *http.Request, _ map[string]any) (int, any) {
			if found := s.byID(r.PathValue("id")); found != nil {
				return 200, s.resource(found)
			}
			return 404, map[string]any{"message": "NotFound"}
		},
		"GET /api/v3/series/lookup": func(r *http.Request, _ map[string]any) (int, any) {
			provider, id, _ := strings.Cut(r.URL.Query().Get("term"), ":")
			out := []any{}
			for _, series := range s.known {
				if provider == "tvdb" && strconv.Itoa(series.TVDBID) == id || provider == "tmdb" && strconv.Itoa(series.TMDBID) == id {
					resource := s.resource(&series)
					delete(resource, "id")
					out = append(out, resource)
				}
			}
			return 200, out
		},
		"POST /api/v3/series":     func(_ *http.Request, body map[string]any) (int, any) { return s.add(body) },
		"PUT /api/v3/series/{id}": func(r *http.Request, body map[string]any) (int, any) { return s.put(r.PathValue("id"), body) },
		"GET /api/v3/episode": func(r *http.Request, _ map[string]any) (int, any) {
			out := []any{}
			if found := s.byID(r.URL.Query().Get("seriesId")); found != nil {
				for _, e := range found.Episodes {
					if e.Season == queryInt(r, "seasonNumber") {
						episode := map[string]any{
							"id": e.ID, "seasonNumber": e.Season, "episodeNumber": e.Number, "monitored": e.Monitored, "hasFile": e.HasFile,
						}
						if !e.Aired.IsZero() {
							episode["airDate"], episode["airDateUtc"] = e.Aired.Format(time.DateOnly), e.Aired.UTC()
						}
						out = append(out, episode)
					}
				}
			}
			return 200, out
		},
		"PUT /api/v3/episode/monitor": func(_ *http.Request, body map[string]any) (int, any) {
			for _, series := range s.series {
				for _, e := range series.Episodes {
					if slices.ContainsFunc(list(body["episodeIds"]), func(id any) bool { return num(id) == e.ID }) {
						e.Monitored = yes(body["monitored"])
					}
				}
			}
			return 202, []any{}
		},
		"GET /api/v3/queue/details": func(r *http.Request, _ map[string]any) (int, any) {
			return 200, s.queueAnswer("seriesId", "seasonNumber", queryInt(r, "seriesId"))
		},
		"GET /api/v5/settings/metadata": func(*http.Request, map[string]any) (int, any) { return 404, map[string]any{} },
		"POST /api/v3/command": func(_ *http.Request, body map[string]any) (int, any) {
			name, _ := body["name"].(string)
			switch name {
			case "SeasonSearch":
				s.push(name, true, map[string]any{"seriesId": num(body["seriesId"]), "seasonNumber": num(body["seasonNumber"])})
			case "EpisodeSearch":
				var ids []int
				for _, id := range list(body["episodeIds"]) {
					ids = append(ids, num(id))
				}
				s.push(name, true, map[string]any{"episodeIds": ids})
			default:
				t.Errorf("unexpected command %v", body)
			}
			return 201, map[string]any{"id": 1}
		},
	})
	return s
}

func (s *Sonarr) byID(id string) *Series {
	for _, series := range s.series {
		if strconv.Itoa(series.ID) == id {
			return series
		}
	}
	return nil
}

func (s *Sonarr) resource(series *Series) map[string]any {
	seasons := []any{}
	for _, number := range seasonNumbers(series) {
		count, files, total := 0, 0, 0
		var next *time.Time
		for _, e := range series.Episodes {
			if e.Season != number {
				continue
			}
			total++
			if e.HasFile {
				files++
			}
			if e.HasFile || e.Monitored && !e.Aired.IsZero() && !e.Aired.After(s.now()) {
				count++
			}
			if e.Monitored && e.Aired.After(s.now()) && (next == nil || e.Aired.Before(*next)) {
				next = &e.Aired
			}
		}
		seasons = append(seasons, map[string]any{"seasonNumber": number, "monitored": series.Seasons[number], "statistics": map[string]any{
			"episodeCount": count, "episodeFileCount": files, "totalEpisodeCount": total, "nextAiring": next,
		}})
	}
	genres := []string{"Drama"}
	if series.Anime {
		genres = []string{"Animation", "Anime"}
	}
	out := map[string]any{
		"id": series.ID, "tvdbId": series.TVDBID, "tmdbId": series.TMDBID, "title": series.Title, "titleSlug": "slug", "status": "continuing",
		"qualityProfileId": series.Profile, "monitored": series.Monitored, "monitorNewItems": series.MonitorNewItems, "seasons": seasons,
		"genres": genres, "seriesType": series.Type, "path": Folder + "/" + series.Title,
	}
	if series.Ended {
		out["status"] = "ended"
	}
	if series.addOptions != nil {
		out["addOptions"] = series.addOptions
	}
	return out
}

func seasonNumbers(series *Series) []int {
	var out []int
	for _, e := range series.Episodes {
		if !slices.Contains(out, e.Season) {
			out = append(out, e.Season)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Sonarr) add(body map[string]any) (int, any) {
	s.Payload = body
	id := num(body["tvdbId"])
	if s.series[id] != nil {
		return refusal("SeriesExistsValidator", "This series has already been added")
	}
	series := s.known[id]
	s.nextID++
	series.ID, series.Profile, series.Folder = s.nextID, num(body["qualityProfileId"]), body["rootFolderPath"].(string)
	series.Type, _ = body["seriesType"].(string)
	series.Monitored = yes(body["monitored"])
	series.MonitorNewItems, _ = body["monitorNewItems"].(string)
	if series.MonitorNewItems == "" {
		series.MonitorNewItems = "all"
	}
	// Seasons that are not sent are taken from TheTVDB, monitored.
	series.Seasons = map[int]bool{}
	sent := list(body["seasons"])
	for _, number := range seasonNumbers(&series) {
		series.Seasons[number] = len(sent) == 0
	}
	for _, entry := range sent {
		season := entry.(map[string]any)
		series.Seasons[num(season["seasonNumber"])] = yes(season["monitored"])
	}
	series.Episodes = slices.Clone(series.Episodes)
	for i, e := range series.Episodes {
		episode := *e
		episode.Monitored = series.Seasons[e.Season]
		series.Episodes[i] = &episode
	}
	series.addOptions, _ = body["addOptions"].(map[string]any)
	s.series[id] = &series
	if !s.SlowAdd {
		s.finish(&series)
	}
	return 201, s.resource(&series)
}

// finish does what Sonarr does once it has scanned a new series.
func (s *Sonarr) finish(series *Series) {
	options := series.addOptions
	if monitor, _ := options["monitor"].(string); monitor != "" {
		first := slices.DeleteFunc(seasonNumbers(series), func(n int) bool { return n == 0 })[0]
		for _, e := range series.Episodes {
			switch monitor {
			case "all":
				e.Monitored = e.Season > 0
			case "firstSeason":
				e.Monitored = e.Season == first
			default:
				s.t.Errorf("the fake Sonarr has no monitor option %q", monitor)
			}
		}
		for number := range series.Seasons {
			series.Seasons[number] = slices.ContainsFunc(series.Episodes, func(e *Episode) bool { return e.Season == number && e.Monitored })
		}
	}
	if yes(options["searchForMissingEpisodes"]) {
		s.push("MissingEpisodeSearch", false, map[string]any{"seriesId": series.ID})
	}
	series.addOptions = nil
}

// FinishAdds finishes what SlowAdd left open.
func (s *Sonarr) FinishAdds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, series := range s.series {
		if series.addOptions != nil {
			s.finish(series)
		}
	}
}

func (s *Sonarr) put(id string, body map[string]any) (int, any) {
	series := s.byID(id)
	if series == nil {
		return 404, map[string]any{"message": "NotFound"}
	}
	if num(body["qualityProfileId"]) != series.Profile || body["path"] == nil {
		s.t.Errorf("the series was sent back without its settings: %v", body)
	}
	series.Monitored = yes(body["monitored"])
	series.MonitorNewItems, _ = body["monitorNewItems"].(string)
	for _, entry := range list(body["seasons"]) {
		season := entry.(map[string]any)
		number, monitored := num(season["seasonNumber"]), yes(season["monitored"])
		if series.Seasons[number] == monitored {
			continue
		}
		// Changing a season's flag changes all of its episodes.
		series.Seasons[number] = monitored
		for _, e := range series.Episodes {
			if e.Season == number {
				e.Monitored = monitored
			}
		}
	}
	return 202, s.resource(series)
}

// Put stores a series without a request, as someone using Sonarr would.
func (s *Sonarr) Put(series Series) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if series.ID == 0 {
		s.nextID++
		series.ID = s.nextID
	}
	if series.Seasons == nil {
		series.Seasons = map[int]bool{}
	}
	s.series[series.TVDBID] = &series
}

// Change edits a stored series.
func (s *Sonarr) Change(tvdbID int, change func(*Series)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s.series[tvdbID])
}

// List adds episodes that TheTVDB lists by now, or their dates. Sonarr monitors
// a new episode if its season is monitored, and a new season if the series
// says so.
func (s *Sonarr) List(tvdbID int, episodes ...*Episode) {
	s.Change(tvdbID, func(series *Series) {
		for _, e := range episodes {
			if i := slices.IndexFunc(series.Episodes, func(old *Episode) bool { return old.ID == e.ID }); i >= 0 {
				series.Episodes[i].Aired = e.Aired
				continue
			}
			if _, ok := series.Seasons[e.Season]; !ok {
				series.Seasons[e.Season] = e.Season > 0 && series.MonitorNewItems == "all"
			}
			added := *e
			added.Monitored = series.Seasons[e.Season]
			series.Episodes = append(series.Episodes, &added)
		}
	})
}

// Delete removes a series.
func (s *Sonarr) Delete(tvdbID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.series, tvdbID)
}

// Has reports whether Sonarr has the series.
func (s *Sonarr) Has(tvdbID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.series[tvdbID] != nil
}

// Monitored returns the monitored episodes as "S1E2" strings.
func (s *Sonarr) Monitored(tvdbID int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.series[tvdbID].Episodes {
		if e.Monitored {
			out = append(out, "S"+strconv.Itoa(e.Season)+"E"+strconv.Itoa(e.Number))
		}
	}
	return out
}
