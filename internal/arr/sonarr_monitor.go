package arr

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Only whole-series requests use the connection's monitor policy. Applying
// the policy through Sonarr's bulk monitor operation would also turn off
// unrelated episodes the administrator chose to keep.
func seriesPolicy(policy string, seasons []seasonResource, episodes []episodeResource, now time.Time) seasonSelection {
	first, last := 0, 0
	var out seasonSelection
	for _, s := range seasons {
		n := s.SeasonNumber
		if n <= 0 {
			continue
		}
		if first == 0 || n < first {
			first = n
		}
		last = max(last, n)
		if policy == "all" {
			out.whole = append(out.whole, n)
		}
	}
	if first == 0 {
		return out
	}
	switch policy {
	case "firstSeason":
		out.whole = []int{first}
	case "lastSeason":
		out.whole = []int{last}
	case "pilot", "recent", "future":
		since := now
		if policy == "recent" {
			since = since.AddDate(0, 0, -90)
		}
		// A pre-premiere series may have a season but no episode list.
		if len(episodes) == 0 && policy != "pilot" {
			out.whole = []int{last}
		}
		out.partial = map[int]bool{}
		for _, e := range episodes {
			if e.SeasonNumber <= 0 {
				continue
			}
			keep := e.SeasonNumber == first && e.EpisodeNumber == 1
			if policy != "pilot" {
				keep = !e.aired(since)
			}
			if keep {
				out.partial[e.ID] = true
			}
		}
	}
	return out
}

func (c *SonarrClient) reuseSeries(ctx context.Context, client *httpclient.Client, existing seriesResource, req Request, in Instance) (FulfillmentResult, error) {
	if !in.matchesChoices(existing.QualityProfileID, existing.RootFolderPath) {
		return FulfillmentResult{}, ErrChoiceConflict
	}
	policy := StringOption(in.Options, "monitor", DefaultSeriesMonitorPolicy)
	if len(req.Seasons) == 0 && !IsSeriesMonitorPolicy(policy) {
		return FulfillmentResult{}, fmt.Errorf("sonarr: invalid monitor policy %q", policy)
	}
	seasons, err := c.waitUntilAdded(ctx, client, existing.ID)
	if err != nil {
		return FulfillmentResult{}, err
	}
	selection, episodes, err := seriesScope(ctx, client, existing.ID, seasons, req, policy)
	if err != nil {
		if temporarySonarrError(err) && ctx.Err() == nil {
			return FulfillmentResult{}, ErrStillAdding
		}
		return FulfillmentResult{}, err
	}
	if err := c.addSeasons(ctx, client, existing.ID, selection, episodes, in, true, len(req.Seasons) == 0); err != nil {
		return FulfillmentResult{}, err
	}
	result := resultFromSeries(existing)
	result.ExternalStatus = EntryReused
	if searchOnAdd(in) && !c.ensureEpisodeSearch(ctx, client, existing.ID, episodes) {
		result.ExternalStatus = EntrySearchUnconfirmed
	}
	return result, nil
}

// seriesScope returns exactly the episodes a fresh submission should monitor
// and a later read-only recovery must verify. Specials are opt-in.
func seriesScope(ctx context.Context, client *httpclient.Client, id int, seasons []seasonResource, req Request, policy string) (seasonSelection, []episodeResource, error) {
	selection := seasonSelection{whole: req.Seasons}
	var rows []episodeResource
	dated := datedSeasons(req)
	if len(req.Seasons) == 0 {
		selection = seriesPolicy(policy, seasons, nil, time.Now().UTC())
	}
	for _, season := range seasons {
		n := season.SeasonNumber
		if !slices.Contains(req.Seasons, n) && (n <= 0 || !dated && len(req.Seasons) > 0) {
			continue
		}
		if len(req.Seasons) == 0 && (policy == "firstSeason" || policy == "lastSeason") && !slices.Contains(selection.whole, n) {
			continue
		}
		items, err := seasonEpisodes(ctx, client, id, n)
		if err != nil {
			return selection, nil, err
		}
		rows = append(rows, items...)
	}
	if dated {
		selection = matchSeasons(rows, req)
	}
	if len(req.Seasons) == 0 {
		selection = seriesPolicy(policy, seasons, rows, time.Now().UTC())
	}
	selected := slices.DeleteFunc(rows, func(e episodeResource) bool {
		return !selection.partial[e.ID] && !slices.Contains(selection.whole, e.SeasonNumber)
	})
	return selection, selected, nil
}
