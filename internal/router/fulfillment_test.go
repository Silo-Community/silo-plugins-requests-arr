package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPlanExplicitAndDelegatedArr(t *testing.T) {
	c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1, "is_default": false})
	c.BaseUrl = "http://radarr-fixture"
	c.ApiKey = "secret"
	c.Config.Fields["api_key"] = structpb.NewStringValue("private-key")
	d, err := New().DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Connection: c})
	if err != nil || len(d.GetMediaTypes()) != 1 || d.MediaTypes[0] != "movie" || d.GetSupportsSeasons() || len(d.Variants) != 1 || !d.Variants[0].IsDefault || d.Variants[0].Id != "standard" {
		t.Fatalf("description %v: %v", d, err)
	}
	other := sibConn("default", map[string]any{"service_kind": "radarr", "root_folder": "/default", "quality_profile_id": 2, "is_default": true})
	other.BaseUrl = "http://default-fixture"
	overrides, _ := structpb.NewStruct(map[string]any{"root_folder": "/requested", "quality_profile_id": "3"})
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}, Connections: []*pb.RouterConnection{other, c}, Actions: []*pb.FulfillmentAction{{Id: "explicit", ConnectionId: c.Id, VariantId: "standard", Overrides: overrides}, {Id: "delegated", VariantId: "standard"}, {Id: "duplicate", ConnectionId: c.Id, VariantId: "standard"}}}
	p, err := New().Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 2 || len(p.Omissions) != 1 || p.Omissions[0].ActionId != "duplicate" {
		t.Fatalf("plan %v, %v", p, err)
	}
	if strings.Contains(p.String(), c.ApiKey) || strings.Contains(p.String(), c.BaseUrl) || strings.Contains(p.String(), "private-key") {
		t.Fatal("plan includes private connection data")
	}
	if p.Jobs[0].ConnectionId != "films" || p.Jobs[1].ConnectionId != "default" || p.Jobs[0].Settings.AsMap()["root_folder"] != "/requested" || c.Config.AsMap()["root_folder"] != "/movies" {
		t.Fatalf("routing or override lost: %v, %v", p, c.Config)
	}
	req.Actions[0].Overrides, _ = structpb.NewStruct(map[string]any{"service_kind": "sonarr", "is_default": true})
	v, err := New().ValidateDestination(t.Context(), &pb.ValidateDestinationRequest{Action: req.Actions[0], Connection: c, MediaType: "movie"})
	if err != nil || len(v.GetFieldErrors()) != 2 {
		t.Fatalf("accepted forbidden overrides %v %v", v, err)
	}
}

func TestExecuteArrOrderWithFrozenSettings(t *testing.T) {
	for _, kind := range []string{"radarr", "sonarr"} {
		t.Run(kind, func(t *testing.T) {
			media, path, id := "movie", "movie", "tmdb"
			if kind == "sonarr" {
				media, path, id = "series", "series", "tvdb"
			}
			writes := make(chan map[string]any, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "new-key" {
					t.Error("wrong credential")
				}
				switch r.URL.Path {
				case "/api/v3/" + path:
					if r.Method == "POST" {
						var b map[string]any
						_ = json.NewDecoder(r.Body).Decode(&b)
						writes <- b
						fmt.Fprintf(w, `{"id":91,"%sId":42}`, id)
					} else if len(writes) == 0 {
						fmt.Fprint(w, "[]")
					} else {
						fmt.Fprintf(w, `[{"id":91,"%sId":42,"qualityProfileId":3,"monitored":true,"seasons":[{"seasonNumber":1,"monitored":true}]}]`, id)
					}
				case "/api/v3/movie/lookup/tmdb":
					fmt.Fprint(w, `{"tmdbId":42}`)
				case "/api/v3/series/lookup":
					fmt.Fprint(w, `[{"tvdbId":42,"seasons":[{"seasonNumber":1},{"seasonNumber":2}]}]`)
				case "/api/v3/episode":
					_, _ = fmt.Fprint(w, `[{"id":11,"seasonNumber":1,"monitored":true}]`)
				case "/api/v3/queue/details":
					fmt.Fprint(w, "[]")
				case "/api/v3/" + path + "/91":
					fmt.Fprintf(w, `{"id":91,"%sId":42,"hasFile":false,"seasons":[{"seasonNumber":1,"monitored":true}]}`, id)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			c := sibConn("selected", map[string]any{"service_kind": kind, "root_folder": "/regular", "quality_profile_id": 1, "anime_enabled": true, "anime_root_folder": "/anime", "anime_quality_profile_id": 3, "is_default": true})
			alias, wire := "search_for_movie", "searchForMovie"
			if kind == "sonarr" {
				alias, wire = "search_for_missing_episodes", "searchForMissingEpisodes"
				c.Config.Fields["search_for_cutoff_unmet"] = structpb.NewBoolValue(true)
			}
			c.Config.Fields[alias] = structpb.NewBoolValue(false)
			c.Config.Fields["search_on_add"] = structpb.NewBoolValue(true)
			c.BaseUrl = srv.URL
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: media, ExternalIds: map[string]string{id: "42"}, IsAnime: true}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{{Id: "order", VariantId: "standard"}}}
			if kind == "sonarr" {
				req.Request.Seasons = []int32{1}
				req.ExactSeasons = true
			}
			s := New()
			plan, err := s.Plan(t.Context(), req)
			if err != nil || len(plan.GetJobs()) != 1 || len(writes) > 0 {
				t.Fatalf("plan %v, %v", plan, err)
			}
			c.ApiKey = "new-key"
			c.Config.Fields["anime_root_folder"] = structpb.NewStringValue("/changed")
			c.Config.Fields[alias] = structpb.NewBoolValue(true)
			ops := []*pb.FulfillmentOperation{{OperationKey: "order1", TargetId: "target1", Job: plan.Jobs[0]}}
			res, err := s.Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
			if err != nil || len(res.GetResults()) != 1 || res.Results[0].ExternalId != "91" || len(writes) != 1 {
				t.Fatalf("submit %v, %v", res, err)
			}
			st, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
			if err != nil || len(st.GetResults()) != 1 || st.Results[0].ExternalId != "91" || len(writes) != 1 {
				t.Fatalf("recovery %v, %v", st, err)
			}
			b := <-writes
			options := b["addOptions"].(map[string]any)
			if options[wire] != false || kind == "sonarr" && options["searchForCutoffUnmetEpisodes"] != true {
				t.Fatalf("lost imported search preferences: %v", options)
			}
			if b["qualityProfileId"] != float64(3) || b["rootFolderPath"] != "/anime" {
				t.Fatalf("wrong request %v", b)
			}
			if kind == "sonarr" {
				seasons := b["seasons"].([]any)
				if b["seriesType"] != "anime" || seasons[0].(map[string]any)["monitored"] != true || seasons[1].(map[string]any)["monitored"] != false {
					t.Fatalf("wrong series request %v", b)
				}
			}
		})
	}
}

func TestDescribeNewSonarr(t *testing.T) {
	srv := arrServer(t, "Sonarr", http.StatusOK)
	c := connTo(t, srv.URL, "")
	d, err := New().DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Connection: c, Probe: true})
	if err != nil || d.GetSuggestedConfig().AsMap()["service_kind"] != "sonarr" || !d.GetSupportsSeasons() || c.Config.AsMap()["service_kind"] != "" {
		t.Fatalf("bad suggestion %v %v", d, err)
	}
}

func TestReuseMovieWithUnconfirmedSearch(t *testing.T) {
	var searches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/movie":
			_, _ = fmt.Fprint(w, `[{"id":91,"tmdbId":42,"qualityProfileId":1,"monitored":true,"hasFile":false}]`)
		case "GET /api/v3/movie/91":
			_, _ = fmt.Fprint(w, `{"id":91,"tmdbId":42,"hasFile":false}`)
		case "GET /api/v3/queue/details", "GET /api/v3/command":
			_, _ = fmt.Fprint(w, "[]")
		case "POST /api/v3/command":
			if searches.Add(1) == 1 {
				// Radarr accepted the command but never replied.
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
				return
			}
			w.WriteHeader(502)
		default:
			t.Errorf("unexpected operation %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1, "is_default": true})
	c.BaseUrl, c.ApiKey = srv.URL, "key"
	d := &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}
	cs := []*pb.RouterConnection{c}
	s := New()
	op := &pb.FulfillmentOperation{TargetId: "t1", OperationKey: "k1", Job: &pb.FulfillmentJob{ConnectionId: c.Id, VariantId: "standard", Settings: c.Config}}
	ops := []*pb.FulfillmentOperation{op}
	sub := &pb.SubmitRequest{Request: d, Connections: cs, Operations: ops}
	short, done := context.WithTimeout(t.Context(), 750*time.Millisecond)
	defer done()
	skipped, err := s.Submit(short, sub)
	if err != nil || len(skipped.GetResults()) != 1 || skipped.Results[0].GetDiagnostic().GetCode() != "search_unconfirmed" || skipped.Results[0].ExternalId != "91" || searches.Load() != 0 || short.Err() != nil {
		t.Fatalf("insufficient search budget: %v, %v; searches %d", skipped, err, searches.Load())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	res, err := s.Submit(ctx, sub)
	if ctx.Err() != nil {
		t.Fatalf("optional search exhausted the RPC deadline: %v", ctx.Err())
	}
	if err != nil || len(res.GetResults()) != 1 || res.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT || res.Results[0].GetDiagnostic().GetCode() != "search_unconfirmed" || res.Results[0].ExternalId != "91" || searches.Load() != 1 {
		t.Fatalf("submit: %v, %v; searches %d", res, err, searches.Load())
	}
	recovered, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: d, Connections: cs, Operations: ops})
	if err != nil || len(recovered.GetResults()) != 1 || recovered.Results[0].ExternalId != "91" || searches.Load() != 1 {
		t.Fatalf("recovery: %v, %v; searches %d", recovered, err, searches.Load())
	}
	legacy, err := s.Fulfill(t.Context(), &pb.FulfillRequest{Request: d, Connections: cs, Qualities: []*pb.RequestedQuality{{Id: "1080p"}}})
	if err != nil || len(legacy.GetTargets()) != 1 || legacy.Targets[0].ExternalStatus != "existing_search_unconfirmed" || searches.Load() != 2 {
		t.Fatalf("legacy: %v, %v; searches %d", legacy, err, searches.Load())
	}
}

func TestReuseUnmonitoredMovieKeepsConnectionPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/movie":
			fmt.Fprint(w, `[{"id":91,"tmdbId":42,"qualityProfileId":1,"monitored":false,"hasFile":false}]`)
		case "GET /api/v3/queue/details":
			fmt.Fprint(w, "[]")
		case "GET /api/v3/movie/91":
			fmt.Fprint(w, `{"id":91,"tmdbId":42,"monitored":false,"hasFile":false}`)
		default:
			t.Errorf("unexpected operation %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1, "is_default": true, "monitored": false, "search_on_add": false})
	c.BaseUrl, c.ApiKey = srv.URL, "key"
	d := &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "42"}}
	cs := []*pb.RouterConnection{c}
	s := New()
	legacy, err := s.Fulfill(t.Context(), &pb.FulfillRequest{Request: d, Connections: cs, Qualities: []*pb.RequestedQuality{{Id: "1080p"}}})
	if err != nil || len(legacy.GetTargets()) != 1 || legacy.Targets[0].ExternalStatus != "existing" {
		t.Errorf("legacy: %v, %v", legacy, err)
	}
	plan, err := s.Plan(t.Context(), &pb.PlanRequest{Request: d, Connections: cs, Actions: []*pb.FulfillmentAction{{Id: "movie", ConnectionId: c.Id, VariantId: "standard"}}})
	if err != nil || len(plan.GetJobs()) != 1 {
		t.Fatalf("plan: %v,%v", plan, err)
	}
	c.Config.Fields["monitored"] = structpb.NewBoolValue(true)
	c.Config.Fields["search_on_add"] = structpb.NewBoolValue(true)
	ops := []*pb.FulfillmentOperation{{TargetId: "t1", OperationKey: "k1", Job: plan.Jobs[0]}}
	res, err := s.Submit(t.Context(), &pb.SubmitRequest{Request: d, Connections: cs, Operations: ops})
	if err != nil || len(res.GetResults()) != 1 || res.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT || res.Results[0].ExternalId != "91" {
		t.Fatalf("submit: %v, %v", res, err)
	}
	recovered, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: d, Connections: cs, Operations: ops})
	if err != nil || len(recovered.GetResults()) != 1 || recovered.Results[0].ExternalId != "91" {
		t.Fatalf("lost unmonitored movie: %v, %v", recovered, err)
	}
}

func TestReuseSonarrSpecialWithUnconfirmedSearch(t *testing.T) {
	var searches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const series = `{"id":91,"tvdbId":42,"qualityProfileId":1,"monitored":true,"seasons":[{"seasonNumber":0,"monitored":true},{"seasonNumber":1,"monitored":false}]}`
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/series":
			_, _ = fmt.Fprint(w, "["+series+"]")
		case "GET /api/v3/series/91":
			_, _ = fmt.Fprint(w, series)
		case "GET /api/v3/episode":
			if r.URL.Query().Get("seasonNumber") != "0" {
				t.Errorf("unrelated episodes queried %s", r.URL)
			}
			_, _ = fmt.Fprint(w, `[{"id":22,"seasonNumber":0,"monitored":true,"airDate":"2000-01-01"}]`)
		case "GET /api/v3/queue/details", "GET /api/v3/command":
			_, _ = fmt.Fprint(w, "[]")
		case "POST /api/v3/command":
			searches.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected operation %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := sibConn("shows", map[string]any{"service_kind": "sonarr", "root_folder": "/tv", "quality_profile_id": 1})
	c.BaseUrl, c.ApiKey = srv.URL, "key"
	req := &pb.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tvdb": "42"}, Seasons: []int32{0}}
	op := &pb.FulfillmentOperation{TargetId: "t1", OperationKey: "order", Job: &pb.FulfillmentJob{ConnectionId: c.Id, VariantId: "standard", Settings: c.Config}}
	res, err := New().Submit(t.Context(), &pb.SubmitRequest{Request: req, Connections: []*pb.RouterConnection{c}, Operations: []*pb.FulfillmentOperation{op}})
	if err != nil || len(res.GetResults()) != 1 || res.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT || res.Results[0].ExternalId != "91" || res.Results[0].GetDiagnostic().GetCode() != "search_unconfirmed" || searches.Load() != 1 {
		t.Fatalf("uncertain search: %v %v %d", res, err, searches.Load())
	}
}
