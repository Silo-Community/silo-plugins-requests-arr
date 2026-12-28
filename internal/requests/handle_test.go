package requests

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

func TestMovieFromRequestToLibrary(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.shows(id, waiting, "Requested")
	w.deliver()
	w.shows(id, working, "Searching")
	if got := w.radarr.Commands(); !slices.Equal(got, []string{"MoviesSearch [101]"}) {
		t.Errorf("searches = %v, want only the one of the add", got)
	}
	if len(w.radarr4.Writes()) != 0 {
		t.Error("a plain request reached the 4K server")
	}

	// A failed release still in the queue must not affect its replacement's progress.
	w.radarr.SetQueue(
		arrtest.Download{ID: "old", EntryID: 101, Status: "queued", State: "failedPending"},
		arrtest.Download{ID: "a", EntryID: 101, Status: "downloading", State: "downloading", Size: 1000, Left: 400},
	)
	w.pass(time.Minute)
	w.shows(id, working, "Downloading")
	if part := w.record(id).Parts[0]; part.Done != 600 || part.Total != 1000 {
		t.Errorf("progress = %d of %d, want 600 of 1000", part.Done, part.Total)
	}
	if wait := w.record(id).DueAt.AsTime().Sub(w.clock.now()); wait > 30*time.Second {
		t.Errorf("looks again in %s while something downloads", wait)
	}

	w.radarr.SetQueue()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.pass(time.Minute)
	w.shows(id, working, "Downloaded")
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
	w.offers(id)
	if w.record(id).DueAt != nil {
		t.Error("a finished request is still due")
	}
	w.told("requester available: “Dune” (2021) is available.")
	if got := w.radarr.Count(addMovie); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}

func TestUnreleasedMovieWaitsAndIsSearchedOnRelease(t *testing.T) {
	w := newWorld(t)
	w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Release: start.AddDate(0, 0, 10)})
	id := w.request(alice, dune, nil)
	w.pass(time.Hour)
	w.shows(id, waiting, "Not released yet")
	if got := w.record(id).Detail; got != "Expected on 11 March 2027." {
		t.Errorf("detail = %q", got)
	}
	if wait := w.record(id).DueAt.AsTime().Sub(w.clock.now()); wait < time.Hour {
		t.Errorf("looks again in %s while there is nothing to have", wait)
	}
	if got := w.radarr.Commands(); len(got) != 0 {
		t.Errorf("searched before the release: %v", got)
	}
	w.pass(11 * 24 * time.Hour)
	w.shows(id, working, "Searching")
	if got := w.radarr.Commands(); len(got) != 1 {
		t.Errorf("searches = %v, want one on release", got)
	}
}

// Each test below is a row of the deletion table.

func TestFileDeletedEntryKeptCanBeRequestedAgain(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")

	// Radarr stops monitoring what was deleted from disk.
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution, m.Monitored = 0, false })
	w.inLibrary(dune, movieFacts())
	w.shows(id, removed, "Removed")
	searches := len(w.radarr.Commands())
	w.pass(48 * time.Hour)
	if w.radarr.Movie(438631).Monitored || len(w.radarr.Commands()) != searches {
		t.Fatal("the plugin fetched a deleted movie again by itself")
	}

	again := w.request(bob, dune, nil)
	w.deliver()
	w.shows(again, working, "Searching")
	if !w.radarr.Movie(438631).Monitored || len(w.radarr.Commands()) != searches+1 {
		t.Errorf("monitored = %v, searches = %v, want it monitored and searched once more", w.radarr.Movie(438631).Monitored, w.radarr.Commands())
	}
	w.shows(id, removed, "Removed")
	if got := w.radarr.Count(addMovie); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}

func TestEntryDeletedWhileWaiting(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Delete(438631)
	w.pass(time.Hour)
	w.shows(id, ended, "Removed before arrival")
	if !w.record(id).GetFailed() {
		t.Error("the host cannot distinguish the failed order from a cancellation")
	}
	w.offers(id, actRetry)
	w.told("requester failed: “Dune” (2021) was removed before it arrived.")
	w.pass(48 * time.Hour)
	if got := w.radarr.Count(addMovie); got != 1 {
		t.Fatalf("%d adds: the plugin ordered a removed movie again by itself", got)
	}
	if resp := w.do(boss, kindRetry, id); resp.GetDone() == nil {
		t.Fatalf("retry: %v", resp)
	}
	if w.record(id).GetFailed() {
		t.Error("retry kept the previous failure")
	}
	w.deliver()
	w.shows(id, working, "Searching")
	if got := w.radarr.Count(addMovie); got != 2 {
		t.Errorf("%d adds after a retry, want 2", got)
	}
}

func TestSeriesDeletedWhileWaiting(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil, 1, 2)
	w.deliver()
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))
	w.sonarr.Delete(arcTVDB)
	w.pass(48 * time.Hour)
	w.shows(id, done, "Available")
	if got := w.record(id).Detail; got != "Season 2 was removed before arrival." {
		t.Errorf("detail = %q", got)
	}
	if got := w.sonarr.Count(addSeries); got != 1 {
		t.Fatalf("%d adds: the plugin ordered a removed series again by itself", got)
	}
	w.request(bob, arcane, nil, 2)
}

func TestEntryAndFileDeletedIsAddedFromScratch(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.inLibrary(dune, movieFacts(1080))
	w.radarr.Delete(438631)
	w.inLibrary(dune, movieFacts())
	w.shows(id, removed, "Removed")
	again := w.request(alice, dune, nil)
	w.deliver()
	w.shows(again, working, "Searching")
	if got := w.radarr.Count(addMovie); got != 2 {
		t.Errorf("%d adds, want 2", got)
	}
}

func TestEntryDeletedFileKeptStaysAvailable(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.inLibrary(dune, movieFacts(1080))
	w.radarr.Delete(438631)
	w.inLibrary(dune, movieFacts(1080))
	w.pass(48 * time.Hour)
	w.shows(id, done, "Available")
}

// The entry goes while Silo is still to find the file it left behind.
func TestEntryDeletedAfterDownloadWaitsForTheLibrary(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.pass(5 * time.Minute)
	w.radarr.Delete(438631)
	w.pass(30 * time.Minute)
	w.shows(id, working, "Downloaded")
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
}

func TestFileDeletedBeforeSiloSawIt(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.pass(5 * time.Minute)
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 0 })
	w.pass(5 * time.Minute)
	if w.record(id).Phase == removed {
		t.Fatal("a file that is being replaced counted as deleted")
	}
	w.pass(time.Hour)
	w.shows(id, removed, "Removed")
	w.request(bob, dune, nil) // nothing holds the title any more
}

func TestOnlyThe4KCopyIsDeleted(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, []string{standard, uhd})
	w.deliver()
	w.inLibrary(dune, movieFacts(1080, 2160))
	w.shows(id, done, "Available")
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
	if got := w.record(id).Detail; got != "4K was deleted." {
		t.Errorf("detail = %q", got)
	}
	if got := w.parts(id); !slices.Equal(got, []string{"Standard: Available", "4K: It was deleted from the library."}) {
		t.Errorf("parts = %q", got)
	}
	if resp := w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune}); resp.GetRefused().GetCode() != requestsystem.RefusedAvailable {
		t.Errorf("Standard can be requested although it is there: %v", resp)
	}
	w.request(bob, dune, []string{uhd})
}

func TestOnlyOneSeasonIsDeleted(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil, 1, 2)
	w.deliver()
	w.inLibrary(arcane, seriesFacts(join(season(1, 1080), season(2, 1080))))
	w.shows(id, done, "Available")
	w.inLibrary(arcane, seriesFacts(season(2, 1080)))
	if got := w.parts(id); !slices.Equal(got, []string{"Season 1: It was deleted from the library.", "Season 2: Available"}) {
		t.Errorf("parts = %q", got)
	}
	w.request(bob, arcane, nil, 1)
}

// The library says what is there right now. While a better file takes the place
// of the old one, neither is there, and Silo says that it is not sure yet.
func TestFileBeingReplacedIsNotDeleted(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil, 1, 2)
	w.deliver()
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))

	// Season 2 arrives while season 1 is being replaced.
	settling := seriesFacts(season(2, 1080))
	settling.Settling = true
	w.inLibrary(arcane, settling)
	w.shows(id, done, "Available")
	if got := w.parts(id); !slices.Equal(got, []string{"Season 1: Available", "Season 2: Available"}) {
		t.Errorf("parts = %q", got)
	}
	// Whoever misses it can ask for it in the meantime.
	w.request(bob, arcane, nil, 1)

	w.inLibrary(arcane, seriesFacts(season(2, 1080)))
	if got := w.parts(id); !slices.Equal(got, []string{"Season 1: It was deleted from the library.", "Season 2: Available"}) {
		t.Errorf("parts once the loss is certain = %q", got)
	}
}

func TestOutageIsNoDeletion(t *testing.T) {
	for name, intercept := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"no connection": down,
		"gateway error": replies(502, "bad gateway"),
		"key rejected":  replies(401, ""),
		"not found":     replies(404, ""),
		"login page":    replies(200, "<html>sign in</html>"),
		"empty answer":  replies(200, ""),
		"null":          replies(200, "null"),
		"redirect to SSO": func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, "/login", http.StatusFound)
			return true
		},
		"starting service": replies(503, `{"message":"Radarr is starting up"}`),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := w.request(alice, dune, nil)
			w.deliver()
			before := w.record(id)
			w.radarr.Intercept(intercept)
			w.pass(72 * time.Hour)
			after := w.record(id)
			if after.Phase != before.Phase || after.Label != before.Label || after.Detail != before.Detail || !slices.Equal(w.parts(id), []string{"Standard: Searching"}) {
				t.Errorf("an outage changed the request to %v %q %q %q", after.Phase, after.Label, after.Detail, w.parts(id))
			}
			if wait := after.DueAt.AsTime().Sub(w.clock.now()); wait > 30*time.Minute {
				t.Errorf("looks again in %s", wait)
			}
			w.radarr.Intercept(nil)
			w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
			w.pass(time.Hour)
			w.shows(id, working, "Downloaded")
		})
	}
}

func TestTheAPIKeyIsNotCarriedElsewhere(t *testing.T) {
	w := newWorld(t)
	asked := 0
	elsewhere := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = rw.Write([]byte("[]"))
	}))
	defer elsewhere.Close()
	w.radarr.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
		http.Redirect(rw, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
		return true
	})
	id := w.request(alice, dune, nil)
	w.pass(time.Hour)
	if asked != 0 {
		t.Error("the plugin followed a redirect with its API key")
	}
	w.shows(id, waiting, "Waiting for server")
}

func TestOrderWaitsForAServiceThatIsDown(t *testing.T) {
	w := newWorld(t)
	w.radarr.Intercept(down)
	id := w.request(alice, dune, []string{standard, uhd})
	w.pass(3 * time.Hour)
	if got := w.parts(id); !slices.Equal(got, []string{"Standard: Waiting for server. The server is unavailable. Silo keeps trying and sends this request automatically.", "4K: Searching"}) {
		t.Errorf("parts = %q", got)
	}
	w.told("approvers failed: “Dune” (2021) is still waiting to be sent: Radarr is not answering.")
	if len(w.host.told) != 1 {
		t.Errorf("told %q, want one message about the outage", w.host.told)
	}
	w.radarr.Intercept(nil)
	w.pass(time.Hour)
	if got := w.parts(id); !slices.Equal(got, []string{"Standard: Searching", "4K: Searching"}) {
		t.Errorf("parts = %q", got)
	}
	if a, b := w.radarr.Count(addMovie), w.radarr4.Count(addMovie); a != 1 || b != 1 {
		t.Errorf("adds = %d and %d, want one each", a, b)
	}
}

func TestChangedServiceAddress(t *testing.T) {
	t.Run("same server moved", func(t *testing.T) {
		w := newWorld(t)
		id := w.request(alice, dune, nil)
		w.deliver()
		w.radarr.Move()
		w.configure(func(s settings) { s["radarr"].URL = w.radarr.URL })
		w.pass(time.Hour)
		w.shows(id, working, "Searching")
		if got := w.radarr.Count(addMovie); got != 1 {
			t.Errorf("%d adds, want 1", got)
		}
	})
	t.Run("another server", func(t *testing.T) {
		w := newWorld(t)
		id := w.request(alice, dune, nil)
		w.deliver()
		other := arrtest.NewRadarr(t, w.clock.now, duneTV)
		w.configure(func(s settings) { s["radarr"].URL = other.URL })
		w.pass(48 * time.Hour)
		w.shows(id, attention, "Needs attention")
		if got := other.Writes(); len(got) != 0 {
			t.Fatalf("the other server got %v without anyone asking", got)
		}
		// Back at the first one, the order goes on where it was.
		w.configure(func(s settings) { s["radarr"].URL = w.radarr.URL })
		w.pass(2 * time.Hour)
		w.shows(id, working, "Searching")
		w.configure(func(s settings) { s["radarr"].URL = other.URL })
		w.pass(2 * time.Hour)
		w.offers(id, actRetry, actCancel)
		w.do(boss, kindRetry, id)
		w.deliver()
		w.shows(id, working, "Searching")
		if a, b := w.radarr.Count(addMovie), other.Count(addMovie); a != 1 || b != 1 {
			t.Errorf("adds = %d and %d, want one each", a, b)
		}
	})
	// A deleted entry must not be ordered anew because the address changed
	// back and forth in the meantime.
	t.Run("deleted while away", func(t *testing.T) {
		w := newWorld(t)
		id := w.request(alice, dune, nil)
		w.deliver()
		other := arrtest.NewRadarr(t, w.clock.now, duneTV)
		w.configure(func(s settings) { s["radarr"].URL = other.URL })
		w.pass(time.Hour)
		w.radarr.Delete(438631)
		w.configure(func(s settings) { s["radarr"].URL = w.radarr.URL })
		w.pass(2 * time.Hour)
		w.shows(id, ended, "Removed before arrival")
	})
}

func TestTwoVersionsOfOneTitle(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, []string{standard, uhd})
	if got := w.record(id).Permissions; !slices.Equal(got, []string{"request", "request.4k"}) {
		t.Errorf("permissions = %v", got)
	}
	w.deliver()
	if a, b := w.radarr.Movie(438631), w.radarr4.Movie(438631); a == nil || b == nil || a.Profile != arrtest.ProfileHD || b.Profile != arrtest.ProfileUHD {
		t.Fatalf("Radarr has %+v, 4K Radarr has %+v", a, b)
	}
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, working, "Searching")
	if got := w.parts(id); !slices.Equal(got, []string{"Standard: Available", "4K: Searching"}) {
		t.Errorf("parts = %q", got)
	}
	w.told("requester available: “Dune” (2021) is available.")
	w.inLibrary(dune, movieFacts(1080, 1600)) // a cropped 4K film
	w.shows(id, done, "Available")
	w.told("requester available: “Dune” (2021) is available in 4K.")
}

// A 4K file does not stand in for a Standard copy that can be asked for on its
// own, unless it is what the Standard server delivered.
func TestWhatCountsAsStandard(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.inLibrary(dune, movieFacts(2160))
	w.shows(id, working, "Searching")
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 2160 })
	w.pass(time.Hour)
	w.shows(id, done, "Available")

	w = newWorld(t)
	w.configure(func(s settings) { delete(s, "radarr_4k") })
	id = w.request(alice, dune, nil)
	w.inLibrary(dune, movieFacts(2160))
	w.shows(id, done, "Available")
}

func TestTitleThatArrivesAnotherWayIsNotOrdered(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
	w.pass(time.Hour)
	if got := w.radarr.Writes(); len(got) != 0 {
		t.Errorf("Radarr got %v", got)
	}
}

func TestPendingRequestWhoseTitleArrives(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, dune, nil)
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, ended, "Available")
	w.offers(id)
}

func TestSeasonsOfASeriesSonarrHas(t *testing.T) {
	w := newWorld(t)
	existing := arcaneIn()
	existing.Profile, existing.Monitored, existing.MonitorNewItems = arrtest.ProfileHD, true, "none"
	existing.Seasons = map[int]bool{1: true}
	for _, e := range existing.Episodes {
		e.Monitored, e.HasFile = e.Season == 1, e.Season == 1
	}
	w.sonarr.Put(existing)
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))

	id := w.request(alice, arcane, nil, 2, 3)
	w.deliver()
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"SeasonSearch 2"}) {
		t.Errorf("searches = %v, want one for the season that aired", got)
	}
	if got := strings.Join(w.sonarr.Monitored(arcTVDB), " "); got != "S1E1 S1E2 S1E3 S2E1 S2E2 S2E3 S3E1 S3E2 S3E3" {
		t.Errorf("monitored = %s", got)
	}
	if got := w.parts(id); !slices.Equal(got, []string{"Season 2: Searching", "Season 3: Not released yet. The next episode airs on 1 April 2027."}) {
		t.Errorf("parts = %q", got)
	}
	w.shows(id, working, "Searching")
	w.inLibrary(arcane, seriesFacts(join(season(1, 1080), season(2, 1080))))
	w.shows(id, waiting, "Not released yet")
	if got := w.record(id).Detail; got != "1 of 2 available. Season 3: The next episode airs on 1 April 2027." {
		t.Errorf("detail = %q", got)
	}
}

// One season in Silo can be two in Sonarr.
func TestSeasonsAreMatchedByAirDate(t *testing.T) {
	w := newWorld(t)
	first := start.AddDate(-1, 0, 0)
	split := arrtest.Series{TVDBID: arcTVDB, TMDBID: 94605, Title: "Arcane", Profile: arrtest.ProfileHD, Monitored: true, Episodes: slices.Concat(
		arrtest.Weekly(1, 3, start.AddDate(-3, 0, 0)), arrtest.Weekly(2, 2, first), arrtest.Weekly(3, 4, first.AddDate(0, 0, 14)),
	)}
	w.sonarr.Put(split)
	facts := &pluginv1.LibraryTitleFacts{Present: true, Seasons: []*pluginv1.LibrarySeasonFacts{{Number: 2}}}
	for i := range 4 { // season 2 in Silo: Sonarr's season 2 and half of its season 3
		facts.Seasons[0].Episodes = append(facts.Seasons[0].Episodes, &pluginv1.LibraryEpisodeFacts{
			Number: int32(i + 1), AirDate: first.AddDate(0, 0, 7*i).Format(time.DateOnly),
		})
	}
	w.inLibrary(arcane, facts)
	w.request(alice, arcane, nil, 2)
	w.deliver()
	if got := strings.Join(w.sonarr.Monitored(arcTVDB), " "); got != "S2E1 S2E2 S3E1 S3E2" {
		t.Errorf("monitored = %s", got)
	}
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"SeasonSearch 2", "EpisodeSearch [3001 3002]"}) {
		t.Errorf("searches = %v", got)
	}
}

func TestWholeSeries(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil)
	w.deliver()
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"MissingEpisodeSearch all"}) {
		t.Errorf("searches = %v, want only Sonarr's own", got)
	}
	w.shows(id, working, "Searching")
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))
	w.shows(id, working, "Searching")
	w.inLibrary(arcane, seriesFacts(join(season(1, 1080), season(2, 1080))))
	w.shows(id, done, "Available")
}

func TestIncompleteEpisodeMetadataOnlyBlocksWholeSeries(t *testing.T) {
	w := newWorld(t)
	w.configure(func(s settings) { delete(s, "sonarr_4k") })
	first := start.AddDate(-2, 0, 0)
	facts := inSeasons(weekly(1, 3, 3, 3, first))
	facts.EpisodeMetadataIncomplete = true
	w.inLibrary(arcane, facts)
	if got := w.act(alice, create(arcane, 1)).GetRefused().GetCode(); got != requestsystem.RefusedAvailable {
		t.Errorf("the catalog gap reopened a complete season: %q", got)
	}

	// Sonarr has every file it knows about. Silo still lacks season 2's metadata.
	w.useSonarr(arrtest.Weekly(1, 3, first))
	id := w.request(alice, arcane, nil)
	w.deliver()
	w.sonarr.Change(arcTVDB, func(s *arrtest.Series) {
		for _, e := range s.Episodes {
			e.HasFile = true
		}
	})
	w.pass(time.Hour)
	w.shows(id, working, "Downloaded")
	facts.EpisodeMetadataIncomplete = false
	// A profile can see only another library with early releases.
	early := weekly(2, 3, 3, 3, start.AddDate(0, 1, 0))
	w.host.visible = map[person]*pluginv1.LibraryTitleFacts{alice: inSeasons(early)}
	w.inLibrary(arcane, inSeasons(facts.Seasons[0], early))
	w.shows(id, attention, "Needs attention")
	w.host.visible = nil
	w.inLibrary(arcane, facts)
	w.shows(id, done, "Available")
	facts.EpisodeMetadataIncomplete = true
	w.inLibrary(arcane, facts)
	w.shows(id, done, "Available")
}

func TestOnlyPartOfTheOrderIsVisible(t *testing.T) {
	for _, version := range []string{standard, uhd} {
		t.Run(version, func(t *testing.T) {
			w := newWorld(t)
			if version == standard {
				w.configure(func(s settings) { delete(s, "sonarr_4k") })
			}
			id := w.request(alice, arcane, []string{version}, 1)
			all := season(1, 2160)
			if version == standard {
				all[1001] = 1080
			}
			partial := map[person]*pluginv1.LibraryTitleFacts{alice: seriesFacts(map[int]int32{1001: all[1001]})}
			w.host.visible = partial
			w.inLibrary(arcane, seriesFacts(all))
			w.pass(24 * time.Hour)
			w.shows(id, attention, "Needs attention")
			if w.changes() != 0 || slices.ContainsFunc(w.host.told, func(s string) bool { return strings.HasPrefix(s, "requester available") }) {
				t.Fatalf("ordered or announced a partially visible season: %q", w.host.told)
			}
			w.host.visible = nil
			w.inLibrary(arcane, seriesFacts(all))
			w.shows(id, done, "Available")
			w.inLibrary(arcane, seriesFacts(nil))
			w.host.visible = partial
			w.inLibrary(arcane, seriesFacts(all))
			w.shows(id, removed, "Removed")
		})
	}
}

func TestOnlyTheMissingSeasonIsMonitored(t *testing.T) {
	w := newWorld(t)
	existing := arcaneIn()
	existing.Profile, existing.Monitored = arrtest.ProfileHD, true
	for _, e := range existing.Episodes {
		e.HasFile = e.Season == 1
	}
	w.sonarr.Put(existing)
	id := w.request(alice, arcane, nil, 1, 2)
	// Sonarr counts three episodes in season 1 and Silo lists four.
	// The profile only has access to the first two.
	first := start.AddDate(-2, 0, 0)
	w.host.visible = map[person]*pluginv1.LibraryTitleFacts{alice: inSeasons(weekly(1, 2, 2, 2, first))}
	w.inLibrary(arcane, inSeasons(weekly(1, 4, 3, 4, first)))
	w.pass(time.Hour)
	w.shows(id, attention, "Needs attention")
	w.monitors("S2E1 S2E2 S2E3")
}

func TestWholeSeriesTracksDeliveredSeasons(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil)
	w.deliver()
	both := join(season(1, 1080), season(2, 1080))
	w.inLibrary(arcane, seriesFacts(both))
	w.shows(id, done, "Available")
	writes := len(w.sonarr.Writes())

	// Season 3 airs later. Nothing the requester received has been lost.
	w.restart()
	w.pass(60 * 24 * time.Hour)
	w.inLibrary(arcane, seriesFacts(both))
	if got := w.record(id).Detail; got != "" {
		t.Fatalf("new episodes changed a delivery: %q", got)
	}

	// Season 3 arriving cannot cover for the loss of season 2.
	changed := seriesFacts(join(season(1, 1080), season(3, 1080)))
	changed.Settling = true
	w.inLibrary(arcane, changed)
	if got := w.record(id).Detail; got != "" {
		t.Fatalf("reported a loss while settling: %q", got)
	}
	changed.Settling = false
	w.inLibrary(arcane, changed)
	if got := w.record(id).Detail; got != "Season 2 was deleted." {
		t.Errorf("after losing season 2: %q", got)
	}
	if len(w.sonarr.Writes()) != writes || w.record(id).DueAt != nil {
		t.Error("a missing season restarted a completed order")
	}
	w.inLibrary(arcane, seriesFacts(both))
	if got := w.record(id).Detail; got != "" {
		t.Errorf("restored season still missing: %q", got)
	}
}

func TestRemovedSeriesWaitsForVisibleDelivery(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, arcane, nil)
	w.deliver()
	both := seriesFacts(join(season(1, 1080), season(2, 1080)))
	w.inLibrary(arcane, both)
	w.shows(id, done, "Available")
	w.inLibrary(arcane, seriesFacts(nil))
	w.shows(id, removed, "Removed")

	w.inLibrary(arcane, seriesFacts(map[int]int32{1001: 1080}))
	w.shows(id, removed, "Removed")
	// A scan may only list the first season so far.
	w.inLibrary(arcane, &pluginv1.LibraryTitleFacts{Present: true, Seasons: both.Seasons[:1]})
	w.shows(id, removed, "Removed")
	w.host.hidden[alice] = true
	w.inLibrary(arcane, both)
	w.shows(id, removed, "Removed")
	w.host.hidden[alice] = false
	// Season 3 has aired since the original delivery. It was never requested.
	w.pass(60 * 24 * time.Hour)
	w.inLibrary(arcane, both)
	w.shows(id, done, "Available")
}

// The first request of a whole series after others took single seasons.
func TestWholeSeriesSonarrHas(t *testing.T) {
	w := newWorld(t)
	existing := arcaneIn()
	existing.Profile, existing.MonitorNewItems = arrtest.ProfileHD, "none"
	w.sonarr.Put(existing)
	w.request(alice, arcane, nil)
	w.deliver()
	if got := w.sonarr.Commands(); !slices.Equal(got, []string{"SeasonSearch 1", "SeasonSearch 2"}) {
		t.Errorf("searches = %v", got)
	}
	if got := len(w.sonarr.Monitored(arcTVDB)); got != 9 {
		t.Errorf("%d episodes are monitored, want 9", got)
	}
}

func TestSlowAddIsWaitedFor(t *testing.T) {
	w := newWorld(t)
	w.sonarr.SlowAdd = true
	id := w.request(alice, arcane, nil, 1)
	w.pass(20 * time.Minute)
	w.shows(id, working, "Getting ready")
	w.sonarr.FinishAdds()
	w.pass(time.Minute)
	w.shows(id, working, "Searching")
	if got := w.sonarr.Count(addSeries); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}

func TestSeriesWithOnlyATMDBNumber(t *testing.T) {
	w := newWorld(t)
	title := &pluginv1.RequestTitle{MediaType: series, ExternalIds: map[string]string{"tmdb": "94605"}, Name: "Arcane"}
	id := w.request(alice, title, nil, 1)
	w.deliver()
	w.shows(id, working, "Searching")
	if !w.sonarr.Has(arcTVDB) {
		t.Error("the series was not added")
	}
}

func TestMonitorMoviesOffNeverSearches(t *testing.T) {
	for name, test := range map[string]struct{ there, monitored bool }{
		"new movie": {}, "movie Radarr has": {there: true}, "movie Radarr monitors": {there: true, monitored: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.configure(func(s settings) { s["radarr"].MonitorMovies = false })
			if test.there {
				w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Monitored: test.monitored})
			}
			id := w.request(alice, dune, nil)
			w.pass(24 * time.Hour)
			label := "Waiting to start"
			if test.monitored {
				label = "Waiting for a release"
			}
			w.shows(id, working, label)
			if got := w.radarr.Commands(); len(got) != 0 || w.radarr.Movie(438631).Monitored != test.monitored {
				t.Errorf("searches = %v, monitored = %v", got, w.radarr.Movie(438631).Monitored)
			}
		})
	}
}

func TestSearchOff(t *testing.T) {
	w := newWorld(t)
	w.configure(func(s settings) { s["radarr"].SearchOnAdd, s["sonarr"].SearchOnAdd = false, false })
	existing := arcaneIn()
	existing.Profile = arrtest.ProfileHD
	w.sonarr.Put(existing)
	m, s := w.request(alice, dune, nil), w.request(alice, arcane, nil, 1)
	w.pass(24 * time.Hour)
	w.shows(m, working, "Waiting for a release")
	w.shows(s, working, "Waiting for a release")
	if a, b := w.radarr.Commands(), w.sonarr.Commands(); len(a)+len(b) != 0 {
		t.Errorf("searches = %v %v", a, b)
	}
}

func TestQualityProfileHasToFitTheVersion(t *testing.T) {
	for name, test := range map[string]struct {
		slot     string
		profile  int
		versions []string
		detail   string
	}{
		"Standard that can fetch 4K": {"radarr", arrtest.ProfileAny, []string{standard}, "Radarr: the quality profile “Any” allows 4K."},
		"4K that cannot":             {"radarr_4k", arrtest.ProfileHD, []string{uhd}, "Radarr: the quality profile “HD-1080p” does not allow 4K."},
		"deleted profile":            {"radarr", 99, []string{standard}, "Radarr no longer has the chosen quality profile."},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.configure(func(s settings) { s[test.slot].QualityProfileID = test.profile })
			id := w.request(alice, dune, test.versions)
			w.pass(3 * time.Hour)
			w.shows(id, attention, "Needs attention")
			w.told("approvers failed: “Dune” (2021) needs attention: " + test.detail)
			if got := append(w.radarr.Writes(), w.radarr4.Writes()...); len(got) != 0 {
				t.Fatalf("sent %v", got)
			}
			if strings.Contains(w.record(id).Reason, "“") {
				t.Errorf("the requester reads the profile's name: %q", w.record(id).Reason)
			}
			// It goes on by itself once the settings are right.
			w.configure(func(s settings) {
				s["radarr"].QualityProfileID, s["radarr_4k"].QualityProfileID = arrtest.ProfileHD, arrtest.ProfileUHD
			})
			w.pass(2 * time.Hour)
			w.shows(id, working, "Searching")
		})
	}
	t.Run("entry with another profile", func(t *testing.T) {
		w := newWorld(t)
		w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileAny})
		id := w.request(alice, dune, nil)
		w.pass(time.Hour)
		w.shows(id, attention, "Needs attention")
		if got := w.radarr.Writes(); len(got) != 0 {
			t.Errorf("sent %v", got)
		}
	})
}

func TestRefusedAdd(t *testing.T) {
	w := newWorld(t)
	w.configure(func(s settings) { s["radarr"].RootFolder = "/gone" })
	id := w.request(alice, dune, nil)
	w.deliver()
	w.shows(id, attention, "Needs attention")
	if told := strings.Join(w.host.told, " "); strings.Contains(w.record(id).Reason+told+string(w.record(id).Data), "gone") {
		t.Errorf("a server path was stored: %q, %q, %s", w.record(id).Reason, told, w.record(id).Data)
	}
	w.told("approvers failed: “Dune” (2021) was rejected by Radarr: Root folder '…' does not exist.")
	w.pass(48 * time.Hour)
	if got := w.radarr.Count(addMovie); got > 8 {
		t.Errorf("%d tries in two days", got)
	}
	// Nothing went to the old address, so a new one is no reason to ask.
	w.radarr.Move()
	w.configure(func(s settings) { s["radarr"].RootFolder, s["radarr"].URL = arrtest.Folder, w.radarr.URL })
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, working, "Searching")
}

func TestFailedDownload(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.SetQueue(arrtest.Download{ID: "a", EntryID: 101, Status: "failed", State: "failed"})
	w.pass(20 * time.Minute)
	w.shows(id, working, "Searching")
	w.radarr.StopRedownloads()
	w.pass(20 * time.Minute)
	w.shows(id, attention, "Download failed")
	searches := len(w.radarr.Commands())
	w.pass(24 * time.Hour)
	if got := len(w.radarr.Commands()); got != searches {
		t.Fatalf("searched %d times more by itself", got-searches)
	}
	w.do(boss, kindRetry, id)
	w.deliver()
	w.shows(id, working, "Searching")
	if got := len(w.radarr.Commands()); got != searches+1 {
		t.Errorf("%d searches after a retry, want 1", got-searches)
	}
}

func TestMonitoringTurnedOffInRadarrIsLeftOff(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Monitored = false })
	w.pass(24 * time.Hour)
	w.shows(id, attention, "On hold")
	if w.radarr.Movie(438631).Monitored {
		t.Fatal("the plugin overruled an administrator")
	}
	w.do(boss, kindRetry, id)
	w.deliver()
	if !w.radarr.Movie(438631).Monitored {
		t.Error("a retry did not turn monitoring on")
	}
}

func TestDownloadedButNeverFound(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.deliver()
	w.radarr.Change(438631, func(m *arrtest.Movie) { m.Resolution = 1080 })
	w.pass(25 * time.Hour)
	w.shows(id, attention, "Not in the library")
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
}

func TestTitleInALibraryTheRequesterCannotOpen(t *testing.T) {
	w := newWorld(t)
	w.host.hidden[alice] = true
	w.inLibrary(dune, movieFacts(1080))
	id := w.request(alice, dune, nil)
	w.pass(24 * time.Hour)
	w.shows(id, attention, "Needs attention")
	if got := w.radarr.Writes(); len(got) != 0 {
		t.Errorf("ordered what is there: %v", got)
	}
	if text := w.record(id).Reason + w.record(id).Detail; strings.Contains(text, "library") {
		t.Errorf("the requester learns of the library: %q", text)
	}
	w.host.hidden[alice] = false
	w.inLibrary(dune, movieFacts(1080))
	w.shows(id, done, "Available")
}

func TestAnimeGoesToItsOwnFolder(t *testing.T) {
	w := newWorld(t)
	anime := arcaneIn()
	anime.Anime = true
	w.sonarr = arrtest.NewSonarr(t, w.clock.now, anime)
	w.configure(func(s settings) {
		s["sonarr"].URL = w.sonarr.URL
		s["sonarr"].AnimeEnabled, s["sonarr"].AnimeRootFolder, s["sonarr"].AnimeTags = true, "/anime", []int{7}
	})
	w.request(alice, arcane, nil)
	w.deliver()
	if p := w.sonarr.Payload; p["rootFolderPath"] != "/anime" || p["seriesType"] != "anime" || len(p["tags"].([]any)) != 1 {
		t.Errorf("added with %v", p)
	}
}

func TestAnimeOverridesFollowSiloWhenProvidersDisagree(t *testing.T) {
	w := newWorld(t)
	anime := arcaneIn()
	anime.Anime = true
	w.sonarr = arrtest.NewSonarr(t, w.clock.now, anime)
	w.configure(func(s settings) {
		s["sonarr"].URL = w.sonarr.URL
		for _, key := range []string{"sonarr", "radarr"} {
			s[key].AnimeEnabled, s[key].AnimeRootFolder = true, "/anime"
		}
	})
	for _, title := range []*pluginv1.RequestTitle{arcane, dune} {
		resp := w.act(alice, &pluginv1.RequestActionRequest{
			Kind: kindCreate, Title: title, TitleFacts: &pluginv1.RequestTitleFacts{Anime: title == dune},
		})
		if resp.GetDone() == nil {
			t.Fatal(resp)
		}
	}
	w.restart()
	w.deliver()
	if p := w.sonarr.Payload; p["rootFolderPath"] != arrtest.Folder || p["seriesType"] != "standard" {
		t.Errorf("Silo marked the series as non-anime: %v", p)
	}
	if p := w.radarr.Payload; p["rootFolderPath"] != "/anime" {
		t.Errorf("Silo marked the movie as anime: %v", p)
	}
}

func TestWatchlistRemoval(t *testing.T) {
	removal := &pluginv1.RequestWatchlistRemoved{AccountId: alice.account, ProfileId: alice.profile, Title: dune}
	fromWatchlist := &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Origin: "watchlist"}
	t.Run("not ordered yet", func(t *testing.T) {
		w := newWorld(t)
		id := w.act(alice, fromWatchlist).GetDone().GetRecordIds()[0]
		w.handle(w.event(removal))
		w.shows(id, ended, "Cancelled")
		w.pass(time.Hour)
		if got := w.radarr.Writes(); len(got) != 0 {
			t.Errorf("ordered a withdrawn request: %v", got)
		}
	})
	t.Run("ordered", func(t *testing.T) {
		w := newWorld(t)
		id := w.act(alice, fromWatchlist).GetDone().GetRecordIds()[0]
		w.deliver()
		w.handle(w.event(removal))
		w.shows(id, working, "Searching")
	})
	t.Run("asked for directly", func(t *testing.T) {
		w := newWorld(t)
		id := w.request(alice, dune, nil)
		w.handle(w.event(removal))
		w.shows(id, waiting, "Requested")
	})
	t.Run("someone else's", func(t *testing.T) {
		w := newWorld(t)
		id := w.act(bob, fromWatchlist).GetDone().GetRecordIds()[0]
		w.handle(w.event(removal))
		w.shows(id, waiting, "Requested")
	})
}

func TestPersonRemovedWhileTheirOrderIsSent(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.radarr.Applied(func(string) bool {
		w.host.mu.Lock()
		defer w.host.mu.Unlock()
		delete(w.host.records, id)
		return true
	})
	w.deliver()
	event := w.event(&pluginv1.RequestPersonRemoved{AccountId: alice.account})
	if got := w.handle(event); !slices.Equal(got, []string{event.Id}) {
		t.Errorf("handled = %v", got)
	}
	late := w.event(&pluginv1.RequestRecordRef{Id: id, Revision: 1})
	if got := w.handle(late); !slices.Equal(got, []string{late.Id}) {
		t.Error("a due event of a record that is gone keeps coming back")
	}
}

func TestRequesterLosesAccessBeforeTheOrder(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, dune, nil)
	w.deliver()
	w.do(boss, kindApprove, id)
	w.radarr.Intercept(down) // approved, but not started at Radarr
	w.deliver()
	w.radarr.Intercept(nil)
	w.shows(id, waiting, "Waiting for server")

	w = newWorld(t)
	w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Release: start.AddDate(0, 0, 10)})
	id = w.request(alice, dune, nil)
	w.deliver()
	w.shows(id, waiting, "Not released yet")
	w.host.grants[alice]["request"] = 0
	w.pass(12 * 24 * time.Hour)
	w.shows(id, ended, "Stopped")
	if !w.record(id).GetFailed() {
		t.Error("losing permission appeared as a cancellation")
	}
	if got := w.radarr.Commands(); len(got) != 0 {
		t.Errorf("searched for someone who may not request: %v", got)
	}
}

func TestApprovalNeededByTheTimeItStarts(t *testing.T) {
	w := newWorld(t)
	w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Release: start.AddDate(0, 0, 10)})
	id := w.request(alice, dune, nil)
	w.deliver()
	w.host.grants[alice]["request"] = needsAsking
	w.pass(12 * 24 * time.Hour)
	w.shows(id, waiting, "Waiting for approval")
	if got := w.radarr.Commands(); len(got) != 0 {
		t.Errorf("searched without approval: %v", got)
	}
	w.told("approvers submitted: “Dune” (2021) was requested and is waiting for approval.")
	w.do(boss, kindApprove, id)
	w.deliver()
	w.shows(id, working, "Searching")
}

func TestRepeatedAndLateEvents(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	first := w.event(&pluginv1.RequestRecordRef{Id: id, Revision: 1})
	same := w.event(&pluginv1.RequestRecordRef{Id: id, Revision: 1})
	w.handle(first, same, first)
	for range 3 {
		w.handle(first)
		w.handle(w.event(dune))
	}
	if a, b := w.radarr.Count(addMovie), len(w.radarr.Commands()); a != 1 || b != 1 {
		t.Fatalf("%d adds and %d searches, want one each", a, b)
	}
	// An event about an earlier state of a finished request.
	w.inLibrary(dune, movieFacts(1080))
	revision := w.record(id).Revision
	w.handle(first)
	w.handle(w.event(dune))
	if got := w.record(id).Revision; got != revision {
		t.Errorf("late events wrote revision %d over %d", got, revision)
	}
}

// Silo clears a due time that is still the old one when its event is
// acknowledged. A plugin whose clock is behind must not lose the record so.
func TestClockBehindTheDatabase(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.radarr.Applied(func(string) bool { return false }) // leaves a change in flight
	w.deliver()
	w.radarr.Applied(nil)
	record := w.record(id)
	if left := record.DueAt.AsTime().Sub(w.clock.now()); left < 2*time.Minute {
		t.Fatalf("the unknown change is looked up after %s", left)
	}
	// Silo's clock is five minutes ahead and finds the record due.
	due := micros(record.DueAt)
	event := w.event(&pluginv1.RequestRecordRef{Id: id, Revision: record.Revision})
	for _, handled := range w.handle(event) {
		if handled == event.Id && micros(w.record(id).DueAt) == due {
			t.Error("the event was acknowledged with the old due time, which strands the request")
		}
	}
	w.pass(10 * time.Minute)
	w.shows(id, working, "Searching")
	if got := w.radarr.Count(addMovie); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}

// Another process of the plugin may be at work on a record. A library change
// must neither send the order twice nor write over the record.
func TestLibraryChangeWhileAnOrderIsSent(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	other := New(func() Host { return w.host })
	other.now = w.clock.now
	other.settings.Store(&w.config)
	seen := false
	w.radarr.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && !seen {
			seen = true
			revision := w.record(id).Revision
			if _, err := other.Handle(t.Context(), &pluginv1.HandleRequestEventsRequest{Events: []*pluginv1.RequestEvent{w.event(dune)}}); err != nil {
				t.Error(err)
			}
			if got := w.record(id).Revision; got != revision {
				t.Error("the other process wrote over a record that is being worked on")
			}
		}
		return false
	})
	w.deliver()
	w.shows(id, working, "Searching")
	if got := w.radarr.Count(addMovie); got != 1 {
		t.Errorf("%d adds, want 1", got)
	}
}

func TestAnUnreadableRecordComesBack(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.record(id).Data = []byte(`{"v":99}`)
	good := w.request(bob, arcane, nil)
	w.record(id).DueAt = timestamppb.New(w.clock.now())
	w.deliver()
	if w.record(id).DueAt == nil {
		t.Error("a record of a newer plugin was given up")
	}
	w.shows(good, working, "Searching")
}
