package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// Fulfill hands the descriptor's seasons to Sonarr, normalized, and they take
// precedence over the connection's monitor policy.
func TestFulfillSeriesSendsRequestedSeasons(t *testing.T) {
	var posted struct {
		Seasons []struct {
			SeasonNumber int  `json:"seasonNumber"`
			Monitored    bool `json:"monitored"`
		} `json:"seasons"`
		AddOptions map[string]any `json:"addOptions"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/series" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/v3/series/lookup":
			_, _ = w.Write([]byte(`[{"title":"Doctor Who","tvdbId":76107,"seasons":[{"seasonNumber":0},{"seasonNumber":1},{"seasonNumber":2},{"seasonNumber":3}]}]`))
		case r.URL.Path == "/api/v3/series" && r.Method == http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Errorf("decode posted series: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":9,"tvdbId":76107}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg, err := structpb.NewStruct(map[string]any{
		"service_kind": "sonarr", "is_default": true, "root_folder": "/tv",
		"quality_profile_id": float64(1), "monitor": "all",
	})
	if err != nil {
		t.Fatalf("structpb: %v", err)
	}
	resp, err := New().Fulfill(context.Background(), &pluginv1.FulfillRequest{
		CapabilityId: "arr",
		Request: &pluginv1.RequestDescriptor{
			MediaType:   "series",
			ExternalIds: map[string]string{"tvdb": "76107"},
			Title:       "Doctor Who",
			Seasons:     []int32{3, 1, 3, -1},
		},
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}},
		Connections: []*pluginv1.RouterConnection{{Id: "c1", BaseUrl: srv.URL, ApiKey: "k", Config: cfg}},
	})
	if err != nil {
		t.Fatalf("Fulfill: %v", err)
	}
	if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetStatus() != "queued" {
		t.Fatalf("targets = %+v msg=%q, want one queued target", resp.GetTargets(), resp.GetMessage())
	}
	var monitored []int
	for _, s := range posted.Seasons {
		if s.Monitored {
			monitored = append(monitored, s.SeasonNumber)
		}
	}
	if !slices.Equal(monitored, []int{1, 3}) {
		t.Fatalf("monitored seasons = %v, want [1 3]", monitored)
	}
	if _, ok := posted.AddOptions["monitor"]; ok {
		t.Fatalf("addOptions.monitor = %v, want unset for a season request", posted.AddOptions["monitor"])
	}
}

func TestDescriptorSeasonsOnlyApplyToSeries(t *testing.T) {
	movie := descriptorToRequest(&pluginv1.RequestDescriptor{MediaType: "movie", Seasons: []int32{1}})
	if movie.Seasons != nil {
		t.Fatalf("movie seasons = %v, want none", movie.Seasons)
	}
	whole := descriptorToRequest(&pluginv1.RequestDescriptor{MediaType: "series"})
	if whole.Seasons != nil {
		t.Fatalf("whole-series seasons = %v, want none", whole.Seasons)
	}
	specials := descriptorToRequest(&pluginv1.RequestDescriptor{MediaType: "series", Seasons: []int32{2, 0, 2}})
	if !slices.Equal(specials.Seasons, []int{0, 2}) {
		t.Fatalf("seasons = %v, want [0 2]", specials.Seasons)
	}
}

// A slow second connection must not discard the first target or cause Silo
// to submit its searches again. With no successful target Silo can retry.
func TestFulfillDatedSeasonsPreservesSuccessfulTier(t *testing.T) {
	const series = `{"id":24,"tvdbId":42,"monitored":true,"seasons":[{"seasonNumber":1,"monitored":true},{"seasonNumber":2,"monitored":true}]}`
	var searches []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hd/api/v3/series":
			_, _ = w.Write([]byte("[" + series + "]"))
		case "/hd/api/v3/series/24":
			_, _ = w.Write([]byte(series))
		case "/hd/api/v3/episode":
			if r.URL.Query().Get("seasonNumber") == "1" {
				_, _ = w.Write([]byte(`[{"id":1,"seasonNumber":1,"monitored":true,"airDate":"2024-01-01"}]`))
			} else {
				_, _ = w.Write([]byte(`[
					{"id":2,"seasonNumber":2,"monitored":true,"airDate":"2024-02-01"},
					{"id":3,"seasonNumber":2,"monitored":true,"airDate":"2024-02-02"},
					{"id":4,"seasonNumber":2,"monitored":true,"airDate":"2024-02-03"}
				]`))
			}
		case "/hd/api/v3/queue/details", "/hd/api/v3/command":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("[]"))
				return
			}
			var command struct{ EpisodeIDs []int }
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				t.Error(err)
			}
			searches = append(searches, command.EpisodeIDs...)
		case "/uhd/api/v3/series":
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated) // ID not visible yet.
			} else {
				_, _ = w.Write([]byte("[]"))
			}
		case "/uhd/api/v3/series/lookup":
			_, _ = w.Write([]byte("[" + series + "]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	hd := sibConn("hd", map[string]any{"service_kind": "sonarr", "is_default": true, "quality_profile_id": 1})
	uhd := sibConn("uhd", map[string]any{"service_kind": "sonarr", "is_default_4k": true, "quality_profile_id": 1, "metadata_language": 1})
	hd.BaseUrl, uhd.BaseUrl = server.URL+"/hd", server.URL+"/uhd"
	hd.ApiKey, uhd.ApiKey = "k", "k"
	req := &pluginv1.FulfillRequest{
		Request: &pluginv1.RequestDescriptor{
			MediaType: "series", ExternalIds: map[string]string{"tvdb": "42"}, Seasons: []int32{1},
			SeasonDetails: []*pluginv1.RequestedSeason{{Number: 1, FirstAirDate: "2024-01-01", EpisodeCount: 4}},
		},
		Connections: []*pluginv1.RouterConnection{hd, uhd},
		Qualities:   []*pluginv1.RequestedQuality{{Id: "1080p"}, {Id: "2160p", Is4K: true}},
	}
	resp, err := New().Fulfill(t.Context(), req)
	if err != nil || len(resp.GetTargets()) != 2 || resp.Targets[0].ExternalId != "24" || resp.Targets[0].ExternalStatus != "existing" || resp.Targets[1].Status != "failed" {
		t.Errorf("mixed result = %v, %v", resp, err)
	}
	if !slices.Equal(searches, []int{1, 2, 3, 4}) {
		t.Errorf("searched episodes = %v, want [1 2 3 4]", searches)
	}
	req.Qualities = req.Qualities[1:]
	if _, err := New().Fulfill(t.Context(), req); status.Code(err) != codes.Unavailable {
		t.Fatalf("single pending tier = %v, want Unavailable", err)
	}
}
