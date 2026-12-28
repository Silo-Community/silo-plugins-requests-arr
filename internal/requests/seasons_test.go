package requests

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// arcaneSeasons are what Silo's metadata says about the series: the specials,
// two seasons that aired and one that starts in a month.
func arcaneSeasons() []*pluginv1.RequestTitleSeason {
	return []*pluginv1.RequestTitleSeason{
		{Number: 0, Name: "Specials", EpisodeCount: 1, AirDate: start.AddDate(-2, 0, 0).Format(time.DateOnly)},
		{Number: 1, Name: "Season 1", EpisodeCount: 3, AirDate: start.AddDate(-2, 0, 0).Format(time.DateOnly)},
		{Number: 2, Name: "Season 2", EpisodeCount: 3, AirDate: start.AddDate(-1, 0, 0).Format(time.DateOnly)},
		{Number: 3, Name: "Season 3", AirDate: start.AddDate(0, 1, 0).Format(time.DateOnly)},
	}
}

// pick opens or sends the form for a series whose seasons Silo knows.
func (w *world) pick(p person, preview bool, versions []string, seasons ...string) *pluginv1.RequestActionResponse {
	w.t.Helper()
	req := create(arcane)
	req.TitleSeasons, req.Preview = arcaneSeasons(), preview
	switch {
	case versions != nil && seasons != nil:
		req.Values = values(fieldVersions, anys(versions...), fieldSeasons, anys(seasons...))
	case versions != nil:
		req.Values = values(fieldVersions, anys(versions...))
	}
	return w.act(p, req)
}

func field(form *pluginv1.RequestForm, id string) *pluginv1.RequestField {
	i := slices.IndexFunc(form.GetFields(), func(f *pluginv1.RequestField) bool { return f.GetId() == id })
	if i < 0 {
		return nil
	}
	return form.GetFields()[i]
}

func TestTheFormListsTheSeasons(t *testing.T) {
	w := newWorld(t)
	form := w.pick(alice, true, nil).GetForm()
	seasons := field(form, fieldSeasons)
	if seasons.GetType() != "multiselect" || seasons.GetRequired() || !strings.Contains(seasons.GetHelp(), "unselected to request the whole series") {
		t.Errorf("the seasons field = %v", seasons)
	}
	if got := options(form, fieldSeasons); !slices.Equal(got, []string{"Season 1 (3 episodes)", "Season 2 (3 episodes)", "Season 3", "Specials (1 episode)"}) {
		t.Errorf("seasons = %q", got)
	}
	if got := seasons.GetOptions()[3].GetValue(); got != "0" {
		t.Errorf("the specials are %q, want 0", got)
	}
	if field(form, fieldVersions).GetReloads() {
		t.Error("the version reloads a form that would stay the same")
	}

	// Season 1 is there in Standard and season 2 is requested in 4K.
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))
	w.request(bob, arcane, []string{uhd}, 2)
	for _, test := range []struct {
		versions []string
		want     []string
	}{
		{nil, []string{"Season 1 (3 episodes) (Already in your library)", "Season 2 (3 episodes)", "Season 3", "Specials (1 episode)"}},
		{[]string{standard}, []string{"Season 1 (3 episodes) (Already in your library)", "Season 2 (3 episodes)", "Season 3", "Specials (1 episode)"}},
		{[]string{uhd}, []string{"Season 1 (3 episodes)", "Season 2 (3 episodes) (Already requested)", "Season 3", "Specials (1 episode)"}},
		{[]string{standard, uhd}, []string{"Season 1 (3 episodes)", "Season 2 (3 episodes) (Already requested)", "Season 3", "Specials (1 episode)"}},
		{[]string{}, []string{"Season 1 (3 episodes)", "Season 2 (3 episodes)", "Season 3", "Specials (1 episode)"}},
	} {
		form := w.pick(alice, true, test.versions).GetForm()
		if got := options(form, fieldSeasons); !slices.Equal(got, test.want) {
			t.Errorf("seasons for %v = %q, want %q", test.versions, got, test.want)
		}
		if !field(form, fieldVersions).GetReloads() {
			t.Error("another version has other seasons left, and the form does not ask for them")
		}
	}

	// What was chosen stays chosen when the form is read again, unless the
	// other version has no use for it.
	if got := stringsOf(field(w.pick(alice, true, []string{uhd}, "1", "2").GetForm(), fieldSeasons).GetDefaultValue()); !slices.Equal(got, []string{"1"}) {
		t.Errorf("chosen = %v, want season 1", got)
	}
	// Whether something is in a library they cannot open is not theirs to know.
	w.host.hidden[bob] = true
	if got := options(w.pick(bob, true, nil).GetForm(), fieldSeasons); got[0] != "Season 1 (3 episodes)" {
		t.Errorf("the form tells of a hidden library: %q", got)
	}
}

func TestSeasonsTheFormRulesOut(t *testing.T) {
	w := newWorld(t)
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))
	w.request(bob, arcane, nil, 2)
	for _, test := range []struct {
		seasons    []string
		code, want string
	}{
		{[]string{"1"}, requestsystem.RefusedAvailable, "Season 1 of “Arcane” (2021) is already in your library."},
		{[]string{"1", "3"}, requestsystem.RefusedAvailable, "Season 1 of “Arcane” (2021) is already in your library. Request the other seasons instead."},
		{[]string{"2", "3"}, requestsystem.RefusedRequested, "Season 2 of “Arcane” (2021) is already requested. Request the other seasons instead."},
	} {
		got := w.pick(alice, false, []string{standard}, test.seasons...).GetRefused()
		if got.GetCode() != test.code || got.GetMessage() != test.want {
			t.Errorf("%v: %q %q, want %q %q", test.seasons, got.GetCode(), got.GetMessage(), test.code, test.want)
		}
	}
	if got := w.pick(alice, false, []string{standard}, "7").GetInvalid().GetFieldErrors()[fieldSeasons]; got != "This series has no season 7." {
		t.Errorf("a season that is not listed: %q", got)
	}
	// Season 1 is not there in 4K, so it can be asked for with 4K.
	if resp := w.pick(alice, false, []string{standard, uhd}, "1"); resp.GetDone() == nil {
		t.Errorf("season 1 in both versions: %v", resp)
	}
}

func TestChoosingNoSeasonsIsTheWholeSeries(t *testing.T) {
	for name, seasons := range map[string][]string{"left out": nil, "empty": {}} {
		w := newWorld(t)
		resp := w.pick(alice, false, []string{standard}, seasons...)
		if resp.GetDone() == nil {
			t.Fatalf("%s: %v", name, resp)
		}
		id := resp.GetDone().GetRecordIds()[0]
		if got := w.record(id).Seasons; len(got) != 0 {
			t.Errorf("%s: seasons = %v, want the whole series", name, got)
		}

		// The whole series leaves out the specials, so they are still open.
		form := w.pick(bob, true, []string{standard}).GetForm()
		if got := options(form, fieldSeasons); !slices.Equal(got, []string{
			"Season 1 (3 episodes) (Already requested)", "Season 2 (3 episodes) (Already requested)", "Season 3 (Already requested)", "Specials (1 episode)",
		}) {
			t.Errorf("%s: seasons = %q", name, got)
		}
		if resp := w.pick(bob, false, []string{standard}, "0"); resp.GetDone() == nil {
			t.Errorf("%s: the specials: %v", name, resp)
		}
		if got := options(w.pick(boss, true, nil).GetForm(), fieldVersions); !slices.Equal(got, []string{"Standard (Already requested)", "4K"}) {
			t.Errorf("%s: versions = %q", name, got)
		}
	}
}

func TestNoSeasonsLeft(t *testing.T) {
	w := newWorld(t)
	w.configure(func(s settings) { delete(s, "sonarr_4k") })
	w.request(alice, arcane, nil, 0, 1, 2)
	w.request(bob, arcane, nil, 3)
	got := w.pick(boss, true, nil).GetRefused()
	if got.GetCode() != requestsystem.RefusedRequested || got.GetMessage() != "Seasons 1, 2 and 3 of “Arcane” (2021) are already requested." {
		t.Errorf("answer = %v", got)
	}
}

// The host has already checked the season on the catalog card. Only the
// version remains to be chosen, even when there are other seasons available.
func TestSeasonsNamedByTheApp(t *testing.T) {
	w := newWorld(t)
	w.inLibrary(arcane, seriesFacts(season(2, 1080)))
	for _, listed := range [][]*pluginv1.RequestTitleSeason{arcaneSeasons(), nil} {
		req := create(arcane, 2)
		req.TitleSeasons, req.Preview = listed, true
		form := w.act(alice, req).GetForm()
		versions := field(form, fieldVersions)
		if field(form, fieldSeasons) != nil || versions.GetReloads() {
			t.Errorf("app-selected seasons are editable: %v", form)
		}
		if got := options(form, fieldVersions); !slices.Equal(got, []string{"Standard (Already in your library)", "4K"}) ||
			!slices.Equal(stringsOf(versions.GetDefaultValue()), []string{uhd}) {
			t.Errorf("wrong versions for season 2: %v", versions)
		}
	}
	req := create(arcane, 2)
	req.TitleSeasons = arcaneSeasons()
	req.Values = values(fieldVersions, anys(uhd), fieldSeasons, anys("1"))
	if w.act(alice, req).GetRefused() == nil {
		t.Fatal("a form value replaced the season chosen on the card")
	}
	req.Values = values(fieldVersions, anys(uhd))
	result := w.act(alice, req)
	if result.GetDone() == nil || !slices.Equal(w.record(result.GetDone().GetRecordIds()[0]).Seasons, []int32{2}) {
		t.Fatalf("season 2 was not requested: %v", result)
	}
	req.Preview, req.Values = true, nil
	if got := w.act(bob, req).GetRefused().GetCode(); got != requestsystem.RefusedRequested {
		t.Errorf("season 2 has no versions left, got %q", got)
	}
}

// Silo does not always know the seasons, and a form cannot list every number
// of them.
func TestSeasonsAreTypedWhenTheyCannotBeListed(t *testing.T) {
	w := newWorld(t)
	var many []*pluginv1.RequestTitleSeason
	for i := range requestsystem.MaxOptions + 1 {
		many = append(many, &pluginv1.RequestTitleSeason{Number: int32(i)})
	}
	for _, listed := range [][]*pluginv1.RequestTitleSeason{nil, many} {
		req := create(arcane)
		req.TitleSeasons, req.Preview = listed, true
		if got := field(w.act(alice, req).GetForm(), fieldSeasons); got.GetType() != "text" || !strings.HasPrefix(got.GetHelp(), "Leave empty for the whole series.") {
			t.Errorf("%d seasons: the field = %v", len(listed), got)
		}
	}
	// Both shapes of a value are read in either case.
	for i, listed := range [][]*pluginv1.RequestTitleSeason{nil, arcaneSeasons()} {
		for j, value := range []any{"1, 2", anys("1", "2")} {
			w := newWorld(t)
			req := create(arcane)
			req.TitleSeasons, req.Values = listed, values(fieldVersions, anys(standard), fieldSeasons, value)
			resp := w.act(alice, req)
			if resp.GetDone() == nil || !slices.Equal(w.record(resp.GetDone().GetRecordIds()[0]).Seasons, []int32{1, 2}) {
				t.Errorf("list %d, shape %d: %v", i, j, resp)
			}
		}
	}
}

// merged is the series in a Sonarr that has seasons 1 and 2 as one.
func merged() arrtest.Series {
	return arrtest.Series{TVDBID: arcTVDB, TMDBID: 94605, Title: "Arcane", Episodes: slices.Concat(
		arrtest.Weekly(1, 3, start.AddDate(-2, 0, 0)), func() []*arrtest.Episode {
			later := arrtest.Weekly(1, 3, start.AddDate(-1, 0, 0))
			for _, e := range later {
				e.ID, e.Number = e.ID+3, e.Number+3
			}
			return later
		}(),
	)}
}

// Silo's dates come only with the request. They find the season in a Sonarr
// that numbers it differently, for a series the library does not have.
func TestNewSeriesIsMatchedByAirDate(t *testing.T) {
	w := newWorld(t)
	w.sonarr = arrtest.NewSonarr(t, w.clock.now, merged())
	w.configure(func(s settings) { s["sonarr"].URL = w.sonarr.URL })
	id := w.pick(alice, false, []string{standard}, "2").GetDone().GetRecordIds()[0]

	w.sonarr.Intercept(down)
	w.deliver()
	w.restart()
	w.sonarr.Intercept(func(http.ResponseWriter, *http.Request) bool { return false })
	w.pass(time.Hour)
	if got := strings.Join(w.sonarr.Monitored(arcTVDB), " "); got != "S1E4 S1E5 S1E6" {
		t.Errorf("monitored = %s", got)
	}
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"EpisodeSearch [1004 1005 1006]"}) {
		t.Errorf("searches = %v", got)
	}
	w.shows(id, working, "Searching")
	w.inLibrary(arcane, seriesFacts(season(2, 1080)))
	w.shows(id, done, "Available")
}

// A library that has the first episode of a season does not make the season
// one episode long.
func TestLibraryWithPartOfASeason(t *testing.T) {
	w := newWorld(t)
	w.inLibrary(arcane, &pluginv1.LibraryTitleFacts{Present: true, Seasons: []*pluginv1.LibrarySeasonFacts{{Number: 2, Episodes: []*pluginv1.LibraryEpisodeFacts{
		{Number: 1, AirDate: start.AddDate(-1, 0, 0).Format(time.DateOnly)},
	}}}})
	w.pick(alice, false, []string{standard}, "2")
	w.pass(time.Hour)
	if got := strings.Join(w.sonarr.Monitored(arcTVDB), " "); got != "S2E1 S2E2 S2E3" {
		t.Errorf("monitored = %s", got)
	}
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"SeasonSearch 2"}) {
		t.Errorf("searches = %v", got)
	}
}
