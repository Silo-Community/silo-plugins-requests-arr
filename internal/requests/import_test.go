package requests

import (
	"os"
	"slices"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// importPlan supplies the saved addresses and keys as the host does. A plan
// must not take them from router configuration fields supplied by the plugin.
func (w *world) importPlan(req *pluginv1.PlanRequestImportRequest, urls map[string]string) []*pluginv1.RequestRule {
	w.t.Helper()
	plan, err := w.plugin.PlanImport(w.t.Context(), req)
	if err != nil || plan.GetProblem() != "" || len(plan.GetConnections()) != len(urls) {
		w.t.Fatalf("import: %v (%v)", plan, err)
	}
	raw, err := os.ReadFile("../../manifest.json")
	if err != nil {
		w.t.Fatal(err)
	}
	schema, err := manifest.LoadWithChecksum(raw, "")
	if err != nil {
		w.t.Fatal(err)
	}
	var entries []*pluginv1.ConfigEntry
	for _, c := range plan.GetConnections() {
		m := c.GetValues().AsMap()
		if m["url"] != nil || m["api_key"] != nil {
			w.t.Fatal("the plan supplied its own address or API key")
		}
		m["url"], m["api_key"] = urls[c.GetConnectionId()], arrtest.Key
		if err := config.ValidateManifestGlobalValue(schema, c.GetKey(), m); err != nil {
			w.t.Fatal(err)
		}
		value, err := structpb.NewStruct(m)
		if err != nil {
			w.t.Fatal(err)
		}
		entries = append(entries, &pluginv1.ConfigEntry{Key: c.GetKey(), Value: value})
	}
	for _, entry := range entries {
		checked, err := (Checks{}).TestConfiguration(w.t.Context(), &pluginv1.TestConfigurationRequest{
			Config: entries, EditedKey: entry.Key, BeforeSave: true,
		})
		if err != nil || !checked.GetOk() {
			w.t.Fatalf("%s: %v (%v)", entry.Key, checked.GetFieldErrors(), err)
		}
	}
	if err := w.plugin.Configure(w.t.Context(), entries); err != nil {
		w.t.Fatal(err)
	}
	var rules []*pluginv1.RequestRule
	for _, r := range plan.GetRules() {
		for _, src := range req.GetRoutes() {
			if src.GetId() != r.GetRouteId() {
				continue
			}
			form, err := w.plugin.RuleForm(w.t.Context(), &pluginv1.RequestRuleFormRequest{
				MediaType: src.GetMediaType(), Values: r.GetValues(), BeforeSave: true,
			})
			if err != nil || len(form.GetFieldErrors()) != 0 {
				w.t.Fatalf("%s: invalid rule: %v (%v)", src.GetId(), form.GetFieldErrors(), err)
			}
		}
		rules = append(rules, &pluginv1.RequestRule{Id: r.GetRouteId(), Values: r.GetValues()})
	}
	return rules
}

func builtIn(id, kind string, extra ...any) *pluginv1.ImportConnection {
	cfg := []any{"service_kind", kind, "root_folder", arrtest.Folder, "quality_profile_id", arrtest.ProfileHD}
	return &pluginv1.ImportConnection{Id: id, Name: id, Config: values(append(cfg, extra...)...)}
}

func TestImportStandardUsesTheOnlyServersAndKeepsAnimeNumbering(t *testing.T) {
	w := newWorld(t)
	w.importPlan(&pluginv1.PlanRequestImportRequest{Connections: []*pluginv1.ImportConnection{
		builtIn("hd", "radarr", "url", "ignored", "api_key", "ignored", "search_on_add", false, "quality_profile_id", "1", "tags", []any{"7"}),
		builtIn("uhd", "radarr", "is_4k", true, "quality_profile_id", arrtest.ProfileUHD),
		builtIn("tv", "sonarr", "monitor", "future", "season_folder", false, "anime_enabled", true, "anime_root_folder", "/inactive"),
	}}, map[string]string{"hd": w.radarr.URL, "uhd": w.radarr4.URL, "tv": w.sonarr.URL})
	got := w.plugin.current()
	if len(got) != 3 || got["radarr"].SearchOnAdd || !slices.Equal(got["radarr"].Tags, []int{7}) || got["radarr_4k"].QualityProfileID != arrtest.ProfileUHD {
		t.Fatal("movie connection settings changed")
	}
	if v := got["sonarr"]; v.Monitor != "future" || v.SeasonFolder || !v.AnimeEnabled || v.AnimeRootFolder != "" {
		t.Fatal("Standard no longer uses the series folder and anime numbering")
	}
}

func TestImportAdvancedRoutesOrdersToTheRightServers(t *testing.T) {
	w := newWorld(t)
	extra := w.addRadarr("kids", standard)
	req := &pluginv1.PlanRequestImportRequest{Advanced: true, Connections: []*pluginv1.ImportConnection{
		builtIn("other", "radarr", "is_default", true),
		builtIn("main", "radarr", "anime_enabled", true, "anime_tags", []any{8}),
		builtIn("4k", "radarr", "is_4k", true, "quality_profile_id", arrtest.ProfileUHD),
	}, Routes: []*pluginv1.ImportRoute{
		{Id: "family", MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "other", Overrides: values("tags", []any{7}, "minimum_availability", "announced")}, SkipUhd: true},
		{Id: "same", MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "main"}},
		{Id: "rest", MediaType: movie, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "main", Overrides: values("minimum_availability", "announced")}, Uhd: &pluginv1.ImportDestination{ConnectionId: "4k", Overrides: values("tags", []any{"7"})}},
	}}
	before := proto.CloneOf(req)
	rules := w.importPlan(req, map[string]string{"main": w.radarr.URL, "4k": w.radarr4.URL, "other": extra.URL})
	if !proto.Equal(before, req) || len(rules) != 2 || rules[0].Id != "family" || rules[1].Id != "same" {
		t.Fatal("import changed the original settings or the order of the two rules")
	}
	current := w.plugin.current()
	if current["radarr"].URL != w.radarr.URL || current["radarr"].AnimeEnabled || current["radarr"].MinimumAvailability != "announced" {
		t.Fatal("Everything else did not become the main server with its own settings")
	}
	if !slices.Equal(current["radarr_4k"].Tags, []int{7}) {
		t.Fatal("lost fallback tags")
	}
	if readRoute(standard, "", rules[1].Values).Availability != "released" {
		t.Fatal("Everything else changed a different rule")
	}
	w.requestBy(alice, dune, []string{standard}, rules...)
	w.deliver()
	w.adds("more1:1")
	if p := extra.Payload; p["minimumAvailability"] != "announced" || len(p["tags"].([]any)) != 1 || !current.plan(movie, rules).no4K {
		t.Fatalf("lost the rule overrides or the 4K exclusion: %v", p)
	}
}

func TestImportAnimeRuleAndConditional4K(t *testing.T) {
	w := newWorld(t)
	rules := w.importPlan(&pluginv1.PlanRequestImportRequest{Advanced: true, Connections: []*pluginv1.ImportConnection{
		builtIn("shows", "sonarr"),
		builtIn("extra", "sonarr", "is_4k", true, "is_default_4k", true, "quality_profile_id", arrtest.ProfileUHD),
	}, Routes: []*pluginv1.ImportRoute{
		{Id: "anime", MediaType: series,
			Hd:  &pluginv1.ImportDestination{ConnectionId: "shows", Overrides: values("series_type", "anime", "quality_profile_id", 1, "root_folder", arrtest.Folder)},
			Uhd: &pluginv1.ImportDestination{ConnectionId: "extra"}},
		{Id: "rest", MediaType: series, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "shows"}},
	}}, map[string]string{"shows": w.sonarr.URL, "extra": w.sonarr4.URL})
	if !slices.Equal(w.plugin.current().plan(series, nil).versions, []string{standard}) {
		t.Fatal("a title outside the anime rule can reach the 4K server")
	}
	to := w.plugin.current().plan(series, rules).routes[standard]
	if to.SeriesType != "anime" || to.Profile != 1 || to.Folder != arrtest.Folder {
		t.Fatalf("bad anime rule: %+v", to)
	}
	w.requestBy(alice, arcane, []string{standard, uhd}, rules...)
	w.deliver()
	w.adds("sonarr:1 sonarr_4k:1")
}

func TestImportAdvancedWithoutRoutesRetainsLegacyAnimeOverrides(t *testing.T) {
	w := newWorld(t)
	w.importPlan(&pluginv1.PlanRequestImportRequest{Advanced: true, Connections: []*pluginv1.ImportConnection{
		builtIn("tv", "sonarr", "is_default", true, "metadata_language", "0", "anime_enabled", true, "anime_quality_profile_id", "1", "anime_tags", []any{"7"}),
	}}, map[string]string{"tv": w.sonarr.URL})
	if tv := w.plugin.current()["sonarr"]; !tv.AnimeEnabled || tv.AnimeQualityProfileID != 1 || !slices.Equal(tv.AnimeTags, []int{7}) {
		t.Fatal("the original server's anime settings were lost")
	}
}

func TestImportBlankOptionalSelections(t *testing.T) {
	w := newWorld(t)
	w.importPlan(&pluginv1.PlanRequestImportRequest{Advanced: true, Connections: []*pluginv1.ImportConnection{
		builtIn("tv", "sonarr", "is_default", true, "metadata_language", "", "anime_enabled", true, "anime_quality_profile_id", ""),
	}}, map[string]string{"tv": w.sonarr.URL})
	tv := w.plugin.current()["sonarr"]
	if tv.MetadataLanguage != 0 || !tv.AnimeEnabled || tv.AnimeQualityProfileID != 0 || tv.QualityProfileID != arrtest.ProfileHD {
		t.Fatal("blank optional selections changed the server defaults")
	}
}

// The request_routes migration copied the optional anime profile verbatim.
func TestImportMigratedAnimeProfile(t *testing.T) {
	for name, profile := range map[string]any{"blank": "", "zero": 0, "text zero": "0"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			req := &pluginv1.PlanRequestImportRequest{
				Advanced: true, Connections: []*pluginv1.ImportConnection{
					builtIn("tv", "sonarr", "is_default", true, "anime_enabled", true, "anime_quality_profile_id", profile),
				},
				Routes: []*pluginv1.ImportRoute{
					{Id: "anime-series", MediaType: series, Hd: &pluginv1.ImportDestination{
						ConnectionId: "tv", Overrides: values("series_type", "anime", "quality_profile_id", profile),
					}},
					{Id: "fallback-series", MediaType: series, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "tv"}},
				},
			}
			rules := w.importPlan(req, map[string]string{"tv": w.sonarr.URL})
			to := w.plugin.current().plan(series, rules).routes[standard]
			if to.SeriesType != "anime" || to.Profile != 0 || to.apply(w.plugin.current()["sonarr"]).QualityProfileID != arrtest.ProfileHD {
				t.Fatalf("lost anime numbering or standard profile: %+v", to)
			}
			// An edited rule with the same ID no longer proves inheritance.
			req.Connections[0].Config.Fields["anime_quality_profile_id"] = structpb.NewNumberValue(1)
			if resp, err := w.plugin.PlanImport(t.Context(), req); err != nil || resp.GetProblem() == "" || len(resp.GetConnections()) != 0 {
				t.Fatalf("accepted an override that differs from the original selector: %v (%v)", resp, err)
			}
		})
	}
}

// The old form saved some selections as strings. Everything else becomes
// typed server settings, but a rule on that same server keeps its own choices.
func TestImportSavedSelectionsOnFallback(t *testing.T) {
	w := newWorld(t)
	main := builtIn("main", "radarr", "quality_profile_id", "1", "tags", []any{"7"})
	rules := w.importPlan(&pluginv1.PlanRequestImportRequest{
		Advanced: true, Connections: []*pluginv1.ImportConnection{main},
		Routes: []*pluginv1.ImportRoute{
			{Id: "same", MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "main"}},
			{Id: "rest", MediaType: movie, Fallback: true, Hd: &pluginv1.ImportDestination{
				ConnectionId: "main", Overrides: values("quality_profile_id", "1", "tags", []any{}),
			}},
		},
	}, map[string]string{"main": w.radarr.URL})
	server := w.plugin.current()["radarr"]
	if server.QualityProfileID != arrtest.ProfileHD || len(server.Tags) != 0 {
		t.Fatal("fallback settings changed")
	}
	if r := readRoute(standard, "", rules[0].Values); r.Profile != arrtest.ProfileHD || !slices.Equal(r.Tags, []int{7}) {
		t.Fatal("the other rule lost the server's original settings")
	}
}

func TestImportRefusesAmbiguousOrUnsupportedRoutingWithoutPartialSettings(t *testing.T) {
	hd := builtIn("hd", "radarr")
	dest := &pluginv1.ImportDestination{ConnectionId: "hd"}
	fallback := &pluginv1.ImportRoute{Id: "rest", MediaType: movie, Fallback: true, Hd: dest}
	for name, req := range map[string]*pluginv1.PlanRequestImportRequest{
		"unknown tier":              {Connections: []*pluginv1.ImportConnection{builtIn("bad", "radarr", "is_4k", "unknown")}},
		"missing folder":            {Connections: []*pluginv1.ImportConnection{builtIn("bad", "sonarr", "root_folder", nil)}},
		"invalid metadata language": {Connections: []*pluginv1.ImportConnection{builtIn("bad", "sonarr", "metadata_language", "wrong")}},
		"blank required profile":    {Connections: []*pluginv1.ImportConnection{builtIn("bad", "sonarr", "quality_profile_id", "")}},
		"zero required profile":     {Connections: []*pluginv1.ImportConnection{builtIn("bad", "sonarr", "quality_profile_id", 0)}},
		"arbitrary zero override": {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{
			{Id: "custom", MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "hd", Overrides: values("quality_profile_id", 0)}}, fallback,
		}},
		"fractional profile":      {Connections: []*pluginv1.ImportConnection{builtIn("bad", "radarr", "quality_profile_id", 1.9)}},
		"bad tag":                 {Connections: []*pluginv1.ImportConnection{builtIn("bad", "radarr", "tags", []any{"7", "bad"})}},
		"malformed anime profile": {Advanced: true, Connections: []*pluginv1.ImportConnection{builtIn("bad", "sonarr", "is_default", true, "anime_enabled", true, "anime_quality_profile_id", "wrong")}},
		"bad fallback tag": {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{
			{Id: "rest", MediaType: movie, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "hd", Overrides: values("tags", []any{0})}},
		}},
		"cannot clear fallback tags on another rule": {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{
			{Id: "same", MediaType: movie, Hd: dest},
			{Id: "rest", MediaType: movie, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "hd", Overrides: values("tags", []any{"7"})}},
		}},
		"two standard servers": {Connections: []*pluginv1.ImportConnection{hd, builtIn("other", "radarr")}},
		"only 4K":              {Connections: []*pluginv1.ImportConnection{builtIn("uhd", "radarr", "is_4k", true)}},
		"wrong tier":           {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{{MediaType: movie, Fallback: true, Hd: dest, Uhd: dest}}},
		"missing server":       {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{{MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "gone"}}, fallback}},
		"unsupported override": {Advanced: true, Connections: []*pluginv1.ImportConnection{hd}, Routes: []*pluginv1.ImportRoute{{MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "hd", Overrides: values("search_on_add", false)}}, fallback}},
	} {
		resp, err := new(Server).PlanImport(t.Context(), req)
		if err != nil || resp.GetProblem() == "" || len(resp.GetConnections()) != 0 || len(resp.GetRules()) != 0 {
			t.Errorf("%s: %v (%v)", name, resp, err)
		}
	}
}

func TestImportDisambiguatesExtraServersWithoutRenamingAnExistingChoice(t *testing.T) {
	w := newWorld(t)
	extra := w.addRadarr("family", standard)
	another := w.addRadarr("other", standard)
	rules := w.importPlan(&pluginv1.PlanRequestImportRequest{Advanced: true, Connections: []*pluginv1.ImportConnection{
		builtIn("Radarr", "radarr"),
		builtIn("Radarr Main", "radarr"),
		builtIn("RADARR 2", "radarr"),
	}, Routes: []*pluginv1.ImportRoute{
		{Id: "family", MediaType: movie, Hd: &pluginv1.ImportDestination{ConnectionId: "Radarr"}},
		{Id: "rest", MediaType: movie, Fallback: true, Hd: &pluginv1.ImportDestination{ConnectionId: "Radarr Main"}},
	}}, map[string]string{"Radarr Main": w.radarr.URL, "Radarr": extra.URL, "RADARR 2": another.URL})
	current := w.plugin.current()
	target := current[readRoute(standard, "", rules[0].Values).Server]
	if target.Name != "Radarr 3" || target.URL != extra.URL || current["radarr"].URL != w.radarr.URL {
		t.Fatal("the imported rule should still target the same server under its disambiguated name")
	}
	for _, server := range current {
		if server.URL == another.URL && server.Name != "RADARR 2" {
			t.Fatal("the available name was taken by another server")
		}
	}
}

func TestImportedNamesKeepTheSuffixAfterClipping(t *testing.T) {
	long := strings.Repeat("映", maxName)
	used := []string{long}
	for _, suffix := range []string{" 2", " 3"} {
		name := importName(long, used, nil)
		if clip(name, maxName) != name || !strings.HasSuffix(name, suffix) {
			t.Fatalf("name %q should fit the field with suffix %q", name, suffix)
		}
		used = append(used, name)
	}
}
