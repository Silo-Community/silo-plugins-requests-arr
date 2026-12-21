package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

var heightHost = &pb.FulfillmentHost{Evidence: []string{fulfillment.EvidenceHeight}}

func TestResultNegotiation(t *testing.T) {
	s := New()
	for _, tc := range []struct {
		name, kind, media, variant string
		configuration              map[string]any
		want                       *pb.FulfillmentAttributes
	}{
		{"regular", "radarr", "movie", "standard", map[string]any{}, &pb.FulfillmentAttributes{MaxHeight: 2159}},
		{"explicit UHD", "sonarr", "series", "uhd", map[string]any{"is_4k": true}, &pb.FulfillmentAttributes{Height: 2160}},
		{"imported default UHD", "radarr", "movie", "uhd", map[string]any{"is_default_4k": true}, &pb.FulfillmentAttributes{Height: 2160}},
		{"imported UHD string", "radarr", "movie", "uhd", map[string]any{"is_4k": "true"}, &pb.FulfillmentAttributes{Height: 2160}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := sibConn("id", tc.configuration)
			c.Config.Fields["service_kind"] = structpb.NewStringValue(tc.kind)
			req := &pb.DescribeConnectionRequest{Connection: c, MediaType: tc.media, Host: heightHost}
			d, err := s.DescribeConnection(t.Context(), req)
			if err != nil || fulfillment.ValidateDescriptionForHost(heightHost, d) != nil || len(d.GetVariants()) != 1 || len(d.Diagnostics) != 0 {
				t.Fatalf("negotiated description = %v, %v", d, err)
			}
			v := d.Variants[0]
			if v.Id != tc.variant || v.ResultId != tc.variant || !v.Requestable || !v.IsDefault || v.Is_4K || !proto.Equal(v.Attributes, tc.want) || d.FieldRoles["quality_profile_id"] != fulfillment.FieldRoleProfile || d.FieldRoles["root_folder"] != fulfillment.FieldRoleFolder {
				t.Fatalf("unexpected variant %v, roles %v", v, d.FieldRoles)
			}
			req.Host = &pb.FulfillmentHost{}
			if d, err = s.DescribeConnection(t.Context(), req); err == nil && (len(d.GetDiagnostics()) == 0 || len(d.GetVariants()) > 0) {
				t.Fatal("offered unprovable result")
			}
			req.Host = nil
			d, err = s.DescribeConnection(t.Context(), req)
			if err != nil || fulfillment.ValidateDescriptionForHost(nil, d) != nil || d.Variants[0].Is_4K != (tc.variant == "uhd") || len(d.FieldRoles) > 0 || d.Variants[0].Attributes != nil {
				t.Fatalf("legacy description %v, %v", d, err)
			}
		})
	}
}

func resultPlan(c *pb.RouterConnection) *pb.PlanRequest {
	return &pb.PlanRequest{
		CapabilityId: "arr", Host: heightHost, RequestId: "order", Source: "standard",
		Request:     &pb.RequestDescriptor{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "123"}},
		Connections: []*pb.RouterConnection{c},
		Actions:     []*pb.FulfillmentAction{{Id: "copy", ConnectionId: c.Id, VariantId: "standard", ResultId: "standard", Required: true, Attributes: &pb.FulfillmentAttributes{MaxHeight: 2159}}},
	}
}

func resultSubmission(req *pb.PlanRequest, job *pb.FulfillmentJob) *pb.SubmitRequest {
	op := &pb.FulfillmentOperation{TargetId: "target", OperationKey: "op", Job: job}
	return &pb.SubmitRequest{Host: req.Host, CapabilityId: req.CapabilityId, Request: req.Request, RequestId: req.RequestId, PlanRevision: 1, Connections: req.Connections, Operations: []*pb.FulfillmentOperation{op}}
}

func TestResultContractRejectsChangedAction(t *testing.T) {
	c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	c.BaseUrl, c.ApiKey = srv.URL, "key"
	s := New()
	for _, change := range []func(*pb.PlanRequest){
		func(req *pb.PlanRequest) { req.Actions[0].ResultId = "another" },
		func(req *pb.PlanRequest) { req.Actions[0].Attributes = nil },
		func(req *pb.PlanRequest) { req.Actions[0].Attributes.MaxHeight = 1080 },
		func(req *pb.PlanRequest) { req.Host = nil },
		func(req *pb.PlanRequest) { req.Host = &pb.FulfillmentHost{} },
	} {
		req := resultPlan(c)
		change(req)
		a := req.Actions[0]
		d, err := s.DescribeConnection(t.Context(), &pb.DescribeConnectionRequest{Host: req.Host, Connection: c, Action: a, MediaType: "movie"})
		if err == nil && len(d.GetDiagnostics()) == 0 {
			t.Errorf("stale description accepted %v", a)
		}
		v, err := s.ValidateDestination(t.Context(), &pb.ValidateDestinationRequest{Connection: c, Action: a, Host: req.Host, MediaType: "movie"})
		if err == nil && len(v.GetFieldErrors()) == 0 {
			t.Errorf("stale action accepted %v", a)
		}
		p, err := s.Plan(t.Context(), req)
		if err == nil && len(p.GetJobs()) != 0 {
			t.Errorf("plan accepted stale action %v", p)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("consulted upstream %d times before validating bound action", calls.Load())
	}
}

func TestImportedSearchOptionsRespectRouteOverride(t *testing.T) {
	for _, tc := range []struct{ kind, media, id, alias string }{
		{"radarr", "movie", "tmdb", "search_for_movie"},
		{"sonarr", "series", "tvdb", "search_for_missing_episodes"},
	} {
		c := sibConn("one", map[string]any{"service_kind": tc.kind, "root_folder": "/data", "quality_profile_id": 1, tc.alias: false, "search_on_add": true})
		req := resultPlan(c)
		req.Request = &pb.RequestDescriptor{MediaType: tc.media, ExternalIds: map[string]string{tc.id: "42"}}
		s := New()
		for _, override := range []bool{false, true} {
			if override {
				req.Actions[0].Overrides, _ = structpb.NewStruct(map[string]any{"search_on_add": true})
			}
			p, err := s.Plan(t.Context(), req)
			if err != nil || len(p.GetJobs()) != 1 || p.Jobs[0].Settings.AsMap()["search_on_add"] != override || p.Jobs[0].Settings.Fields[tc.alias] != nil {
				t.Fatalf("%s override=%v: %v, %v", tc.kind, override, p, err)
			}
		}
	}
}

func TestResultPlanRequiresEffectiveFolder(t *testing.T) {
	c := sibConn("one", map[string]any{"service_kind": "radarr", "quality_profile_id": 1})
	req := resultPlan(c)
	req.Source = "advanced"
	s := New()
	if p, err := s.Plan(t.Context(), req); err == nil && len(p.GetJobs()) > 0 {
		t.Fatal("planned a movie without a folder")
	}
	req.Actions[0].Overrides, _ = structpb.NewStruct(map[string]any{"root_folder": "/route"})
	p, err := s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 || p.Jobs[0].Settings.AsMap()["root_folder"] != "/route" {
		t.Fatalf("folder supplied by the route: %v, %v", p, err)
	}
}

func TestResultPlanPrefersRequiredAndPreservesAnimeScope(t *testing.T) {
	c := sibConn("shows", map[string]any{"service_kind": "sonarr", "root_folder": "/tv", "quality_profile_id": 1, "anime_quality_profile_id": 3, "anime_root_folder": "/anime", "anime_enabled": true})
	c.BaseUrl = "http://series.local"
	alias := proto.CloneOf(c)
	alias.Id = "optional"
	alias.BaseUrl = "http://SERIES.local:80/"
	req := resultPlan(c)
	req.Request = &pb.RequestDescriptor{MediaType: "series", IsAnime: true, Seasons: []int32{1}, ExternalIds: map[string]string{"tvdb": "42"}}
	req.ExactSeasons = true
	req.Connections = append(req.Connections, alias)
	secondary := proto.CloneOf(req.Actions[0])
	secondary.Id, secondary.ConnectionId, secondary.Required = "optional", alias.Id, false
	req.Actions = append([]*pb.FulfillmentAction{secondary}, req.Actions...)
	s := New()
	p, err := s.Plan(t.Context(), req)
	if err != nil || fulfillment.ValidatePlan(req, p) != nil || len(p.GetJobs()) != 1 || p.Jobs[0].ConnectionId != c.Id || len(p.Omissions) != 1 || p.Omissions[0].ActionId != secondary.Id {
		t.Fatalf("required destination lost or duplicated %v, %v", p, err)
	}
	check := func(p *pb.PlanResponse, folder, kind string) {
		t.Helper()
		got := p.Jobs[0].Settings.AsMap()
		if got["series_type"] != kind || got["root_folder"] != folder {
			t.Fatalf("anime settings %v", got)
		}
	}
	check(p, "/anime", "anime")
	c.Config.Fields["anime_enabled"] = structpb.NewBoolValue(false)
	p, err = s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 {
		t.Fatalf("standard anime plan: %v, %v", p, err)
	}
	check(p, "/tv", "anime")
	req.Source = "advanced"
	req.Actions[1].Overrides, _ = structpb.NewStruct(map[string]any{"series_type": "daily"})
	p, err = s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 {
		t.Fatalf("explicit plan: %v, %v", p, err)
	}
	check(p, "/tv", "daily")
	req.Request.Seasons = nil
	sent, err := s.Submit(t.Context(), resultSubmission(req, p.Jobs[0]))
	if err != nil || len(sent.GetResults()) != 1 || sent.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED {
		t.Fatalf("submitted a wider season scope: %v, %v", sent, err)
	}
	if p, err = s.Plan(t.Context(), req); err == nil && len(p.GetJobs()) > 0 {
		t.Errorf("exact season request expanded to a whole series: %v", p)
	}
}

func TestResultDispatchAndRecoveryUseOriginalScope(t *testing.T) {
	var calls, writes, tmdb atomic.Int32
	tmdb.Store(123)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Api-Key") != "current-key" {
			t.Error("wrong key")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/movie":
			if writes.Load() == 0 {
				fmt.Fprint(w, "[]")
				return
			}
			fmt.Fprint(w, `[{"id":99,"tmdbId":123,"qualityProfileId":1,"rootFolderPath":"/movies","monitored":true}]`)
		case "GET /api/v3/movie/lookup/tmdb":
			fmt.Fprint(w, `{"tmdbId":123}`)
		case "POST /api/v3/movie":
			writes.Add(1)
			fmt.Fprint(w, `{"id":99,"tmdbId":123}`)
		case "GET /api/v3/movie/99":
			fmt.Fprintf(w, `{"id":99,"tmdbId":%d,"hasFile":false}`, tmdb.Load())
		case "GET /api/v3/queue/details":
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1})
	c.BaseUrl, c.ApiKey = srv.URL, "private-key"
	req := resultPlan(c)
	s := New()
	p, err := s.Plan(t.Context(), req)
	if err != nil || fulfillment.ValidatePlan(req, p) != nil || len(p.GetJobs()) != 1 || calls.Load() != 0 || strings.Contains(p.String(), c.ApiKey) || strings.Contains(p.String(), c.BaseUrl) {
		t.Fatalf("bad plan: %v, %v", p, err)
	}
	c.ApiKey = "current-key"
	req.Request.Title = "Changed display title"
	sub := resultSubmission(req, p.Jobs[0])
	op := sub.Operations[0]
	statusReq := func(sub *pb.SubmitRequest) *pb.GetStatusRequest {
		return &pb.GetStatusRequest{CapabilityId: "arr", Request: sub.Request, RequestId: sub.RequestId, Connections: sub.Connections, Operations: sub.Operations}
	}
	for _, change := range []func(*pb.SubmitRequest){
		func(r *pb.SubmitRequest) { r.Connections[0].BaseUrl += "/another" },
		func(r *pb.SubmitRequest) { r.Request.ExternalIds["tmdb"] = "124" },
		func(r *pb.SubmitRequest) { r.Operations[0].Job.ResultId = "another" },
		func(r *pb.SubmitRequest) { r.Operations[0].Job.Attributes = nil },
	} {
		stale := proto.CloneOf(sub)
		change(stale)
		res, err := s.Submit(t.Context(), stale)
		if err == nil && (len(res.Results) != 1 || res.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED) {
			t.Errorf("stale order accepted %v", res)
		}
		got, _ := s.GetStatus(t.Context(), statusReq(stale))
		if len(got.GetResults()) > 0 || calls.Load() != 0 {
			t.Fatal("stale order reached upstream")
		}
	}
	for _, host := range []*pb.FulfillmentHost{nil, {}} {
		stale := proto.CloneOf(sub)
		stale.Host = host
		_, _ = s.Submit(t.Context(), stale)
		if calls.Load() != 0 {
			t.Fatal("lost host evidence reached upstream")
		}
	}
	sent, err := s.Submit(t.Context(), sub)
	if err != nil || fulfillment.ValidateSubmitResults(sub.Operations, sent) != nil || len(sent.GetResults()) != 1 || sent.Results[0].ExternalId != "99" || writes.Load() != 1 {
		t.Fatalf("submit: %v, %v", sent, err)
	}
	// A changed tier blocks new writes, but previously accepted work
	// remains observable through its saved settings and destination.
	c.Config.Fields["is_4k"] = structpb.NewBoolValue(true)
	rejected, err := s.Submit(t.Context(), sub)
	if err != nil || len(rejected.GetResults()) != 1 || rejected.Results[0].Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || writes.Load() != 1 {
		t.Fatalf("submitted against a changed tier: %v, %v", rejected, err)
	}
	for _, id := range []string{"", "99"} {
		op.ExternalId = id
		got, err := s.GetStatus(t.Context(), statusReq(sub))
		if err != nil || fulfillment.ValidateResults(sub.Operations, got.GetResults()) != nil || len(got.GetResults()) != 1 || got.Results[0].ExternalId != "99" || writes.Load() != 1 {
			t.Fatalf("recover %q: %v, %v", id, got, err)
		}
	}
	tmdb.Store(789)
	got, err := s.GetStatus(t.Context(), statusReq(sub))
	if err != nil || len(got.GetResults()) != 0 || writes.Load() != 1 {
		t.Fatalf("adopted a different movie: %v, %v", got, err)
	}
	// Existing orders from a host predating results.v1 still carry the
	// original TMDB ID. A recycled Radarr ID cannot establish progress.
	op.Job.Key, op.Job.ResultId, op.Job.Attributes = c.Id, "", nil
	got, err = s.GetStatus(t.Context(), statusReq(sub))
	if err != nil || len(got.GetResults()) != 0 {
		t.Fatalf("legacy plan adopted a different movie: %v, %v", got, err)
	}
	old, err := s.CheckStatus(t.Context(), &pb.CheckStatusRequest{Request: req.Request, Connections: req.Connections, Targets: []*pb.TargetRef{{ConnectionId: c.Id, ExternalId: op.ExternalId}}})
	if err != nil || len(old.GetStatuses()) != 0 {
		t.Fatalf("legacy router adopted a different movie: %v, %v", old, err)
	}
}

func TestSonarrMonitoringFailure(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		writes     int32
	}{
		{"before update", "GET /api/v3/series/91", 0},
		{"episode read after update", "GET /api/v3/episode", 1},
		{"episode edit after update", "PUT /api/v3/episode/monitor", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const series = `{"id":91,"tvdbId":123,"monitored":true,"seasons":[{"seasonNumber":1,"monitored":false}]}`
				call := r.Method + " " + r.URL.Path
				if r.Method == "PUT" {
					writes.Add(1)
				}
				if call == tc.fail && writes.Load() > 0 {
					http.Error(w, "private error", 400)
					return
				}
				switch call {
				case "GET /api/v3/series":
					fmt.Fprint(w, "["+series+"]")
				case "GET /api/v3/series/91":
					if reads.Add(1) == 2 && call == tc.fail {
						http.Error(w, "private error", 503)
						return
					}
					fmt.Fprint(w, series)
				case "GET /api/v3/episode":
					fmt.Fprint(w, `[{"id":101,"seasonNumber":1,"monitored":false}]`)
				case "PUT /api/v3/series/91":
					fmt.Fprint(w, series)
				default:
					t.Errorf("unexpected %s", call)
				}
			}))
			defer srv.Close()
			c := sibConn("shows", map[string]any{"service_kind": "sonarr", "root_folder": "/tv", "quality_profile_id": 1, "is_default": true})
			c.BaseUrl, c.ApiKey = srv.URL, "key"
			req := resultPlan(c)
			req.Request = &pb.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tvdb": "123"}, Seasons: []int32{1}}
			req.ExactSeasons = true
			s := New()
			for _, host := range []*pb.FulfillmentHost{heightHost, nil} {
				writes.Store(0)
				reads.Store(0)
				req.Host = host
				if host == nil {
					req.Actions[0].ResultId, req.Actions[0].Attributes = "", nil
				}
				p, err := s.Plan(t.Context(), req)
				if err != nil || len(p.GetJobs()) != 1 || fulfillment.ValidatePlan(req, p) != nil {
					t.Fatalf("plan: %v, %v", p, err)
				}
				sub := resultSubmission(req, p.Jobs[0])
				sent, err := s.Submit(t.Context(), sub)
				if err != nil || len(sent.GetResults()) != 1 || fulfillment.ValidateSubmitResults(sub.Operations, sent) != nil || writes.Load() != tc.writes || strings.Contains(sent.String(), "private error") {
					t.Fatalf("submit: %v, %v, %d writes", sent, err, writes.Load())
				}
				got := sent.Results[0]
				if tc.writes == 0 {
					if got.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE || !got.GetDiagnostic().GetRetryable() || got.ExternalId != "" {
						t.Errorf("read failed before monitoring: %v", got)
					}
				} else if got.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED || got.Status != "failed" || got.ExternalId != "91" || got.GetDiagnostic().GetRetryable() {
					t.Errorf("lost monitoring edit: %v", got)
				}
			}
		})
	}
}

func TestResultSubmissionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, listing, lookup, created string
		readError, writeError          int
		want                           pb.FulfillmentOutcome
		writes                         int32
	}{
		{name: "temporary read", readError: 503, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE},
		{name: "wrong lookup", lookup: `{"tmdbId":456}`, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED},
		{name: "ambiguous lookup", listing: `[{"id":1,"tmdbId":123},{"id":2,"tmdbId":123}]`, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED},
		{name: "wrong receipt", created: `{"id":99,"tmdbId":456}`, writes: 1, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN},
		{name: "rate limit after add", writeError: 429, writes: 1, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN},
		{name: "unmonitored after lost add", writeError: 502, writes: 1, created: `[{"id":99,"tmdbId":123,"qualityProfileId":1,"monitored":false,"hasFile":false}]`, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN},
		{name: "definitive rejection", writeError: 400, writes: 1, want: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v3/movie":
					if tc.readError != 0 {
						http.Error(w, "private-key", tc.readError)
					} else if writes.Load() > 0 && tc.created != "" {
						fmt.Fprint(w, tc.created)
					} else if tc.listing != "" {
						fmt.Fprint(w, tc.listing)
					} else {
						fmt.Fprint(w, "[]")
					}
				case "GET /api/v3/movie/lookup/tmdb":
					if tc.lookup != "" {
						fmt.Fprint(w, tc.lookup)
					} else {
						fmt.Fprint(w, `{"tmdbId":123}`)
					}
				case "POST /api/v3/movie":
					writes.Add(1)
					if tc.writeError != 0 {
						http.Error(w, "private-key", tc.writeError)
					} else {
						fmt.Fprint(w, tc.created)
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
			}))
			defer srv.Close()
			c := sibConn("films", map[string]any{"service_kind": "radarr", "root_folder": "/movies", "quality_profile_id": 1})
			c.BaseUrl, c.ApiKey = srv.URL, "private-key"
			req := resultPlan(c)
			s := New()
			p, err := s.Plan(t.Context(), req)
			if err != nil || len(p.GetJobs()) != 1 {
				t.Fatalf("plan: %v, %v", p, err)
			}
			sub := resultSubmission(req, p.Jobs[0])
			sent, err := s.Submit(t.Context(), sub)
			if err != nil || len(sent.GetResults()) != 1 || fulfillment.ValidateSubmitResults(sub.Operations, sent) != nil || sent.Results[0].Outcome != tc.want || writes.Load() != tc.writes || strings.Contains(sent.String(), c.ApiKey) {
				t.Fatalf("submit: %v, %v, %d adds", sent, err, writes.Load())
			}
		})
	}
}

func TestResultSeriesSetupFailurePreservesAcceptedID(t *testing.T) {
	var writes atomic.Int32
	var replaced atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/series":
			fmt.Fprint(w, "[]")
		case "GET /api/v3/series/lookup":
			fmt.Fprint(w, `[{"tvdbId":42,"seasons":[{"seasonNumber":1}]}]`)
		case "POST /api/v3/series":
			writes.Add(1)
			fmt.Fprint(w, `{"id":99,"tvdbId":42}`)
		case "GET /api/v3/series/99":
			if replaced.Load() {
				fmt.Fprint(w, `{"id":99,"tvdbId":789}`)
				return
			}
			fmt.Fprint(w, `{"id":99,"tvdbId":42,"seasons":[{"seasonNumber":1}]}`)
		case "GET /api/v3/episode":
			http.Error(w, "raw error", 503)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := sibConn("shows", map[string]any{"service_kind": "sonarr", "root_folder": "/tv", "quality_profile_id": 1, "metadata_language": 1})
	c.BaseUrl, c.ApiKey = srv.URL, "key"
	req := resultPlan(c)
	req.Request = &pb.RequestDescriptor{MediaType: "series", ExternalIds: map[string]string{"tvdb": "42"}, Seasons: []int32{1}, SeasonDetails: []*pb.RequestedSeason{{Number: 1, EpisodeCount: 8, FirstAirDate: "2024-01-05"}}}
	req.ExactSeasons = true
	s := New()
	p, err := s.Plan(t.Context(), req)
	if err != nil || len(p.GetJobs()) != 1 {
		t.Fatalf("plan: %v, %v", p, err)
	}
	sub := resultSubmission(req, p.Jobs[0])
	sent, err := s.Submit(t.Context(), sub)
	if err != nil || len(sent.GetResults()) != 1 || fulfillment.ValidateSubmitResults(sub.Operations, sent) != nil || writes.Load() != 1 {
		t.Fatalf("submit: %v, %v, %d adds", sent, err, writes.Load())
	}
	result := sent.Results[0]
	if result.Outcome != pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED || result.Status != "failed" || result.ExternalId != "99" || result.GetDiagnostic().GetRetryable() || strings.Contains(sent.String(), "raw error") {
		t.Fatalf("lost series after partial setup: %v", result)
	}
	replaced.Store(true)
	sub.Operations[0].ExternalId = result.ExternalId
	got, err := s.GetStatus(t.Context(), &pb.GetStatusRequest{Request: req.Request, Connections: req.Connections, Operations: sub.Operations})
	if err != nil || len(got.GetResults()) != 0 || writes.Load() != 1 {
		t.Fatalf("adopted a different series: %v, %v", got, err)
	}
}
