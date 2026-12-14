package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestArrRequestOptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			fmt.Fprint(w, `[{"path":"/library/anime"},{"path":"/library/series"}]`)
		case "/api/v3/qualityprofile":
			fmt.Fprint(w, `[{"id":2,"name":"Balanced"},{"id":3,"name":"Anime"}]`)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := sibConn("tv", map[string]any{"service_kind": "sonarr", "quality_profile_id": 2, "root_folder": "/library/series", "anime_enabled": true, "anime_quality_profile_id": 3, "anime_root_folder": "/library/anime"})
	c.BaseUrl = srv.URL
	c.ApiKey = "key"
	r := &pb.DescribeConnectionRequest{Connection: c, MediaType: "series", Request: &pb.RequestDescriptor{IsAnime: true}, Source: "standard"}
	s := New()
	d, err := s.DescribeConnection(t.Context(), r)
	if err != nil || len(d.GetApproverFields()) != 2 || len(d.GetRequesterFields()) != 2 {
		t.Fatalf("missing policy fields %v: %v", d, err)
	}
	r.Action = &pb.FulfillmentAction{ConnectionId: c.Id, VariantId: "standard"}
	for _, tc := range []struct{ source, profile, root string }{
		{"standard", "3", "/library/anime"},
		{"advanced", "2", "/library/series"},
	} {
		r.Source = tc.source
		d, err = s.DescribeConnection(t.Context(), r)
		if err != nil || fulfillment.ValidateDescription(d) != nil || len(d.GetDiagnostics()) > 0 {
			t.Fatalf("options %v: %v", d, err)
		}
		for _, fields := range [][]*pb.AdminFormField{d.RequesterFields, d.ApproverFields} {
			defaults := map[string]string{}
			for _, f := range fields {
				if len(f.Options) != 2 || strings.Contains(f.Options[0].Label, "/library") {
					t.Fatalf("invalid field %v", f)
				}
				defaults[f.Key] = f.DefaultValue.GetStringValue()
			}
			if defaults["root_folder"] != tc.root || defaults["quality_profile_id"] != tc.profile {
				t.Fatalf("%s defaults %v", tc.source, defaults)
			}
		}
	}
	r.Action.Overrides, _ = structpb.NewStruct(map[string]any{"quality_profile_id": "3"})
	d, err = s.DescribeConnection(t.Context(), r)
	if err != nil || d.RequesterFields[0].DefaultValue.GetStringValue() != "3" {
		t.Fatalf("route profile lost %v: %v", d, err)
	}
}

func TestArrChoiceSubmission(t *testing.T) {
	var stale atomic.Bool
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			fmt.Fprint(w, `[{"path":"/films"},{"path":"/foreign"}]`)
		case "/api/v3/qualityprofile":
			if stale.Load() {
				fmt.Fprint(w, `[{"id":2,"name":"Balanced"}]`)
				return
			}
			fmt.Fprint(w, `[{"id":2,"name":"Balanced"},{"id":7,"name":"High"}]`)
		case "/api/v3/movie/lookup/tmdb":
			fmt.Fprint(w, `{"tmdbId":123}`)
		case "/api/v3/movie":
			if r.Method == "GET" {
				fmt.Fprint(w, "[]")
				return
			}
			writes.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["qualityProfileId"] != float64(7) || body["rootFolderPath"] != "/foreign" {
				t.Errorf("different order sent %v: %v", body, err)
			}
			fmt.Fprint(w, `{"tmdbId":123,"id":91}`)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := sibConn("cinema", map[string]any{"service_kind": "radarr", "root_folder": "/films", "quality_profile_id": 2})
	c.BaseUrl, c.ApiKey = srv.URL, "test"
	a := &pb.FulfillmentAction{Id: "films", ConnectionId: c.Id, VariantId: "standard"}
	req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "123"}}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{a}}
	s := New()
	for _, bad := range []map[string]any{{"root_folder": "/missing"}, {"quality_profile_id": "9"}, {"quality_profile_id": 7}, {"service_kind": "sonarr"}} {
		a.Choices, _ = structpb.NewStruct(bad)
		if p, err := s.Plan(t.Context(), req); err != nil || len(p.GetJobs()) != 0 || len(p.GetOmissions()) != 1 {
			t.Fatalf("invalid choice accepted %v: %v", p, err)
		}
	}
	a.Choices, _ = structpb.NewStruct(map[string]any{"root_folder": "/foreign", "quality_profile_id": "7"})
	p, err := s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 || p.Jobs[0].Settings.AsMap()["quality_profile_id"] != float64(7) || p.Jobs[0].Settings.AsMap()["root_folder"] != "/foreign" {
		t.Fatalf("expected one typed job %v: %v", p, err)
	}
	sub := &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{{TargetId: "t1", OperationKey: "o1", Job: p.Jobs[0]}}}
	out, err := s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].ExternalId != "91" || writes.Load() != 1 {
		t.Fatalf("submit %v: %v", out, err)
	}
	stale.Store(true)
	sub.Operations[0].TargetId, sub.Operations[0].OperationKey = "t2", "o2"
	out, err = s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || writes.Load() != 1 {
		t.Fatalf("stale profile submitted %v: %v", out, err)
	}
}
