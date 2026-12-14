package arr

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestSonarrReuseSearch(t *testing.T) {
	for _, tc := range []struct {
		name, queue, commands string
		want                  []int
		warning               bool
	}{
		{"aired missing only", "[]", "[]", []int{102, 105}, false},
		{"active download", `[{"seriesId":24,"episodeId":102,"seasonNumber":1,"status":"downloading"}]`, "[]", []int{105}, false},
		{"pending pack import", `[{"seriesId":24,"seasonNumber":2,"trackedDownloadState":"importPending"},{"seriesId":99,"seasonNumber":1}]`, "[]", []int{102}, false},
		{"unidentified release", `[{"seriesId":24}]`, "[]", nil, false},
		{"no queue response", "null", "[]", nil, true},
		{"active episode", `[]`, `[{"name":"EpisodeSearch","status":"started","body":{"episodeIds":[105]}},{"name":"SeriesSearch","status":"completed","body":{"seriesId":24}}]`, []int{102}, false},
		{"active season", `[]`, `[{"name":"SeasonSearch","status":"queued","body":{"seriesId":24,"seasonNumber":1}},{"name":"SeriesSearch","status":"queued","body":{"seriesId":45}}]`, []int{105}, false},
		{"active series", `[]`, `[{"name":"SeriesSearch","status":"started","body":{"seriesId":24}}]`, nil, false},
		{"missing episodes", `[]`, `[{"name":"MissingEpisodeSearch","status":"started"}]`, nil, false},
		{"ambiguous episode", `[]`, `[{"name":"EpisodeSearch","status":"started","body":{}}]`, nil, true},
		{"no commands response", `[]`, "null", nil, true},
		{"queue covers all while commands offline", `[{"seriesId":24,"episodeId":102},{"seriesId":24,"episodeId":105}]`, "null", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSonarr(t, true,
				fakeSeason{Number: 1, Monitored: true, Episodes: 4, Files: 1, FirstAired: "2001-01-01"},
				fakeSeason{Number: 2, Monitored: true, Episodes: 1, FirstAired: "2002-01-01"})
			f.episodes[2].AirDate = "2999-01-01"
			f.episodes[3].AirDate = ""
			f.queue = tc.queue
			s := httptest.NewServer(sonarrV4(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v3/command" {
					_, _ = w.Write([]byte(tc.commands))
					return
				}
				if r.URL.Path == "/api/v3/queue/details" && r.URL.Query().Get("seriesId") != "24" {
					t.Errorf("wrong series: %s", r.URL)
				}
				f.ServeHTTP(w, r)
			}))
			result, err := f.submitWith(s, Request{Seasons: []int{1, 2}}, nil)
			s.Close()
			if err != nil || result.ExternalID != "24" || (result.ExternalStatus == EntrySearchUnconfirmed) != tc.warning {
				t.Fatalf("result %+v, %v; want warning %v", result, err, tc.warning)
			}
			if len(tc.want) == 0 && len(f.commands) == 0 {
				return
			}
			if len(f.commands) != 1 || f.commands[0]["name"] != "EpisodeSearch" || !slices.Equal(episodeIDs(f.commands[0]), tc.want) {
				t.Fatalf("commands %v, want episode IDs %v", f.commands, tc.want)
			}
		})
	}
}

func TestSonarrReuseNoEpisodeID(t *testing.T) {
	f := newFakeSonarr(t, true, fakeSeason{Number: 1, Monitored: true, Episodes: 1, FirstAired: "2004-01-02"})
	f.episodes[0].ID = 0
	result := f.submit(t, []int{1}, nil)
	if len(f.commands) != 0 || result.ExternalStatus != EntrySearchUnconfirmed {
		t.Fatalf("unidentified episode: %+v commands %v", result, f.commands)
	}
}
