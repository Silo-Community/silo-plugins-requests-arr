package arr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Only whole-series requests use the connection's monitor policy. Applying
// the policy through Sonarr's bulk monitor operation would also turn off
// unrelated episodes the administrator chose to keep.
func seriesPolicy(policy, status string, seasons []seasonResource, episodes []episodeResource, now time.Time) seasonSelection {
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
		out.future = make(map[int][]episodeResource)
		if policy == "future" && (status == "continuing" || status == "upcoming") {
			out.future[last] = nil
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
				if policy != "pilot" {
					out.future[e.SeasonNumber] = nil
				}
			}
		}
		for _, e := range episodes {
			if _, ok := out.future[e.SeasonNumber]; ok && !e.Monitored && !out.partial[e.ID] {
				out.future[e.SeasonNumber] = append(out.future[e.SeasonNumber], e)
			}
		}
	}
	return out
}

// Preserve the accepted reference if a later setup step fails after a PUT.
var errSeriesUpdated = errors.New("sonarr: series monitoring changed")

func (c *SonarrClient) reuseSeries(ctx context.Context, client *httpclient.Client, existing seriesResource, req Request, in Instance) (FulfillmentResult, error) {
	if !in.matchesChoices(existing.QualityProfileID, existing.RootFolderPath) {
		return FulfillmentResult{}, ErrChoiceConflict
	}
	policy := StringOption(in.Options, "monitor", DefaultSeriesMonitorPolicy)
	if len(req.Seasons) == 0 && !IsSeriesMonitorPolicy(policy) {
		return FulfillmentResult{}, fmt.Errorf("sonarr: invalid monitor policy %q", policy)
	}
	readCtx, cancel := seriesReadContext(ctx)
	defer cancel()
	seasons, err := c.waitUntilAdded(readCtx, client, existing.ID)
	if readCtx.Err() != nil && ctx.Err() == nil {
		return FulfillmentResult{}, ErrStillAdding
	}
	if err != nil {
		return FulfillmentResult{}, err
	}
	selection, episodes, err := seriesScope(readCtx, client, existing.ID, seasons, req, policy, existing.Status)
	if err != nil {
		if (readCtx.Err() != nil || TemporaryServiceError(err)) && ctx.Err() == nil {
			return FulfillmentResult{}, ErrStillAdding
		}
		return FulfillmentResult{}, err
	}
	if err := c.addSeasons(ctx, client, existing, selection, episodes, in, true, len(req.Seasons) == 0); err != nil {
		if errors.Is(err, errSeriesUpdated) {
			return resultFromSeries(existing), err
		}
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
func seriesScope(ctx context.Context, client *httpclient.Client, id int, seasons []seasonResource, req Request, policy, status string) (seasonSelection, []episodeResource, error) {
	selection := seasonSelection{whole: req.Seasons}
	var rows []episodeResource
	dated := datedSeasons(req)
	if len(req.Seasons) == 0 {
		selection = seriesPolicy(policy, status, seasons, nil, time.Now().UTC())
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
		selection = seriesPolicy(policy, status, seasons, rows, time.Now().UTC())
	}
	selected := slices.DeleteFunc(rows, func(e episodeResource) bool {
		return !selection.partial[e.ID] && !slices.Contains(selection.whole, e.SeasonNumber)
	})
	return selection, selected, nil
}

// ErrMonitoringRestore means Sonarr may have turned on episodes outside the
// requested scope. Do not start a search or automatically accept the series.
var ErrMonitoringRestore = errors.New("sonarr: check episode monitoring before retrying")

// PUT /series enables every episode of each season whose flag turns on.
// Restore only previously unmonitored episodes outside the requested policy.
// A missing reply requires checking which seasons actually changed first.
func updateSeriesFlags(ctx context.Context, client *httpclient.Client, path string, raw map[string]any, restore []episodeResource) error {
	if len(restore) == 0 {
		return client.DoJSON(ctx, http.MethodPut, path, raw, nil)
	}
	writeCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithDeadline(ctx, deadline.Add(-5*time.Second))
		defer cancel()
		if writeCtx.Err() != nil {
			return ErrStillAdding
		}
	}
	err := client.DoJSON(writeCtx, http.MethodPut, path, raw, nil)
	if err != nil {
		var observed seriesStatusResource
		if e := client.GetJSON(ctx, path, &observed); e != nil {
			return ErrMonitoringRestore
		}
		var enabled []int
		for _, s := range observed.Seasons {
			if s.Monitored {
				enabled = append(enabled, s.SeasonNumber)
			}
		}
		restore = slices.DeleteFunc(restore, func(e episodeResource) bool { return !slices.Contains(enabled, e.SeasonNumber) })
	}
	if len(restore) > 0 {
		var ids []int
		for _, e := range restore {
			ids = append(ids, e.ID)
		}
		body := map[string]any{"episodeIds": ids, "monitored": false}
		if e := client.DoJSON(ctx, http.MethodPut, "/api/v3/episode/monitor", body, nil); e != nil {
			if err == nil {
				return fmt.Errorf("%w: %w", errSeriesUpdated, ErrMonitoringRestore)
			}
			return ErrMonitoringRestore
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errSeriesUpdated, err)
		}
	}
	return err
}
