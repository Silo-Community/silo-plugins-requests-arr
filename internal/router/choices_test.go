package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	var changed atomic.Bool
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
			resolution := 2160
			if changed.Load() {
				resolution = 1080
			}
			_, _ = fmt.Fprintf(w, `[{"id":2,"name":"Balanced"},{"id":7,"name":"High","items":[{"allowed":true,"quality":{"resolution":%d}}]}]`, resolution)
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
	c := sibConn("cinema", map[string]any{"service_kind": "radarr", "is_4k": true, "root_folder": "/films", "quality_profile_id": 2})
	c.BaseUrl, c.ApiKey = srv.URL, "test"
	a := &pb.FulfillmentAction{Id: "films", ConnectionId: c.Id, VariantId: "uhd"}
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
	changed.Store(true)
	sub.Operations[0].TargetId, sub.Operations[0].OperationKey = "changed", "changed"
	out, err = s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || writes.Load() != 1 {
		t.Fatalf("profile changed resolution before submit %v: %v", out, err)
	}
	if updated, err := s.Plan(t.Context(), req); err != nil || len(updated.GetJobs()) != 0 || len(updated.GetOmissions()) != 1 {
		t.Fatalf("profile incompatible with requested version accepted: %v: %v", updated, err)
	}
	// Changing just a folder must not reinterpret a locked route override
	// as an explicit profile choice. Still recheck the profile's existence.
	a.Overrides, _ = structpb.NewStruct(map[string]any{"quality_profile_id": 7})
	a.Choices, _ = structpb.NewStruct(map[string]any{"root_folder": "/foreign"})
	folderPlan, err := s.Plan(t.Context(), req)
	if err != nil || len(folderPlan.GetJobs()) != 1 {
		t.Fatalf("folder-only plan %v: %v", folderPlan, err)
	}
	sub.Operations[0] = &pb.FulfillmentOperation{TargetId: "folder", OperationKey: "folder", Job: folderPlan.Jobs[0]}
	out, err = s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].ExternalId != "91" || writes.Load() != 2 {
		t.Fatalf("folder-only choice changed the locked profile %v: %v", out, err)
	}
	stale.Store(true)
	sub.Operations[0].TargetId, sub.Operations[0].OperationKey = "t2", "o2"
	out, err = s.Submit(t.Context(), sub)
	if err != nil || out.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || writes.Load() != 2 {
		t.Fatalf("stale profile submitted %v: %v", out, err)
	}
}

func TestRequestProfilesRespectAllowedQualities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = fmt.Fprint(w, `[{"path":"/library"}]`)
		case "/api/v3/qualityprofile":
			_, _ = fmt.Fprint(w, `[
				{"id":1,"name":"4K","items":[{"allowed":true,"quality":{"resolution":1080}},{"allowed":false,"quality":{"resolution":2160}}]},
				{"id":2,"name":"HD","items":[{"allowed":true,"items":[{"allowed":true,"quality":{"resolution":2160}},{"allowed":false,"quality":{"resolution":720}}]},{"allowed":false,"items":[{"allowed":true,"quality":{"resolution":1080}}]}]},
				{"id":3,"name":"Mixed","items":[{"allowed":true,"quality":{"resolution":2160}},{"allowed":true,"quality":{"resolution":720}}]},
				{"id":4,"name":"Unavailable metadata"},
				{"id":5,"name":"Incomplete","items":[{"allowed":true,"quality":{"resolution":0}},{"allowed":true,"quality":{"resolution":720}}]},
				{"id":6,"name":"Unknown resolution","items":[{"allowed":true,"quality":{"resolution":0}}]},
				{"id":7,"name":"8K","items":[{"allowed":true,"quality":{"resolution":4320}}]}
			]`)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	s := New()
	for _, tc := range []struct {
		kind, media, version string
		want                 []string
	}{
		{"sonarr", "series", "standard", []string{"1", "3", "4", "5", "6"}},
		{"radarr", "movie", "uhd", []string{"2", "3", "4", "6"}},
	} {
		c := sibConn("arr", map[string]any{"service_kind": tc.kind, "is_4k": tc.version == "uhd", "quality_profile_id": 1, "root_folder": "/library"})
		c.BaseUrl, c.ApiKey = srv.URL, "key"
		a := &pb.FulfillmentAction{ConnectionId: c.Id, VariantId: tc.version}
		d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{MediaType: tc.media, Connection: c, Action: a})
		if err != nil || fulfillment.ValidateDescription(d) != nil || len(d.Diagnostics) != 0 {
			t.Fatalf("description %v: %v", d, err)
		}
		for _, fields := range [][]*pb.AdminFormField{d.RequesterFields, d.ApproverFields} {
			var got []string
			for _, o := range fields[0].Options {
				got = append(got, o.Value)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s selectable profiles %q, want %q", tc.kind, got, tc.want)
			}
		}
	}
}

func TestExistingTitleHonorsChosenSettings(t *testing.T) {
	for _, tc := range []struct {
		name, media, profile, folder string
		addStatus                    int
		change, reject               bool
	}{
		{name: "movie profile", media: "movie", profile: "7", reject: true},
		{name: "movie folder conflict", media: "movie", profile: "2", folder: "/other", addStatus: 409, reject: true},
		{name: "movie lost add", media: "movie", profile: "7", addStatus: 502},
		{name: "movie empty add", media: "movie", profile: "7", addStatus: 201},
		{name: "automatic movie", media: "movie"},
		{name: "automatic movie profile after lost add", media: "movie", addStatus: 502},
		{name: "series profile", media: "series", profile: "7", reject: true},
		{name: "series folder conflict", media: "series", profile: "2", folder: "/other", addStatus: 409, reject: true},
		{name: "series rate limited add", media: "series", profile: "7", addStatus: 429},
		{name: "series empty add", media: "series", profile: "7", addStatus: 201},
		{name: "automatic series profile after lost add", media: "series", addStatus: 502},
		{name: "series changed before monitoring", media: "series", profile: "2", change: true, reject: true},
		{name: "movie matches selected profile only", media: "movie", profile: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, id := "radarr", "tmdb"
			var seasons []int32
			if tc.media == "series" {
				kind, id, seasons = "sonarr", "tvdb", []int32{1}
			}
			var adds, edits atomic.Int32
			path := "/api/v3/" + tc.media
			existing := fmt.Sprintf(`{"id":91,"%sId":123,"qualityProfileId":2,"rootFolderPath":"/films","monitored":true,"hasFile":true,"seasons":[{"seasonNumber":1,"monitored":false}]}`, id)
			if tc.addStatus != 0 && tc.profile == "" {
				// Automatic adoption can keep an existing profile. Resolving a
				// lost add needs the profile that was actually submitted.
				existing = strings.Replace(existing, `"monitored":false`, `"monitored":true`, 1)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					if tc.addStatus != 0 && r.URL.Path == path && r.Method == http.MethodPost {
						adds.Add(1)
						w.WriteHeader(tc.addStatus)
						return
					}
					edits.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var body string
				switch r.URL.Path {
				case "/api/v3/rootfolder":
					body = `[{"path":"/films"},{"path":"/other"}]`
				case "/api/v3/qualityprofile":
					body = `[{"id":2,"name":"Balanced"},{"id":7,"name":"High"}]`
				case path:
					body = "[" + existing + "]"
					if tc.addStatus != 0 && adds.Load() == 0 {
						body = "[]"
					}
				case "/api/v5/settings/metadata":
					http.NotFound(w, r)
					return
				case "/api/v3/series/lookup":
					body = `[{"tvdbId":123,"seasons":[{"seasonNumber":1}]}]`
				case "/api/v3/episode":
					body = "[]"
				case "/api/v3/series/91":
					body = existing
					if tc.change {
						body = strings.Replace(existing, `"qualityProfileId":2`, `"qualityProfileId":7`, 1)
					}
				case "/api/v3/queue/details":
					body = "[]"
				case "/api/v3/movie/91":
					body = existing
				case "/api/v3/movie/lookup/tmdb":
					body = `{"tmdbId":123}`
				default:
					t.Errorf("unexpected probe %s", r.URL.Path)
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			c := sibConn("arr", map[string]any{"service_kind": kind, "quality_profile_id": 7, "root_folder": "/other"})
			c.BaseUrl, c.ApiKey = srv.URL, "key"
			options := map[string]any{}
			if tc.profile != "" {
				options["quality_profile_id"] = tc.profile
			}
			if tc.folder != "" {
				options["root_folder"] = tc.folder
			}
			choices, _ := structpb.NewStruct(options)
			a := &pb.FulfillmentAction{Id: "one", ConnectionId: c.Id, VariantId: "standard", Choices: choices}
			req := &pb.PlanRequest{Request: &pb.RequestDescriptor{MediaType: tc.media, ExternalIds: map[string]string{id: "123"}, Seasons: seasons}, Connections: []*pb.RouterConnection{c}, Actions: []*pb.FulfillmentAction{a}}
			s := New()
			plan, err := s.Plan(t.Context(), req)
			if err != nil || len(plan.GetJobs()) != 1 {
				t.Fatalf("plan %v: %v", plan, err)
			}
			ops := []*pb.FulfillmentOperation{{TargetId: "t1", OperationKey: "o1", Job: plan.Jobs[0]}}
			res, err := s.Submit(t.Context(), &pb.SubmitRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
			if err != nil || len(res.GetResults()) != 1 || edits.Load() != 0 || adds.Load() > 1 || (tc.addStatus != 0) != (adds.Load() == 1) {
				t.Fatalf("unexpected writes: adds %d, edits %d, result %v: %v", adds.Load(), edits.Load(), res, err)
			}
			got := res.Results[0]
			if tc.reject {
				if tc.addStatus != 0 {
					recovered, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: ops})
					if err != nil || len(recovered.GetResults()) != 0 {
						t.Fatalf("recovered title in another folder: %v, %v", recovered, err)
					}
				}
				if got.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || got.GetDiagnostic().GetCode() != "choices" || got.ExternalId != "" {
					t.Fatalf("adopted mismatched title %v", got)
				}
			} else if tc.addStatus != 0 {
				if got.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN || got.ExternalId != "" || got.GetDiagnostic().GetRetryable() {
					t.Fatalf("adopted an ambiguous add with conflicting settings: %v", got)
				}
			} else if got.ExternalId != "91" || got.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT || got.Status != "queued" {
				t.Fatalf("expected adoption %v", got)
			}
		})
	}
}
