package arr

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Season requests name seasons as the host numbers them (TMDB), and Sonarr
// numbers some series differently: TMDB's one 24-episode season of DAN DA
// DAN is Sonarr's seasons 1 and 2. When the host sends a season's first air
// date and episode count, the plugin selects the corresponding episodes
// in air date order. Without usable details or a matching premiere, it
// falls back to the season number.

const (
	defaultAddPoll = time.Second
	// defaultAddWait bounds the wait for Sonarr to finish adding a series,
	// usually well under a second. It stays well inside the host's 60s
	// request_router call limit, which covers every connection of a request.
	defaultAddWait = 20 * time.Second
)

// ErrStillAdding means that the series ID or its season list is not
// ready yet. Retrying the submission adopts the series.
var ErrStillAdding = errors.New("sonarr: series or episode list unavailable, retry to match its seasons")

// datedSeasons reports whether a season request has a season it can match
// by air date.
func datedSeasons(req Request) bool {
	if len(req.Seasons) == 0 {
		return false
	}
	for _, d := range req.SeasonDetails {
		if _, ok := firstAired(d); ok && slices.Contains(req.Seasons, d.Number) {
			return true
		}
	}
	return false
}

// firstAired is the season's first air date, when it can be matched by air
// date.
func firstAired(d SeasonDetail) (time.Time, bool) {
	if d.Number <= 0 || d.EpisodeCount <= 0 {
		return time.Time{}, false
	}
	first, err := time.Parse(time.DateOnly, d.FirstAirDate)
	return first, err == nil
}

// A Sonarr season is safe to monitor as a unit only when the request
// covers every episode in it. Partial matches use Sonarr episode IDs.
type seasonSelection struct {
	whole   []int
	partial map[int]bool
	// A policy can monitor future additions to a season without selecting
	// every episode. Values are the episodes to restore if its flag turns on.
	future map[int][]episodeResource
}

// Combine all requested seasons before deciding whether any Sonarr season
// is fully covered. Undated episodes count toward its size but cannot be
// picked by date.
func matchSeasons(episodes []episodeResource, req Request) seasonSelection {
	var aired []episodeResource
	total := make(map[int]int)
	for _, e := range episodes {
		total[e.SeasonNumber]++
		if e.SeasonNumber > 0 && e.AirDate != "" {
			aired = append(aired, e)
		}
	}
	slices.SortFunc(aired, func(a, b episodeResource) int {
		return cmp.Or(cmp.Compare(a.AirDate, b.AirDate), cmp.Compare(a.SeasonNumber, b.SeasonNumber),
			cmp.Compare(a.EpisodeNumber, b.EpisodeNumber))
	})

	var out seasonSelection
	matched := make(map[int]map[int]bool)
	for _, number := range req.Seasons {
		i := slices.IndexFunc(req.SeasonDetails, func(d SeasonDetail) bool { return d.Number == number })
		start := -1
		if i >= 0 {
			if first, ok := firstAired(req.SeasonDetails[i]); ok {
				start = premiereIndex(aired, first)
			}
		}
		if start < 0 {
			out.whole = append(out.whole, number)
			continue
		}
		count := min(req.SeasonDetails[i].EpisodeCount, len(aired)-start)
		for _, e := range aired[start : start+count] {
			if matched[e.SeasonNumber] == nil {
				matched[e.SeasonNumber] = make(map[int]bool)
			}
			matched[e.SeasonNumber][e.ID] = true
		}
	}
	out.partial = make(map[int]bool)
	for season, ids := range matched {
		if slices.Contains(out.whole, season) {
			continue // A season matched by number already covers these IDs.
		}
		if len(ids) == total[season] {
			out.whole = append(out.whole, season)
		} else {
			maps.Copy(out.partial, ids)
		}
	}
	slices.Sort(out.whole)
	return out
}

// Prefer an exact date. A time zone can move the premiere by one day,
// but the previous day's finale must not start a new season request.
func premiereIndex(aired []episodeResource, first time.Time) int {
	for _, offset := range []int{0, 1, -1} {
		date := first.AddDate(0, 0, offset).Format(time.DateOnly)
		i, found := slices.BinarySearchFunc(aired, date, func(e episodeResource, date string) int {
			return cmp.Compare(e.AirDate, date)
		})
		if found && (offset >= 0 || aired[i].EpisodeNumber == 1) {
			return i
		}
	}
	return -1
}

// seasonEpisodes reads one season's episodes. Reads go one season at a time:
// the whole episode list of a series with 1,000+ episodes is too large to
// read in one response.
func seasonEpisodes(ctx context.Context, client *httpclient.Client, seriesID, seasonNumber int) ([]episodeResource, error) {
	values := url.Values{}
	values.Set("seriesId", strconv.Itoa(seriesID))
	values.Set("seasonNumber", strconv.Itoa(seasonNumber))
	var episodes []episodeResource
	if err := client.GetJSON(ctx, "/api/v3/episode?"+values.Encode(), &episodes); err != nil {
		return nil, err
	}
	return episodes, nil
}

// regularEpisodes reads the episodes of the series' regular seasons.
func regularEpisodes(ctx context.Context, client *httpclient.Client, seriesID int, seasons []seasonResource) ([]episodeResource, error) {
	var out []episodeResource
	for _, season := range seasons {
		if season.SeasonNumber <= 0 {
			continue
		}
		episodes, err := seasonEpisodes(ctx, client, seriesID, season.SeasonNumber)
		if err != nil {
			return nil, err
		}
		out = append(out, episodes...)
	}
	return out, nil
}

// Sonarr may still be committing the series when the POST times out.
// Retry only the TVDB lookup, leaving time to return the submission result.
func (c *SonarrClient) waitForSeriesID(ctx context.Context, client *httpclient.Client, tvdbID int) (seriesResource, bool) {
	readCtx, cancel := seriesReadContext(ctx)
	defer cancel()
	waitCtx, stop := context.WithTimeout(readCtx, 3500*time.Millisecond)
	defer stop()
	for {
		series, found, err := c.findSeriesByTVDBID(waitCtx, client, tvdbID)
		if found || err != nil && !temporarySonarrError(err) {
			return series, found
		}
		select {
		case <-waitCtx.Done():
			return seriesResource{}, false
		case <-time.After(cmp.Or(c.addPoll, defaultAddPoll)):
		}
	}
}

// waitUntilAdded waits for Sonarr to finish adding a new series and returns
// its seasons. Sonarr lists the episodes before it has finished: matching
// then could see a partly written list, and its post-add handling writes back
// the season flags it read first, undoing monitoring set meanwhile. The
// series carries addOptions until then. It answers ErrStillAdding when the
// wait runs out.
func (c *SonarrClient) waitUntilAdded(ctx context.Context, client *httpclient.Client, seriesID int) ([]seasonResource, error) {
	waitCtx, cancel := context.WithTimeout(ctx, cmp.Or(c.addWait, defaultAddWait))
	defer cancel()
	poll := cmp.Or(c.addPoll, defaultAddPoll)
	for {
		series, err := c.seriesByID(waitCtx, client, seriesID)
		if err == nil && series.ID == seriesID && series.AddOptions == nil {
			return series.Seasons, nil
		}
		if err != nil && waitCtx.Err() == nil && !temporarySonarrError(err) {
			return nil, err
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrStillAdding
		case <-time.After(poll):
		}
	}
}

// Retrying a read is safe even if Sonarr received the first one.
func temporarySonarrError(err error) bool {
	var status *httpclient.StatusError
	if errors.As(err, &status) {
		return status.StatusCode == http.StatusRequestTimeout || status.StatusCode == http.StatusTooManyRequests || status.StatusCode >= 500
	}
	var transport *url.Error
	return errors.As(err, &transport)
}
