package arr

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// Only the episodes selected by the monitoring policy or explicit request
// reach this point. A broad SeasonSearch could also fetch other episodes.
func (c *SonarrClient) ensureEpisodeSearch(ctx context.Context, client *httpclient.Client, seriesID int, episodes []episodeResource) bool {
	now := time.Now().UTC()
	var missing []episodeResource
	for _, e := range episodes {
		if !e.HasFile && e.aired(now) {
			if e.ID <= 0 {
				return false
			}
			missing = append(missing, e)
		}
	}
	if len(missing) == 0 {
		return true
	}
	ctx, cancel := searchContext(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return false
	}
	queue, err := c.queueDetails(ctx, client, seriesID)
	if err != nil || queue == nil {
		return false
	}
	busy := make(map[int]bool)
	seasons := make(map[int]bool)
	for _, q := range queue {
		if q.SeriesID > 0 && q.SeriesID != seriesID {
			continue
		}
		switch {
		case q.EpisodeID > 0:
			busy[q.EpisodeID] = true
		case q.SeasonNumber != nil:
			seasons[*q.SeasonNumber] = true
		default:
			// A pack with no episode or season might cover the entire series.
			return true
		}
	}
	if !slices.ContainsFunc(missing, func(e episodeResource) bool { return !busy[e.ID] && !seasons[e.SeasonNumber] }) {
		return true
	}
	// Commands cover searches that have started but have not yet produced
	// a queue record. Other series may be searching at the same time.
	var commands []sonarrCommand
	if err := client.GetJSON(ctx, "/api/v3/command", &commands); err != nil || commands == nil {
		return false
	}
	all, known := markSearching(commands, seriesID, busy, seasons)
	if all || !known {
		return known
	}
	var ids []int
	for _, e := range missing {
		if !busy[e.ID] && !seasons[e.SeasonNumber] {
			ids = append(ids, e.ID)
			busy[e.ID] = true
		}
	}
	if len(ids) == 0 {
		return true
	}
	cmd := map[string]any{"name": "EpisodeSearch", "episodeIds": ids}
	return client.PostJSON(ctx, "/api/v3/command", cmd, nil) == nil
}

type sonarrCommand struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Body   struct {
		SeriesID     int   `json:"seriesId"`
		SeasonNumber *int  `json:"seasonNumber"`
		EpisodeIDs   []int `json:"episodeIds"`
	} `json:"body"`
}

// markSearching reports whether all work is covered and whether each search has a usable scope.
// A search for the full series occupies every regular season.
func markSearching(commands []sonarrCommand, seriesID int, busy, seasons map[int]bool) (all, known bool) {
	for _, cmd := range commands {
		if !strings.EqualFold(cmd.Status, "queued") && !strings.EqualFold(cmd.Status, "started") {
			continue
		}
		b := cmd.Body
		if b.SeriesID > 0 && b.SeriesID != seriesID {
			continue
		}
		switch strings.ToLower(cmd.Name) {
		case "episodesearch":
			if len(b.EpisodeIDs) == 0 {
				return false, false
			}
			for _, id := range b.EpisodeIDs {
				if id <= 0 {
					return false, false
				}
				busy[id] = true
			}
		case "seasonsearch":
			if b.SeriesID <= 0 || b.SeasonNumber == nil {
				return false, false
			}
			seasons[*b.SeasonNumber] = true
		case "seriessearch":
			return true, b.SeriesID == seriesID
		case "missingepisodesearch":
			return true, true
		}
	}
	return false, true
}
