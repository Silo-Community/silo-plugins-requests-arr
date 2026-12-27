package arr

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

var today = time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

func day(years, months, days int) time.Time { return today.AddDate(years, months, days) }

// inSilo is a season as Silo knows it. The zero time is no date.
func inSilo(number, count int, first time.Time) SeasonDetail {
	d := SeasonDetail{Number: number, EpisodeCount: count}
	if !first.IsZero() {
		d.FirstAirDate = first.Format(time.DateOnly)
	}
	return d
}

// undated takes the dates off all episodes after the first keep.
func undated(keep int, episodes []*arrtest.Episode) []*arrtest.Episode {
	for _, e := range episodes[keep:] {
		e.Aired = time.Time{}
	}
	return episodes
}

// later are count more episodes of a season that has some already.
func later(season, after, count int, first time.Time) []*arrtest.Episode {
	episodes := arrtest.Weekly(season, count, first)
	for _, e := range episodes {
		e.ID, e.Number = e.ID+after, e.Number+after
	}
	return episodes
}

func sonarrWith(t *testing.T, series arrtest.Series) (*arrtest.Sonarr, *OrderClient) {
	series.TVDBID, series.TMDBID, series.Title, series.Profile = 7, 8, "Show", arrtest.ProfileHD
	now := func() time.Time { return today }
	sonarr := arrtest.NewSonarr(t, now, series)
	sonarr.Put(series)
	profile := arrtest.ProfileHD
	return sonarr, NewOrderClient(Instance{Kind: "sonarr", BaseURL: sonarr.URL, APIKeyRef: arrtest.Key, RootFolder: arrtest.Folder, QualityProfileID: &profile}, now)
}

func seasonOrder(details []SeasonDetail, seasons ...int) Order {
	tvdb := 7
	return Order{Request: Request{MediaType: MediaTypeSeries, TMDBID: 8, TVDBID: &tvdb, Seasons: seasons, SeasonDetails: details}}
}

func TestWhereASeasonIs(t *testing.T) {
	two := func(first, second time.Time) []*arrtest.Episode {
		return slices.Concat(arrtest.Weekly(1, 12, first), arrtest.Weekly(2, 12, second))
	}
	// Silo's season 1 is Sonarr's 1 and 2.
	split := two(day(-2, 0, 0), day(-1, 0, 0))
	const unlisted = "not listed"
	for name, test := range map[string]struct {
		silo   []SeasonDetail
		sonarr []*arrtest.Episode
		ended  bool
		season int
		want   string // Sonarr's seasons, how many episodes if only a part of them, "short"
	}{
		// Another season covers what has the number.
		"announced with a date":        {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0)), inSilo(2, 12, day(0, 2, 0))}, sonarr: split, season: 2, want: unlisted},
		"announced without a date":     {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0)), inSilo(2, 0, time.Time{})}, sonarr: split, season: 2, want: unlisted},
		"announced without a count":    {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0)), inSilo(2, 0, day(0, 2, 0))}, sonarr: split, season: 2, want: unlisted},
		"no dates but clear counts":    {silo: []SeasonDetail{inSilo(1, 24, time.Time{}), inSilo(2, 0, time.Time{})}, sonarr: split, season: 2, want: unlisted},
		"only its own date":            {silo: []SeasonDetail{inSilo(2, 12, day(0, 2, 0))}, sonarr: split, season: 2, want: unlisted},
		"an earlier one aired later":   {silo: []SeasonDetail{inSilo(1, 0, day(0, -3, 0)), inSilo(3, 0, time.Time{})}, sonarr: slices.Concat(split, arrtest.Weekly(3, 3, day(0, -9, 0))), season: 3, want: unlisted},
		"follows a split one":          {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0)), inSilo(2, 0, time.Time{})}, sonarr: slices.Concat(split, arrtest.Weekly(3, 12, day(0, 2, 0))), season: 2, want: "[3]"},
		"follows one that was put off": {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0)), inSilo(2, 12, day(0, 2, 0))}, sonarr: slices.Concat(split, arrtest.Weekly(3, 12, day(0, 5, 0))), season: 2, want: "[3]"},
		"rest of a merged one":         {silo: []SeasonDetail{inSilo(1, 12, day(-2, 0, 0)), inSilo(2, 12, time.Time{})}, sonarr: slices.Concat(arrtest.Weekly(1, 24, day(-2, 0, 0)), arrtest.Weekly(2, 12, day(-1, 0, 0))), season: 2, want: unlisted},

		// Old series whose dates are missing or differ.
		"no date":                       {silo: []SeasonDetail{inSilo(1, 12, day(-2, 0, 0)), inSilo(2, 12, time.Time{})}, sonarr: two(day(-2, 0, 0), day(-1, 0, 0)), season: 2, want: "[2]"},
		"no dates at all":               {silo: []SeasonDetail{inSilo(1, 13, time.Time{}), inSilo(2, 11, time.Time{})}, sonarr: two(day(-9, 0, 0), day(-8, 0, 0)), season: 2, want: "[2]"},
		"no date in Sonarr":             {silo: []SeasonDetail{inSilo(1, 12, day(-9, 0, 0)), inSilo(2, 12, day(-8, 0, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-9, 0, 0)), undated(0, arrtest.Weekly(2, 12, today))), season: 2, want: "[2]"},
		"date some days off":            {silo: []SeasonDetail{inSilo(2, 12, day(-1, 0, 5))}, sonarr: two(day(-2, 0, 0), day(-1, 0, 0)), season: 2, want: "[2]"},
		"wrong date between two others": {silo: []SeasonDetail{inSilo(1, 12, day(-9, 0, 0)), inSilo(2, 12, day(-7, 5, 0)), inSilo(3, 5, day(-7, 0, 0))}, sonarr: slices.Concat(two(day(-9, 0, 0), day(-8, 0, 0)), arrtest.Weekly(3, 5, day(-7, 0, 0))), season: 2, want: "[2]"},
		"wrong date of the only one":    {silo: []SeasonDetail{inSilo(1, 12, day(-9, 3, 0))}, sonarr: arrtest.Weekly(1, 12, day(-9, 0, 0)), season: 1, want: "[1]"},

		// Counts that differ, and seasons that span more than one.
		"finale counted twice":          {silo: []SeasonDetail{inSilo(1, 13, day(-2, 0, 0))}, sonarr: split, season: 1, want: "[1]"},
		"two more, a week before":       {silo: []SeasonDetail{inSilo(1, 14, day(-2, 0, 0))}, sonarr: two(day(-2, 0, 0), day(-2, 0, 84)), season: 1, want: "[1]"},
		"spans both":                    {silo: []SeasonDetail{inSilo(1, 24, day(-2, 0, 0))}, sonarr: split, season: 1, want: "[1 2]"},
		"spans a part of the next":      {silo: []SeasonDetail{inSilo(1, 18, day(-2, 0, 0))}, sonarr: split, season: 1, want: "[1 2] 18"},
		"ends where the next one does":  {silo: []SeasonDetail{inSilo(1, 18, day(-2, 0, 0)), inSilo(2, 12, day(-1, 0, 0))}, sonarr: split, season: 1, want: "[1]"},
		"the last date is in the next":  {silo: []SeasonDetail{{Number: 1, EpisodeCount: 14, FirstAirDate: "2025-03-01", LastAirDate: day(-1, 0, 7).Format(time.DateOnly)}}, sonarr: split, season: 1, want: "[1 2] 14"},
		"Silo knows only the first one": {silo: []SeasonDetail{inSilo(1, 12, day(-2, 0, 0)), inSilo(2, 1, day(-1, 0, 0))}, sonarr: split, season: 2, want: "[2]"},
		"first half of a merged one":    {silo: []SeasonDetail{inSilo(1, 12, day(-2, 0, 0)), inSilo(2, 12, day(-1, 0, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-2, 0, 0)), later(1, 12, 12, day(-1, 0, 0))), season: 1, want: "[1] 12"},
		"next half after a break":       {silo: []SeasonDetail{inSilo(1, 12, day(-2, 0, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-2, 0, 0)), later(1, 12, 2, day(-1, 0, 0))), season: 1, want: "[1] 12"},

		// What Sonarr can still list.
		"last ones without a date":        {silo: []SeasonDetail{inSilo(1, 8, day(0, 0, -1))}, sonarr: undated(6, arrtest.Weekly(1, 8, day(0, 0, -1))), season: 1, want: "[1]"},
		"second half not listed":          {silo: []SeasonDetail{inSilo(1, 24, day(0, -4, 0))}, sonarr: arrtest.Weekly(1, 12, day(0, -4, 0)), season: 1, want: "[1] short"},
		"second half without a date":      {silo: []SeasonDetail{inSilo(1, 24, day(0, -4, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(0, -4, 0)), undated(0, arrtest.Weekly(2, 12, today))), season: 1, want: "[1] short"},
		"never listed":                    {silo: []SeasonDetail{inSilo(1, 24, day(-3, 0, 0))}, sonarr: arrtest.Weekly(1, 12, day(-3, 0, 0)), season: 1, want: "[1]"},
		"ended":                           {silo: []SeasonDetail{inSilo(1, 24, day(0, -4, 0))}, sonarr: arrtest.Weekly(1, 12, day(0, -4, 0)), ended: true, season: 1, want: "[1]"},
		"Sonarr monitors the last one":    {silo: []SeasonDetail{inSilo(1, 9, day(0, -1, 0))}, sonarr: arrtest.Weekly(1, 8, day(0, -1, 0)), season: 1, want: "[1]"},
		"later half that is still listed": {silo: []SeasonDetail{inSilo(2, 12, day(0, 0, -1))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-1, 0, 0)), later(1, 12, 3, day(0, 0, -1))), season: 2, want: "[1] 3 short"},
		"later half that misses its last": {silo: []SeasonDetail{inSilo(2, 12, day(0, -2, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-1, 0, 0)), later(1, 12, 11, day(0, -2, 0))), season: 2, want: "[1] 11 short"},
		"later half with another count":   {silo: []SeasonDetail{inSilo(2, 12, day(-1, 0, 0))}, sonarr: slices.Concat(arrtest.Weekly(1, 12, day(-2, 0, 0)), later(1, 12, 11, day(-1, 0, 0))), season: 2, want: "[1] 11"},
	} {
		t.Run(name, func(t *testing.T) {
			_, client := sonarrWith(t, arrtest.Series{Episodes: test.sonarr, Ended: test.ended})
			note := OrderNote{}
			report, write, err := client.Plan(t.Context(), seasonOrder(test.silo, test.season), &note)
			if err != nil {
				t.Fatal(err)
			}
			got := unlisted
			if season := note.Seasons[test.season]; season != nil {
				got = fmt.Sprint(season.In)
				if season.Episodes != nil {
					got += fmt.Sprintf(" %d", len(season.Episodes))
				}
				if season.Short {
					got += " short"
				}
			}
			if got != test.want {
				t.Errorf("season %d is %s, want %s", test.season, got, test.want)
			}
			if got == unlisted && (write != nil || report.Units[test.season].State != Unlisted) {
				t.Errorf("a season that is not listed: state %d, write %v", report.Units[test.season].State, write)
			}
		})
	}
}

// Sonarr takes the whole series at once. Two orders for it that both read it
// before either has written would undo one another.
func TestChangesOfASeriesTakeTurns(t *testing.T) {
	sonarr, client := sonarrWith(t, arrtest.Series{Episodes: slices.Concat(arrtest.Weekly(1, 3, day(-2, 0, 0)), arrtest.Weekly(2, 3, day(-1, 0, 0)))})
	plan := func(season int) *Write {
		_, write, err := client.Plan(t.Context(), seasonOrder(nil, season), &OrderNote{})
		if err != nil || write == nil || write.Name != WriteMonitor {
			t.Fatalf("season %d: write = %v, err = %v", season, write, err)
		}
		return write
	}
	first, second := plan(1), plan(2)
	inside := false
	sonarr.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if inside {
			t.Errorf("%s %s while the series is being changed", r.Method, r.URL.Path)
		} else if r.Method == http.MethodPut {
			inside = true
			// The first has read the series and is about to write it.
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if err := second.Do(ctx); err == nil {
				t.Error("the second change did not wait")
			}
			inside = false
		}
		return false
	})
	if err := first.Do(t.Context()); err != nil {
		t.Fatal(err)
	}
	sonarr.Intercept(nil)
	if err := second.Do(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sonarr.Monitored(7), " "); got != "S1E1 S1E2 S1E3 S2E1 S2E2 S2E3" {
		t.Errorf("monitored = %s", got)
	}
}
