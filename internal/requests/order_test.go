package requests

import (
	"bytes"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// useSonarr replaces Sonarr by one that lists these episodes of the series.
func (w *world) useSonarr(episodes ...[]*arrtest.Episode) {
	w.sonarr = arrtest.NewSonarr(w.t, w.clock.now, arrtest.Series{TVDBID: arcTVDB, TMDBID: 94605, Title: "Arcane", Episodes: slices.Concat(episodes...)})
	w.configure(func(s settings) { s["sonarr"].URL = w.sonarr.URL })
}

// known is a season as Silo's metadata has it. The zero time is no date.
func known(number, episodes int32, first time.Time) *pluginv1.RequestTitleSeason {
	out := &pluginv1.RequestTitleSeason{Number: number, EpisodeCount: episodes}
	if !first.IsZero() {
		out.AirDate = first.Format(time.DateOnly)
	}
	return out
}

// requestKnown asks for seasons of a series whose seasons Silo knows.
func (w *world) requestKnown(seasons []*pluginv1.RequestTitleSeason, wanted ...string) string {
	w.t.Helper()
	req := create(arcane)
	req.TitleSeasons, req.Values = seasons, values(fieldVersions, anys(standard), fieldSeasons, anys(wanted...))
	resp := w.act(alice, req)
	if resp.GetDone() == nil {
		w.t.Fatalf("the request was not made: %v", resp)
	}
	return resp.GetDone().GetRecordIds()[0]
}

// weekly is a season in the library with one episode a week, the first of them
// with files. A date is missing from the episode without on.
func weekly(number, episodes, there, without int, first time.Time) *pluginv1.LibrarySeasonFacts {
	out := &pluginv1.LibrarySeasonFacts{Number: int32(number)}
	for i := range episodes {
		episode := &pluginv1.LibraryEpisodeFacts{Number: int32(i + 1)}
		if i < without {
			episode.AirDate = first.AddDate(0, 0, 7*i).Format(time.DateOnly)
		}
		if i < there {
			episode.Files = files(1080)
		}
		out.Episodes = append(out.Episodes, episode)
	}
	return out
}

func inSeasons(seasons ...*pluginv1.LibrarySeasonFacts) *pluginv1.LibraryTitleFacts {
	return &pluginv1.LibraryTitleFacts{Present: true, Seasons: seasons}
}

func (w *world) monitors(want string) {
	w.t.Helper()
	if got := strings.Join(w.sonarr.Monitored(arcTVDB), " "); got != want {
		w.t.Errorf("monitored = %q, want %q", got, want)
	}
}

// Silo's season 1 is Sonarr's 1 and 2. Its season 2 is announced, and Sonarr
// does not list a season 3 for it yet.
func TestASeasonThatIsNotListedWaits(t *testing.T) {
	first, second := start.AddDate(-2, 0, 0), start.AddDate(-1, 0, 0)
	announced := start.AddDate(0, 2, 0)
	for name, season := range map[string]*pluginv1.RequestTitleSeason{
		"with a date": known(2, 3, announced), "without a date": known(2, 0, time.Time{}), "without a count": known(2, 0, announced),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.useSonarr(arrtest.Weekly(1, 12, first), arrtest.Weekly(2, 12, second))
			id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 24, first), season}, "2")
			w.pass(7 * 24 * time.Hour)
			w.monitors("")
			if got := w.sonarr.Commands(); len(got) != 0 {
				t.Errorf("searched for another season: %v", got)
			}
			w.shows(id, waiting, "Not released yet")

			w.sonarr.List(arcTVDB, arrtest.Weekly(3, 3, announced)...)
			w.pass(24 * time.Hour)
			w.monitors("S3E1 S3E2 S3E3")
			w.pass(54 * 24 * time.Hour)
			w.shows(id, working, "Searching")
		})
	}
}

// An old series lacks the date of a season. Nothing else can be meant.
func TestASeasonWithoutADateIsOrdered(t *testing.T) {
	w := newWorld(t)
	id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 3, start.AddDate(-2, 0, 0)), known(2, 3, time.Time{})}, "2")
	w.pass(time.Hour)
	w.monitors("S2E1 S2E2 S2E3")
	w.shows(id, working, "Searching")
}

// TheTVDB lists the last episodes of a season before it has their dates.
func TestEpisodesWithoutADateBelongToTheSeason(t *testing.T) {
	w := newWorld(t)
	first := start.AddDate(0, 0, -1)
	episodes := arrtest.Weekly(1, 8, first)
	for _, e := range episodes[6:] {
		e.Aired = time.Time{}
	}
	w.useSonarr(episodes)
	id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 8, first)}, "1")
	w.pass(10 * time.Minute)
	w.monitors("S1E1 S1E2 S1E3 S1E4 S1E5 S1E6 S1E7 S1E8")
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes[0].HasFile = true })
	w.inLibrary(arcane, inSeasons(weekly(1, 8, 1, 6, first)))
	w.shows(id, done, "Available")
}

// Silo's seasons are the halves of one season in Sonarr, which lists the
// second one while it airs.
func TestASeasonIsNotAvailableWhileSomeOfItIsNotListed(t *testing.T) {
	w := newWorld(t)
	first, second := start.AddDate(-1, 0, 0), start.AddDate(0, 0, -1)
	half := arrtest.Weekly(1, 12, second)
	for _, e := range half {
		e.ID, e.Number = e.ID+12, e.Number+12
	}
	w.useSonarr(arrtest.Weekly(1, 12, first), half[:3])
	id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 12, first), known(2, 12, second)}, "1", "2")
	w.pass(10 * time.Minute)

	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) {
		for _, e := range s.Episodes[:13] {
			e.HasFile = true
		}
	})
	w.inLibrary(arcane, inSeasons(weekly(1, 12, 12, 12, first), weekly(2, 2, 1, 2, second)))
	if got := w.parts(id); !slices.Equal(got, []string{"Season 1: Available", "Season 2: Not released yet. Not all episodes are listed yet."}) {
		t.Errorf("parts = %q", got)
	}
	if wait := w.record(id).DueAt.AsTime().Sub(w.clock.now()); wait < time.Hour {
		t.Errorf("looks again in %s while there is nothing to have", wait)
	}

	w.sonarr.List(arcTVDB, half...)
	w.pass(24 * time.Hour)
	if got := len(w.sonarr.Monitored(arcTVDB)); got != 24 {
		t.Errorf("%d episodes are monitored once all are listed, want 24", got)
	}
	w.shows(id, done, "Available")
}

// Whatever Sonarr still lists, a season Silo has completely is available.
func TestACompleteSeasonIsAvailable(t *testing.T) {
	w := newWorld(t)
	first := start.AddDate(0, -3, 0)
	w.useSonarr(arrtest.Weekly(1, 8, first))
	id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 12, first)}, "1")
	w.pass(10 * time.Minute)
	w.inLibrary(arcane, inSeasons(weekly(1, 12, 12, 12, first)))
	w.shows(id, done, "Available")
}

// Silo counts a double finale as two episodes.
func TestADifferentEpisodeCountOrdersNoOtherSeason(t *testing.T) {
	w := newWorld(t)
	first := start.AddDate(-2, 0, 0)
	w.useSonarr(arrtest.Weekly(1, 9, first), arrtest.Weekly(2, 9, start.AddDate(-1, 0, 0)))
	id := w.requestKnown([]*pluginv1.RequestTitleSeason{known(1, 10, first)}, "1")
	w.pass(10 * time.Minute)
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"SeasonSearch 1"}) {
		t.Errorf("searches = %v", got)
	}
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) {
		for _, e := range s.Episodes {
			if e.Season == 2 && e.Monitored {
				t.Errorf("episode %d of the next season is monitored", e.Number)
			}
			e.HasFile = e.Monitored
		}
	})
	w.inLibrary(arcane, inSeasons(weekly(1, 10, 9, 10, first)))
	w.pass(26 * time.Hour)
	w.shows(id, done, "Available")
}

// turnOff is what a write of the series that another server read earlier does,
// and a person who turns the season off.
func turnOff(season int) func(*arrtest.Series) {
	return func(s *arrtest.Series) {
		s.Seasons[season] = false
		for _, e := range s.Episodes {
			if e.Season == season {
				e.Monitored = false
			}
		}
	}
}

func TestASeasonThatIsTurnedOff(t *testing.T) {
	for name, season := range map[string]int32{"aired": 1, "not aired": 3} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := w.request(alice, arcane, nil, season)
			w.pass(time.Minute)
			placed := w.sonarr.Monitored(arcTVDB)
			before := w.record(id).Label

			w.sonarr.Change(arcTVDB, turnOff(int(season)))
			w.pass(13 * time.Hour)
			if got := w.sonarr.Monitored(arcTVDB); !slices.Equal(got, placed) {
				t.Fatalf("monitored = %v, want it put back to %v", got, placed)
			}
			if got := w.record(id).Label; got != before {
				t.Errorf("shows %q once it is back, want %q", got, before)
			}

			w.sonarr.Change(arcTVDB, turnOff(int(season)))
			w.pass(48 * time.Hour)
			w.monitors("")
			w.shows(id, attention, "On hold")
			w.do(boss, kindRetry, id)
			w.deliver()
			if got := w.sonarr.Monitored(arcTVDB); !slices.Equal(got, placed) {
				t.Errorf("monitored after a retry = %v, want %v", got, placed)
			}
		})
	}
}

// Deleting files is no mistake to correct, whatever else was turned off.
func TestDeletedFilesAreNotFetchedAgain(t *testing.T) {
	w := newWorld(t)
	w.request(alice, arcane, nil, 1)
	w.deliver()
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes[0].HasFile = true })
	w.pass(5 * time.Minute)
	w.sonarr.Change(arcTVDB, turnOff(1))
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes[0].HasFile = false })
	w.pass(48 * time.Hour)
	w.monitors("")
}

// One episode an administrator gave up on stays off.
func TestASingleEpisodeCanBeGivenUp(t *testing.T) {
	w := newWorld(t)
	w.request(alice, arcane, nil, 1)
	w.pass(time.Minute)
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes[1].Monitored = false })
	w.pass(48 * time.Hour)
	w.monitors("S1E1 S1E3")
}

// It takes the process's logger, so it cannot run beside other tests.
func TestLogsNameNoServer(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(before)

	p := newAdminPage(t)
	w := p.w
	w.request(alice, dune, nil)
	w.radarr.Intercept(func(rw http.ResponseWriter, r *http.Request) bool { return r.Method == http.MethodPost && down(rw, r) })
	w.deliver()
	w.radarr.Intercept(down)
	p.admin.check(t.Context(), slots[0], *w.config["radarr"])

	for _, line := range []string{"the outcome of a change is unknown", "a connection test failed"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("nothing was logged about %q:\n%s", line, out.String())
		}
	}
	for _, secret := range []string{strings.TrimPrefix(w.radarr.URL, "http://"), "127.0.0.1", arrtest.Key, arrtest.Folder} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("the log names %q:\n%s", secret, out.String())
		}
	}
}

func TestStandardReplacedBy4K(t *testing.T) {
	deliver := func(t *testing.T) (*world, string) {
		w := newWorld(t)
		id := w.request(alice, dune, nil)
		w.deliver()
		w.inLibrary(dune, movieFacts(1080))
		w.shows(id, done, "Available")
		return w, id
	}
	t.Run("in the same library", func(t *testing.T) {
		w, id := deliver(t)
		w.inLibrary(dune, movieFacts(2160))
		w.shows(id, removed, "Only in 4K")
		if got := w.record(id).Detail; got != "A 4K version is available instead. You can request Standard again." {
			t.Errorf("detail = %q", got)
		}
		w.request(bob, dune, nil)

		w.inLibrary(dune, movieFacts())
		w.shows(id, removed, "Removed")
		w.inLibrary(dune, movieFacts(1080))
		w.shows(id, done, "Available")
	})
	t.Run("in a library they cannot open", func(t *testing.T) {
		w, id := deliver(t)
		w.host.hidden[alice] = true
		w.inLibrary(dune, movieFacts(2160))
		w.shows(id, removed, "Removed")
		if text := w.record(id).Detail + strings.Join(w.parts(id), ""); strings.Contains(text, "4K") {
			t.Errorf("the requester learns of the library: %q", text)
		}
	})
	t.Run("with 4K requested too", func(t *testing.T) {
		w := newWorld(t)
		id := w.request(alice, dune, []string{standard, uhd})
		w.deliver()
		w.inLibrary(dune, movieFacts(1080, 2160))
		w.inLibrary(dune, movieFacts(2160))
		w.shows(id, done, "Available")
		if got := w.record(id).Detail; got != "Standard: only the 4K version is left." {
			t.Errorf("detail = %q", got)
		}
	})
}

func TestASeriesThatIsNeverAdded(t *testing.T) {
	w := newWorld(t)
	w.sonarr.SlowAdd = true
	id := w.request(alice, arcane, nil, 1)
	w.deliver()
	looks := 0
	w.sonarr.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/v3/series" {
			looks++
		}
		return false
	})
	w.pass(50 * time.Minute)
	w.shows(id, working, "Getting ready")
	w.pass(24 * time.Hour)
	w.shows(id, attention, "Needs attention")
	w.told("approvers failed: “Arcane” (2021) needs attention: Sonarr has not finished adding it.")
	if looks > 90 {
		t.Errorf("Sonarr was asked %d times in a day", looks)
	}
	w.sonarr.Intercept(nil)
	w.sonarr.FinishAdds()
	w.pass(time.Hour)
	w.shows(id, working, "Searching")
	if got := w.sonarr.Count(addSeries); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}
