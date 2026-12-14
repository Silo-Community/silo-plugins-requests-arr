package router

import (
	"encoding/json"
	"fmt"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
				case "/api/v3/queue/details":
					fmt.Fprint(w, "[]")
				case "/api/v3/" + path + "/91":
					fmt.Fprint(w, `{"id":91,"hasFile":false,"seasons":[{"seasonNumber":1,"monitored":true}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			c := sibConn("selected", map[string]any{"service_kind": kind, "root_folder": "/regular", "quality_profile_id": 1, "anime_enabled": true, "anime_root_folder": "/anime", "anime_quality_profile_id": 3, "is_default": true})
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
