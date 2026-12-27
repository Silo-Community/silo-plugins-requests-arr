package requests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// addServer sets up one more server in a list, named after its ID.
func (w *world) addServer(list, id, version, url string) {
	profile := arrtest.ProfileHD
	if version == uhd {
		profile = arrtest.ProfileUHD
	}
	w.configure(func(s settings) {
		added := newService()
		added.Name, added.Version = strings.ToUpper(id[:1])+id[1:]+" box", version
		added.URL, added.APIKey, added.RootFolder, added.QualityProfileID = url, arrtest.Key, arrtest.Folder, profile
		s[config.EntryKey(list, id)] = &added
	})
}

func (w *world) addRadarr(id, version string) *arrtest.Radarr {
	added := arrtest.NewRadarr(w.t, w.clock.now, duneTV)
	w.more = append(w.more, &added.Service)
	w.addServer("more_radarr", id, version, added.URL)
	return added
}

func (w *world) addSonarr(id, version string, known ...arrtest.Series) *arrtest.Sonarr {
	if known == nil {
		known = []arrtest.Series{arcaneIn()}
	}
	added := arrtest.NewSonarr(w.t, w.clock.now, known...)
	w.more = append(w.more, &added.Service)
	w.addServer("more_sonarr", id, version, added.URL)
	return added
}

// ruleOf is a rule as Silo sends it, with the values of the form.
func ruleOf(name string, pairs ...any) *pluginv1.RequestRule {
	return &pluginv1.RequestRule{Id: "id-" + name, Name: name, Values: values(pairs...)}
}

func toServer(version, key string) *pluginv1.RequestRule {
	return ruleOf("Elsewhere", serverField(version), key)
}

func (w *world) requestBy(p person, title *pluginv1.RequestTitle, versions []string, rules ...*pluginv1.RequestRule) string {
	w.t.Helper()
	resp := w.act(p, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Values: values(fieldVersions, anys(versions...)), Rules: rules})
	if resp.GetDone() == nil {
		w.t.Fatalf("the request was not made: %v", resp)
	}
	return resp.GetDone().GetRecordIds()[0]
}

func (w *world) doBy(kind pluginv1.RequestActionKind, id string, rules ...*pluginv1.RequestRule) {
	w.t.Helper()
	if resp := w.act(boss, &pluginv1.RequestActionRequest{Kind: kind, RecordId: id, Rules: rules}); resp.GetDone() == nil {
		w.t.Fatalf("%v: %v", kind, resp)
	}
}

func (w *world) adds(want string) {
	w.t.Helper()
	var got []string
	for i, s := range w.services() {
		name := []string{"radarr", "radarr_4k", "sonarr", "sonarr_4k"}
		if n := s.Count(addMovie) + s.Count(addSeries); n > 0 {
			label := fmt.Sprintf("more%d", i-3)
			if i < 4 {
				label = name[i]
			}
			got = append(got, fmt.Sprintf("%s:%d", label, n))
		}
	}
	if strings.Join(got, " ") != want {
		w.t.Errorf("titles were added at %v, want %q", got, want)
	}
}

func TestARuleSendsATitleElsewhere(t *testing.T) {
	w := newWorld(t)
	kids := w.addRadarr("kids", standard)
	key := "more_radarr/kids"
	id := w.requestBy(alice, dune, []string{standard, uhd}, ruleOf("Kids", serverField(standard), key,
		overrideField(standard, setFolder, key), "/kids", overrideField(standard, setTags, key), anys("7"),
		overrideField(standard, setAvailability, key), "announced", overrideField(standard, setProfile, key), same,
		// Another server's choices do not count here.
		overrideField(standard, setProfile, "radarr"), "3"))
	w.pass(time.Hour)
	w.adds("radarr_4k:1 more1:1")
	p := kids.Payload
	if p["rootFolderPath"] != "/kids" || p["minimumAvailability"] != "announced" || len(p["tags"].([]any)) != 1 || p["qualityProfileId"] != float64(arrtest.ProfileHD) {
		t.Errorf("added with %v", p)
	}
	w.shows(id, working, "Searching")
	w.inLibrary(dune, movieFacts(1080, 2160))
	w.shows(id, done, "Available")
	// Later looks go to the same server, and nobody reads its name.
	w.inLibrary(dune, movieFacts(2160))
	w.pass(time.Hour)
	w.adds("radarr_4k:1 more1:1")
	r := w.record(id)
	r.Data = nil
	if shown := fmt.Sprint(r.RequestRecord, w.host.told); strings.Contains(shown, "Kids") {
		t.Errorf("the requester can read the server or rule: %s", shown)
	}
}

func TestTheFirstRuleDecidesEachVersion(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("one", standard)
	w.addRadarr("two", standard)
	w.addRadarr("three", uhd)
	w.requestBy(alice, dune, []string{standard, uhd},
		ruleOf("4K", serverField(standard), serverLater, serverField(uhd), "more_radarr/three"),
		ruleOf("Nothing"),
		ruleOf("First", serverField(standard), "more_radarr/one"),
		ruleOf("Second", serverField(standard), "more_radarr/two", serverField(uhd), serverNone))
	w.pass(time.Hour)
	w.adds("more1:1 more3:1")
}

func TestARuleWinsOverTheServersAnimeSettings(t *testing.T) {
	anime := arcaneIn()
	anime.Anime = true
	for name, test := range map[string]struct {
		rule         []any
		folder, kind string
		tags         int
	}{
		"nothing set": {nil, "/anime", "anime", 1},
		"folder and type": {[]any{overrideField(standard, setFolder, "more_sonarr/anime"), "/other",
			overrideField(standard, setSeriesType, "more_sonarr/anime"), "daily"}, "/other", "daily", 1},
	} {
		w := newWorld(t)
		sonarr := w.addSonarr("anime", standard, anime)
		w.configure(func(s settings) {
			in := s["more_sonarr/anime"]
			in.AnimeEnabled, in.AnimeRootFolder, in.AnimeTags = true, "/anime", []int{7}
		})
		w.requestBy(alice, arcane, []string{standard}, ruleOf("Anime", append([]any{serverField(standard), "more_sonarr/anime"}, test.rule...)...))
		w.deliver()
		if p := sonarr.Payload; p["rootFolderPath"] != test.folder || p["seriesType"] != test.kind || len(p["tags"].([]any)) != test.tags {
			t.Errorf("%s: added with %v", name, p)
		}
	}
}

func TestARuleWithout4K(t *testing.T) {
	no4K := ruleOf("Cartoons", serverField(uhd), serverNone)
	w := newWorld(t)
	preview := &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Preview: true, Rules: []*pluginv1.RequestRule{no4K}}
	if form := w.act(alice, preview).GetForm(); form == nil || field(form, fieldVersions) != nil {
		t.Errorf("the form still asks for the version: %v", form)
	}
	preview.Values = values(fieldVersions, anys(uhd))
	if form := w.act(alice, preview).GetForm(); form == nil {
		t.Error("a form that was open before the rule is not refreshed")
	}
	for _, versions := range [][]any{anys(uhd), anys(standard, uhd)} {
		answer := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Values: values(fieldVersions, versions), Rules: []*pluginv1.RequestRule{no4K}})
		if got := answer.GetInvalid().GetFieldErrors()[fieldVersions]; got != "4K cannot be requested." {
			t.Errorf("%v: %v", versions, answer)
		}
	}
	w.requestBy(alice, dune, []string{standard}, no4K)
	w.pass(time.Hour)
	w.adds("radarr:1")

	// The 4K file of such a title is still no Standard copy.
	w = newWorld(t)
	w.inLibrary(dune, movieFacts(2160))
	w.requestBy(alice, dune, []string{standard}, no4K)
	w.pass(time.Hour)
	w.adds("radarr:1")

	// The rule came after the request, and before its approval.
	w = newWorld(t)
	w.host.grants[alice][requestsystem.Permission4K] = needsAsking
	id := w.requestBy(alice, dune, []string{standard, uhd})
	w.doBy(kindApprove, id, no4K)
	w.pass(time.Hour)
	w.adds("radarr:1")
	w.shows(id, attention, "Needs attention")
	w.told("approvers failed: “Dune” (2021) needs attention: The rule “Cartoons” does not allow a 4K copy of this title.")
}

func TestAVersionWithoutAMainServer(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	w.addRadarr("films", uhd)
	w.configure(func(s settings) { delete(s, "radarr"); delete(s, "radarr_4k") })
	description, err := w.plugin.Describe(t.Context(), nil)
	if err != nil || !slices.Contains(description.GetMediaTypes(), movie) || !slices.Contains(description.GetPermissions()[0].GetMediaTypes(), movie) {
		t.Errorf("movies are not offered: %v, %v", description, err)
	}
	if got := w.act(alice, create(dune)).GetRefused().GetCode(); got != "not_set_up" {
		t.Errorf("without a rule: %q", got)
	}
	alone := &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Rules: []*pluginv1.RequestRule{toServer(uhd, "more_radarr/films")}}
	if got := w.act(alice, alone).GetRefused().GetCode(); got != "not_set_up" {
		t.Errorf("4K on its own: %q", got)
	}
	w.requestBy(alice, dune, []string{standard, uhd}, ruleOf("All", serverField(standard), "more_radarr/kids", serverField(uhd), "more_radarr/films"))
	w.pass(time.Hour)
	w.adds("more1:1 more2:1")
}

func TestARuleThatCannotBeFollowed(t *testing.T) {
	for name, test := range map[string]struct {
		key  string
		want string
	}{
		"removed":       {"more_radarr/old", "The rule “Elsewhere” sends Standard to a server that was removed."},
		"other version": {"more_radarr/films", "The rule “Elsewhere” sends Standard to “Films box”, which is a 4K server."},
		"other type":    {"more_sonarr/anime", "The rule “Elsewhere” sends this title to a server for a different media type."},
		"not complete":  {"more_radarr/half", "The rule “Elsewhere” sends Standard to a server that was removed."},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addRadarr("films", uhd)
			w.addSonarr("anime", standard)
			w.addRadarr("half", standard)
			w.configure(func(s settings) { s["more_radarr/half"].RootFolder = "" })
			id := w.requestBy(alice, dune, []string{standard}, toServer(standard, test.key))
			w.pass(3 * time.Hour)
			w.adds("")
			w.shows(id, attention, "Needs attention")
			w.told("approvers failed: “Dune” (2021) needs attention: " + test.want)
			if reason := w.record(id).Reason; strings.Contains(reason, "rule") || strings.Contains(reason, "box") {
				t.Errorf("the requester reads %q", reason)
			}
			// It goes on once the rule is put right and someone tries again.
			w.doBy(kindRetry, id)
			w.pass(time.Hour)
			w.adds("radarr:1")
		})
	}
	t.Run("a profile that allows 4K", func(t *testing.T) {
		w := newWorld(t)
		w.addRadarr("kids", standard)
		key := "more_radarr/kids"
		id := w.requestBy(alice, dune, []string{standard}, ruleOf("Kids", serverField(standard), key, overrideField(standard, setProfile, key), fmt.Sprint(arrtest.ProfileAny)))
		w.pass(3 * time.Hour)
		w.adds("")
		w.shows(id, attention, "Needs attention")
		w.told("approvers failed: “Dune” (2021) needs attention: “Kids box”: Radarr: the quality profile “Any” allows 4K.")
	})
}

func TestRulesWhenARequestIsApproved(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	w.host.grants[alice]["request"] = needsAsking
	id := w.requestBy(alice, dune, []string{standard}, toServer(standard, "more_radarr/kids"))
	w.pass(time.Hour)
	w.doBy(kindApprove, id) // the rule is gone by now
	w.pass(time.Hour)
	w.adds("radarr:1")

	w = newWorld(t)
	w.addRadarr("kids", standard)
	w.host.grants[alice]["request"] = needsAsking
	id = w.requestBy(alice, dune, []string{standard})
	w.doBy(kindApprove, id, toServer(standard, "more_radarr/kids"))
	w.pass(time.Hour)
	w.adds("more1:1")
}

// What a server has stays there, whatever the rules say by the time someone
// tries again.
func TestRulesWhenARequestIsTriedAgain(t *testing.T) {
	kids := toServer(standard, "more_radarr/kids")
	for name, test := range map[string]struct {
		stuck func(w *world, id string)
		adds  string
	}{
		"a download failed": {func(w *world, id string) {
			w.radarr.StopRedownloads()
			w.radarr.SetQueue(arrtest.Download{ID: "a", EntryID: 101, Status: "failed", State: "failed"})
			w.pass(time.Hour)
		}, "radarr:1"},
		"deleted just before retry": {func(w *world, id string) {
			w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
			w.pass(time.Hour)
			w.shows(id, attention, "On hold")
			w.radarr.Delete(438631)
		}, "radarr:1 more1:1"},
		"deleted while stopped for lost access": {func(w *world, id string) {
			w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
			w.pass(time.Hour)
			w.doBy(kindRetry, id)
			delete(w.host.grants[alice], "request")
			w.pass(time.Hour)
			w.shows(id, ended, "Stopped")
			w.radarr.Delete(438631)
			w.host.grants[alice]["request"] = allowed
		}, "radarr:1 more1:1"},
		"the title was removed": {func(w *world, id string) {
			w.radarr.Delete(438631)
			w.pass(time.Hour)
		}, "radarr:1 more1:1"},
		"the server was removed": {func(w *world, id string) {
			w.configure(func(s settings) { delete(s, "radarr") })
			w.pass(2 * time.Hour)
		}, "radarr:1 more1:1"},
		"monitoring was turned off": {func(w *world, id string) {
			w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
			w.pass(time.Hour)
		}, "radarr:1"},
		"downloaded but not found": {func(w *world, id string) {
			w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
			w.pass(48 * time.Hour)
		}, "radarr:1"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addRadarr("kids", standard)
			id := w.requestBy(alice, dune, []string{standard})
			w.pass(time.Hour)
			test.stuck(w, id)
			w.doBy(kindRetry, id, kids)
			w.pass(time.Hour)
			w.adds(test.adds)
		})
	}
	t.Run("twice, with the first try blocked", func(t *testing.T) {
		w := newWorld(t)
		w.addRadarr("kids", standard)
		id := w.requestBy(alice, dune, []string{standard})
		w.pass(time.Hour)
		w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored, m.Profile = false, arrtest.ProfileAny })
		w.pass(time.Hour)
		for range 3 {
			w.doBy(kindRetry, id, kids)
			w.pass(time.Hour)
			w.shows(id, attention, "Needs attention")
		}
		w.adds("radarr:1")
	})
	t.Run("at the server a rule had chosen", func(t *testing.T) {
		w := newWorld(t)
		radarr := w.addRadarr("kids", standard)
		id := w.requestBy(alice, dune, []string{standard}, kids)
		w.pass(time.Hour)
		radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
		w.pass(time.Hour)
		w.doBy(kindRetry, id)
		w.pass(time.Hour)
		w.adds("more1:1")
		w.shows(id, working, "Searching")
	})
	t.Run("the other version failed", func(t *testing.T) {
		w := newWorld(t)
		w.addRadarr("kids", standard)
		id := w.requestBy(alice, dune, []string{standard, uhd})
		w.pass(time.Hour)
		w.radarr4.StopRedownloads()
		w.radarr4.SetQueue(arrtest.Download{ID: "a", EntryID: 101, Status: "failed", State: "failed"})
		w.pass(time.Hour)
		w.shows(id, attention, "Download failed")
		w.radarr4.SetQueue()
		w.doBy(kindRetry, id, kids)
		w.pass(time.Hour)
		w.adds("radarr:1 radarr_4k:1")
		w.shows(id, working, "Searching")
	})
	t.Run("and it has to be approved again", func(t *testing.T) {
		w := newWorld(t)
		w.addRadarr("kids", standard)
		id := w.requestBy(alice, dune, []string{standard})
		w.pass(time.Hour)
		w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
		w.pass(time.Hour)
		w.doBy(kindRetry, id)
		w.host.grants[alice]["request"] = needsAsking
		w.pass(time.Hour)
		w.shows(id, waiting, "Waiting for approval")
		w.doBy(kindApprove, id, kids)
		w.pass(time.Hour)
		w.adds("radarr:1")
	})
}

// A rule that is corrected on the same server counts from the next try on.
func TestACorrectedRule(t *testing.T) {
	w := newWorld(t)
	radarr := w.addRadarr("kids", standard)
	key := "more_radarr/kids"
	rule := func(folder string) *pluginv1.RequestRule {
		return ruleOf("Kids", serverField(standard), key, overrideField(standard, setFolder, key), folder)
	}
	id := w.requestBy(alice, dune, []string{standard}, rule("/gone"))
	w.pass(time.Minute)
	w.shows(id, attention, "Needs attention")
	w.doBy(kindRetry, id, rule("/kids"))
	w.pass(time.Hour)
	if radarr.Payload["rootFolderPath"] != "/kids" {
		t.Errorf("added with %v", radarr.Payload)
	}
	w.shows(id, working, "Searching")
}

// Requests from before there were rules name no server.
func TestARequestWithoutARoute(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	id := w.request(alice, dune, nil)
	var stored map[string]any
	if err := json.Unmarshal(w.record(id).Data, &stored); err != nil {
		t.Fatal(err)
	}
	if _, named := stored["orders"].([]any)[0].(map[string]any)["route"]; named {
		t.Fatal("a request to the main server names a route")
	}
	w.pass(time.Hour)
	w.adds("radarr:1")
}

func (w *world) ruleForm(mediaType string, beforeSave bool, pairs ...any) *pluginv1.RequestRuleFormResponse {
	w.t.Helper()
	resp, err := w.plugin.RuleForm(w.t.Context(), &pluginv1.RequestRuleFormRequest{MediaType: mediaType, Values: values(pairs...), BeforeSave: beforeSave})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := requestsystem.ValidateRuleForm(resp); err != nil {
		w.t.Fatalf("invalid form: %v", err)
	}
	return resp
}

func TestTheRuleForm(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	form := w.ruleForm(movie, false)
	if got := options(form.GetForm(), "standard_server"); !slices.Equal(got, []string{"Leave to later rules", "Radarr", "Kids box"}) {
		t.Errorf("Standard servers = %v", got)
	}
	if got := options(form.GetForm(), "4k_server"); !slices.Equal(got, []string{"Leave to later rules", "No 4K copy", "4K Radarr"}) {
		t.Errorf("4K servers = %v", got)
	}
	if len(form.GetForm().GetFields()) != 2 || len(form.GetFieldErrors()) != 0 {
		t.Errorf("a new rule asks for more: %v", form)
	}

	key := "more_radarr/kids"
	form = w.ruleForm(movie, true, "standard_server", key, "standard_tags.kids", anys("7"))
	if len(form.GetFieldErrors()) != 0 {
		t.Fatalf("a rule that works was refused: %v", form.GetFieldErrors())
	}
	var ids []string
	for _, f := range form.GetForm().GetFields() {
		ids = append(ids, f.GetId())
		if f.GetId() == "standard_server" != f.GetReloads() && f.GetId() != "4k_server" {
			t.Errorf("%s reloads = %v", f.GetId(), f.GetReloads())
		}
	}
	if want := []string{"standard_server", "standard_profile.kids", "standard_folder.kids", "standard_tags.kids", "standard_availability.kids", "4k_server"}; !slices.Equal(ids, want) {
		t.Errorf("fields = %v, want %v", ids, want)
	}
	if got := options(form.GetForm(), "standard_folder.kids"); got[0] != "As set on the server" || !slices.Contains(got, arrtest.Folder) {
		t.Errorf("folders = %v", got)
	}
	if got := stringsOf(field(form.GetForm(), "standard_tags.kids").GetDefaultValue()); !slices.Equal(got, []string{"7"}) {
		t.Errorf("tags = %v", got)
	}
	if field(w.ruleForm(series, false, "standard_server", "sonarr").GetForm(), "standard_series_type.sonarr") == nil {
		t.Error("a series rule has no series type")
	}
	w.configure(func(s settings) { delete(s, "radarr_4k") })
	if field(w.ruleForm(movie, false).GetForm(), "4k_server") != nil {
		t.Error("4K is asked for without a 4K server")
	}
	if _, err := w.plugin.RuleForm(t.Context(), &pluginv1.RequestRuleFormRequest{MediaType: "music"}); err == nil {
		t.Error("a rule for music was taken")
	}
}

func TestTheRuleFormRefusesWhatWouldNotWork(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("films", uhd)
	for name, test := range map[string]struct {
		values      []any
		field, want string
	}{
		"nothing":              {nil, "standard_server", "Choose what this rule sets."},
		"only later":           {[]any{"standard_server", serverLater, "4k_server", serverLater}, "standard_server", "Choose what this rule sets."},
		"removed":              {[]any{"standard_server", "more_radarr/old"}, "standard_server", "This server was removed or is for another version. Choose another."},
		"other version":        {[]any{"standard_server", "more_radarr/films"}, "standard_server", "This server was removed or is for another version. Choose another."},
		"no Standard copy":     {[]any{"standard_server", serverNone}, "standard_server", "This server was removed or is for another version. Choose another."},
		"profile that gets 4K": {[]any{"standard_server", "radarr", "standard_profile.radarr", fmt.Sprint(arrtest.ProfileAny)}, "standard_profile.radarr", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"4K that cannot":       {[]any{"4k_server", "more_radarr/films", "4k_profile.films", fmt.Sprint(arrtest.ProfileHD)}, "4k_profile.films", "This profile does not allow 4K. Choose one that allows 2160p."},
		"profile that is gone": {[]any{"standard_server", "radarr", "standard_profile.radarr", "99"}, "standard_profile.radarr", "Choose one from the list."},
		"folder that is gone":  {[]any{"standard_server", "radarr", "standard_folder.radarr", "/elsewhere"}, "standard_folder.radarr", "Choose one from the list."},
		"tag that is gone":     {[]any{"standard_server", "radarr", "standard_tags.radarr", anys("99")}, "standard_tags.radarr", "Clear the tags that no longer exist."},
		"unknown availability": {[]any{"standard_server", "radarr", "standard_availability.radarr", "soon"}, "standard_availability.radarr", "Choose one from the list."},
	} {
		if got := w.ruleForm(movie, true, test.values...).GetFieldErrors(); got[test.field] != test.want || len(got) != 1 {
			t.Errorf("%s: errors = %v", name, got)
		}
	}
	if got := w.ruleForm(movie, true, "4k_server", serverNone).GetFieldErrors(); len(got) != 0 {
		t.Errorf("a rule against 4K was refused: %v", got)
	}
	if got := w.ruleForm(movie, false).GetFieldErrors(); len(got) != 0 {
		t.Errorf("an empty form has errors: %v", got)
	}

	// A server that is down: the rule's choices stay, and nothing is guessed.
	w.radarr.Intercept(func(rw http.ResponseWriter, r *http.Request) bool { return down(rw, r) })
	form := w.ruleForm(movie, true, "standard_server", "radarr", "standard_profile.radarr", "1", "standard_folder.radarr", "/kids")
	if got := form.GetFieldErrors(); got["standard_server"] != "Radarr is not answering." || len(got) != 1 {
		t.Errorf("errors = %v", got)
	}
	if got := stringsOf(field(form.GetForm(), "standard_folder.radarr").GetDefaultValue()); !slices.Equal(got, []string{"/kids"}) {
		t.Errorf("the folder became %v", got)
	}
}

// A form holds a limited number of choices. What the rule has is among them.
func TestLongMenusKeepWhatWasChosen(t *testing.T) {
	var tags []pick
	for i := range 400 {
		tags = append(tags, pick{value: fmt.Sprint(i), label: fmt.Sprint("tag ", i)})
	}
	got := fieldOptions(tags, true, "390", "999")
	if len(got) >= requestsystem.MaxOptions || got[0].GetLabel() != "999 (no longer available)" || got[1].GetValue() != "390" {
		t.Errorf("%d options, the first %v", len(got), got[:2])
	}
}

func TestDescribeRules(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	kids := w.more[len(w.more)-1]
	var asked []string
	for _, s := range w.services() {
		s.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
			if s != kids {
				t.Error("describing rules contacted a server they change nothing on")
			}
			asked = append(asked, r.URL.Path)
			return false
		})
	}
	describe := func(rules ...*pluginv1.RequestRule) (texts, outcomes []string) {
		t.Helper()
		resp, err := w.plugin.DescribeRules(t.Context(), &pluginv1.DescribeRequestRulesRequest{MediaType: movie, Rules: rules})
		if err == nil {
			err = requestsystem.ValidateRuleDescriptions(len(rules), resp)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range resp.GetRules() {
			texts = append(texts, rule.GetSummary()+"|"+rule.GetProblem())
		}
		for _, outcome := range resp.GetOutcomes() {
			outcomes = append(outcomes, outcome.GetLabel()+": "+outcome.GetDetail()+" <"+outcome.GetRuleId())
		}
		return texts, outcomes
	}
	texts, outcomes := describe(
		ruleOf("Kids", "standard_server", "more_radarr/kids", "standard_folder.kids", "/kids", "standard_profile.kids", "1", "standard_tags.kids", anys("7"), "standard_availability.kids", "inCinemas"),
		ruleOf("No 4K", "4k_server", serverNone),
		ruleOf("Old", "standard_server", "more_radarr/old", "4k_server", "radarr_4k"),
		ruleOf("Empty"))
	if want := []string{
		"Standard: Kids box, folder /kids, quality profile HD-1080p, tag silo, minimum availability in cinemas|",
		"4K: no copy|",
		"4K: 4K Radarr|The rule “Old” sends Standard to a server that was removed.",
		"|This rule sets nothing.",
	}; !slices.Equal(texts, want) {
		t.Errorf("rules = %q", texts)
	}
	if want := []string{"Standard: Kids box, folder /kids, quality profile HD-1080p, tag silo, minimum availability in cinemas <id-Kids", "4K: no copy <id-No 4K"}; !slices.Equal(outcomes, want) {
		t.Errorf("outcomes = %q", outcomes)
	}
	if _, outcomes = describe(); !slices.Equal(outcomes, []string{"Standard: Radarr <", "4K: 4K Radarr <"}) {
		t.Errorf("outcomes without a rule = %q", outcomes)
	}
	w.configure(func(s settings) { delete(s, "radarr"); delete(s, "radarr_4k") })
	if _, outcomes = describe(); len(outcomes) != 1 || !strings.HasPrefix(outcomes[0], "Standard: Cannot be requested") {
		t.Errorf("outcomes without a main server = %q", outcomes)
	}
	if want := []string{"/api/v3/qualityprofile", "/api/v3/tag"}; !slices.Equal(asked, want) {
		t.Errorf("asked for %v", asked)
	}
}

// Names are extra: the list of rules does not wait long for a server, keeps the
// names it had, and does without those it never got.
func TestDescribeRulesWithoutNames(t *testing.T) {
	w := newWorld(t)
	var asked atomic.Int32
	var answers atomic.Bool
	w.radarr.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		asked.Add(1)
		if answers.Load() {
			return false
		}
		<-r.Context().Done()
		return true
	})
	summary := func(tag string) string {
		t.Helper()
		resp, err := w.plugin.DescribeRules(t.Context(), &pluginv1.DescribeRequestRulesRequest{MediaType: movie, Rules: []*pluginv1.RequestRule{
			ruleOf("One", "standard_server", "radarr", "standard_profile.radarr", "1", "standard_tags.radarr", anys(tag)),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetRules()[0].GetSummary()
	}
	const unnamed = "Standard: Radarr, different quality profile, different tags"
	began := time.Now()
	if got := summary("7"); got != unnamed || time.Since(began) > 2*namesTimeout {
		t.Errorf("a server that hangs: %q after %v", got, time.Since(began))
	}
	if got := summary("7"); got != unnamed || asked.Load() != 1 {
		t.Errorf("right after: %q, asked %d times", got, asked.Load())
	}
	answers.Store(true)
	w.clock.add(namesRetry)
	if got := summary("7"); got != "Standard: Radarr, quality profile HD-1080p, tag silo" {
		t.Errorf("a server that is back: %q", got)
	}
	if got := summary("8"); got != "Standard: Radarr, quality profile HD-1080p, different tags" {
		t.Errorf("a tag the server does not have: %q", got)
	}
	answers.Store(false)
	w.clock.add(namesFresh)
	if got := summary("7"); got != "Standard: Radarr, quality profile HD-1080p, tag silo" {
		t.Errorf("a server that is down again: %q", got)
	}
}

func TestCheckOfOneMoreServer(t *testing.T) {
	w := newWorld(t)
	w.addRadarr("kids", standard)
	other := arrtest.NewRadarr(t, w.clock.now)
	for name, test := range map[string]struct {
		url         string
		changes     map[string]any
		field, want string
	}{
		"no name":               {other.URL, map[string]any{"name": " "}, "name", "Enter a name."},
		"name in use":           {other.URL, map[string]any{"name": "kids BOX"}, "name", "Another server has this name."},
		"name of a main server": {other.URL, map[string]any{"name": "Radarr"}, "name", "Another server has this name."},
		"no address":            {"", nil, "url", "Enter an address that starts with http:// or https://."},
		"unknown version":       {other.URL, map[string]any{"version": "8k"}, "version", "Choose one from the list."},
		"Standard that gets 4K": {other.URL, map[string]any{"quality_profile_id": arrtest.ProfileAny}, "quality_profile_id", "This profile allows 4K. Choose one without 2160p, or people without 4K access could get 4K."},
		"4K that cannot":        {other.URL, map[string]any{"version": uhd}, "quality_profile_id", "This profile does not allow 4K. Choose one that allows 2160p."},
		"main server again":     {w.radarr.URL, nil, "url", "Already used for Radarr. A rule can choose another folder or quality profile on it."},
		"one server for both":   {w.radarr4.URL, nil, "url", "Already used for 4K Radarr. Standard and 4K need separate servers."},
		"listed server again":   {w.config["more_radarr/kids"].URL, nil, "url", "Already used for “Kids box”. A rule can choose another folder or quality profile on it."},
	} {
		changes := map[string]any{"name": "Films", "version": standard}
		for key, value := range test.changes {
			changes[key] = value
		}
		if got := w.check(t, "more_radarr/new", form(test.url, changes), true).GetFieldErrors(); got[test.field] != test.want || len(got) != 1 {
			t.Errorf("%s: %v", name, got)
		}
	}
	good := form(other.URL, map[string]any{"name": "Films", "version": uhd, "quality_profile_id": arrtest.ProfileUHD})
	if resp := w.check(t, "more_radarr/new", good, true); !resp.GetOk() {
		t.Errorf("a server that works was refused: %v", resp)
	}
	if resp := w.check(t, "radarr", form(w.config["more_radarr/kids"].URL, nil), true); resp.GetFieldErrors()["url"] == "" {
		t.Errorf("the main server took a listed one's address: %v", resp)
	}
	if resp := w.check(t, "more_radarr/kids", nil, true); !resp.GetOk() {
		t.Errorf("removing it: %v", resp)
	}

	good["tags"] = []any{7}
	if err := config.ValidateManifestGlobalValue(declared(t), "more_radarr/new", good); err != nil {
		t.Errorf("the settings do not fit the manifest: %v", err)
	}
	value, err := structpb.NewStruct(good)
	if err != nil {
		t.Fatal(err)
	}
	// A Silo without lists stores the bare key.
	if err := w.plugin.Configure(t.Context(), []*pluginv1.ConfigEntry{{Key: "more_radarr/new", Value: value}, {Key: "more_radarr", Value: value}}); err != nil {
		t.Fatal(err)
	}
	if current := w.plugin.current(); len(current) != 1 || current["more_radarr/new"].Name != "Films" {
		t.Errorf("the plugin has %v", current)
	}
	if _, err := (Checks{}).TestConfiguration(t.Context(), &pluginv1.TestConfigurationRequest{EditedKey: "more_radarr"}); err == nil {
		t.Error("the bare key was checked")
	}
}
