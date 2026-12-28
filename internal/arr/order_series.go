package arr

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// seriesEntry is what an order reads of a series in Sonarr.
type seriesEntry struct {
	ID               int           `json:"id"`
	TVDBID           int           `json:"tvdbId"`
	Status           string        `json:"status"`
	QualityProfileID int           `json:"qualityProfileId"`
	Monitored        bool          `json:"monitored"`
	MonitorNewItems  string        `json:"monitorNewItems"`
	Seasons          []seasonEntry `json:"seasons"`
	// AddOptions is there until Sonarr has finished adding the series.
	AddOptions *struct{} `json:"addOptions"`
}

type seasonEntry struct {
	SeasonNumber int  `json:"seasonNumber"`
	Monitored    bool `json:"monitored"`
	Statistics   *struct {
		EpisodeCount     int        `json:"episodeCount"`
		EpisodeFileCount int        `json:"episodeFileCount"`
		NextAiring       *time.Time `json:"nextAiring"`
	} `json:"statistics"`
}

func (s seriesEntry) season(number int) (seasonEntry, bool) {
	i := slices.IndexFunc(s.Seasons, func(v seasonEntry) bool { return v.SeasonNumber == number })
	if i < 0 {
		return seasonEntry{}, false
	}
	return s.Seasons[i], true
}

func (c *OrderClient) planSeries(ctx context.Context, o Order, note *OrderNote) (Report, *Write, error) {
	pending := Report{Units: map[int]Unit{}}
	for _, key := range unitKeys(o) {
		pending.Units[key] = Unit{State: Pending}
	}
	if o.TVDBID > 0 {
		note.TVDBID = o.TVDBID
	}
	if note.TVDBID == 0 {
		found, err := c.lookupSeries(ctx, "tmdb:"+strconv.Itoa(o.TMDBID), func(s lookedUpSeries) bool { return s.TMDBID == o.TMDBID })
		if err != nil {
			return pending, nil, err
		}
		note.TVDBID = found.TVDBID
	}
	entries, err := get[[]seriesEntry](ctx, c, "/api/v3/series?tvdbId="+strconv.Itoa(note.TVDBID))
	if err != nil {
		return Report{}, nil, err
	}
	i := slices.IndexFunc(entries, func(s seriesEntry) bool { return s.ID > 0 && s.TVDBID == note.TVDBID })
	if i < 0 {
		if note.EntryID != 0 {
			return Report{Gone: true}, nil, nil
		}
		write, err := c.addSeries(ctx, o, note)
		return pending, write, err
	}
	series := entries[i]
	note.EntryID = series.ID
	// Sonarr writes back the monitoring it started with when it finishes
	// adding, and lists the episodes before that.
	if series.AddOptions != nil {
		return pending, nil, nil
	}
	if len(o.Seasons) == 0 {
		return c.planWholeSeries(ctx, o, note, series)
	}
	return c.planSeasons(ctx, o, note, series)
}

func unitKeys(o Order) []int {
	if len(o.Seasons) == 0 {
		return []int{WholeTitle}
	}
	return o.Seasons
}

type lookedUpSeries struct {
	seriesResource
	lookedUpTitle
}

func (c *OrderClient) lookupSeries(ctx context.Context, term string, matches func(lookedUpSeries) bool) (lookedUpSeries, error) {
	found, err := get[[]lookedUpSeries](ctx, c, "/api/v3/series/lookup?term="+url.QueryEscape(term))
	if err != nil {
		return lookedUpSeries{}, err
	}
	i := slices.IndexFunc(found, func(s lookedUpSeries) bool { return s.TVDBID > 0 && matches(s) })
	if i < 0 {
		return lookedUpSeries{}, &BlockedError{Reason: "This series could not be found. An administrator needs to check it.", Detail: "Sonarr does not know this series."}
	}
	return found[i], nil
}

// addSeries prepares the add of a series Sonarr does not have.
func (c *OrderClient) addSeries(ctx context.Context, o Order, note *OrderNote) (*Write, error) {
	found, err := c.lookupSeries(ctx, "tvdb:"+strconv.Itoa(note.TVDBID), func(s lookedUpSeries) bool { return s.TVDBID == note.TVDBID })
	if err != nil {
		return nil, err
	}
	in := c.instanceFor(found.anime(o.Anime))
	if err := c.checkSettings(in); err != nil {
		return nil, err
	}
	if err := c.checkProfile(ctx, in.QualityProfileID, o.UHD, false); err != nil {
		return nil, err
	}
	// Seasons with an air date are found once Sonarr lists the episodes, under
	// whatever number it has for them.
	dated := slices.ContainsFunc(o.SeasonDetails, func(d SeasonDetail) bool {
		_, ok := d.premiere()
		return ok && d.Number > 0 && slices.Contains(o.Seasons, d.Number)
	})
	if len(o.Seasons) > 0 && !dated && !slices.ContainsFunc(found.Seasons, func(s seasonResource) bool { return slices.Contains(o.Seasons, s.SeasonNumber) }) {
		return nil, &BlockedError{Reason: "None of the requested seasons are listed yet. Silo checks again about once an hour.", Detail: "Sonarr does not list any of the requested seasons yet."}
	}
	payload := found.seriesResource
	payload.ID = 0
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	payload.RootFolderPath = in.RootFolder
	payload.QualityProfileID = in.QualityProfileID
	payload.SeasonFolder = in.SeasonFolder
	payload.Monitored = true
	payload.SeriesType = in.SeriesType
	payload.Tags = in.Tags
	payload.Language, err = metadataLanguage(readCtx, c.client, in.MetadataLanguage)
	if err != nil {
		return nil, c.unavailable(err)
	}
	if len(o.Seasons) == 0 {
		payload.Seasons = nil
		payload.MonitorNewItems = ""
		payload.AddOptions = addSeriesOptions{Monitor: in.Monitor, SearchForMissingEpisodes: in.SearchOnAdd}
	} else {
		// With season metadata, wait for Sonarr to list episodes before
		// monitoring any. Otherwise the season numbers already match.
		payload.MonitorNewItems = "none"
		payload.AddOptions = addSeriesOptions{SearchForMissingEpisodes: !o.placesLater() && in.SearchOnAdd}
		for i, season := range payload.Seasons {
			payload.Seasons[i].Monitored = !o.placesLater() && slices.Contains(o.Seasons, season.SeasonNumber)
		}
	}
	return &Write{Name: WriteAdd, do: func(ctx context.Context) error {
		return c.client.PostJSON(ctx, "/api/v3/series", payload, nil)
	}}, nil
}

// episodeReader reads each Sonarr season at most once per Plan. The whole
// episode list of a long series is too large for one answer.
type episodeReader struct {
	c      *OrderClient
	series int
	read   map[int][]episodeResource
}

func (r *episodeReader) season(ctx context.Context, number int) ([]episodeResource, error) {
	if episodes, ok := r.read[number]; ok {
		return episodes, nil
	}
	episodes, err := get[[]episodeResource](ctx, r.c, fmt.Sprintf("/api/v3/episode?seriesId=%d&seasonNumber=%d", r.series, number))
	if err != nil {
		return nil, err
	}
	r.read[number] = episodes
	return episodes, nil
}

// planSeasons follows a request that names seasons. Only those are monitored
// and searched; the rest of the series stays as it is.
func (c *OrderClient) planSeasons(ctx context.Context, o Order, note *OrderNote, series seriesEntry) (Report, *Write, error) {
	reader := &episodeReader{c: c, series: series.ID, read: map[int][]episodeResource{}}
	if err := c.locateSeasons(ctx, o, note, series, reader); err != nil {
		return Report{}, nil, err
	}
	queue, err := get[[]QueueResource](ctx, c, "/api/v3/queue/details?seriesId="+strconv.Itoa(series.ID))
	if err != nil {
		return Report{}, nil, err
	}

	report := Report{Units: map[int]Unit{}}
	var place, search []int
	units := map[int][]episodeResource{}
	for _, number := range o.Seasons {
		season := note.Seasons[number]
		if season == nil {
			report.Units[number] = Unit{State: Unlisted}
			continue
		}
		for _, in := range season.In {
			episodes, err := reader.season(ctx, in)
			if err != nil {
				return Report{}, nil, err
			}
			for _, e := range episodes {
				if season.Episodes == nil || slices.Contains(season.Episodes, e.ID) {
					units[number] = append(units[number], e)
				}
			}
		}
		if note.Sent == WriteAdd && !o.placesLater() && c.WantsSearch() {
			season.Searched = true // the add searches the seasons it monitors
		}
		off, err := season.switchedOff(ctx, series, reader, units[number])
		if err != nil {
			return Report{}, nil, err
		}
		if off && !season.PutBack {
			// Another write of the series can have undone this one: Sonarr takes
			// all season switches at once, and another server may have read them
			// before this season was turned on. Off again, a person did it.
			season.Placed, season.PutBack, off = false, true, false
		}
		if !season.Placed {
			place = append(place, number)
		} else if !season.Searched {
			search = append(search, number)
		}
		report.Units[number] = c.episodeState(ctx, note, series, units[number], season, queue, off)
	}
	if note.Sent != WriteSearch {
		note.Sent = ""
	}

	write, err := c.placeSeasons(ctx, o, note, series, reader, units, place)
	if write != nil || err != nil {
		return report, write, err
	}
	for _, number := range place {
		note.Seasons[number].Placed = true
		if !note.Seasons[number].Searched {
			search = append(search, number)
		}
	}
	var missing []episodeResource
	for _, number := range search {
		missing = append(missing, units[number]...)
	}
	write, err = c.searchEpisodes(ctx, o, note, series, reader, missing, queue, func(n *OrderNote) {
		for _, number := range search {
			n.Seasons[number].Searched = true
		}
	})
	return report, write, err
}

// locateSeasons finds the requested seasons that are not placed yet, or were
// not fully listed, among Sonarr's.
func (c *OrderClient) locateSeasons(ctx context.Context, o Order, note *OrderNote, series seriesEntry, reader *episodeReader) error {
	if note.Seasons == nil {
		note.Seasons = map[int]*SeasonNote{}
	}
	var open []int
	for _, number := range o.Seasons {
		if season := note.Seasons[number]; season == nil || season.Short || !season.Placed {
			open = append(open, number)
		}
	}
	if len(open) == 0 {
		return nil
	}
	finder, err := c.newSeasonFinder(ctx, o, series, reader)
	if err != nil {
		return err
	}
	for _, number := range open {
		before, located := note.Seasons[number], finder.locate(number)
		switch {
		case located == nil:
			if before != nil && !before.Placed && !before.PutBack {
				delete(note.Seasons, number) // nothing was changed for it yet
			}
			continue
		case before != nil:
			// More episodes appeared: place them, and search what is new.
			same := slices.Equal(before.In, located.In) && slices.Equal(before.Episodes, located.Episodes)
			located.Placed, located.Searched = before.Placed && same, before.Searched && same
			located.PutBack, located.HadFiles = before.PutBack, before.HadFiles
		}
		note.Seasons[number] = located
	}
	return nil
}

// switchedOff reports whether a placed season is no longer monitored as a
// whole. An administrator can give up on single episodes, and Sonarr can stop
// monitoring those whose files were deleted. Neither counts.
func (s *SeasonNote) switchedOff(ctx context.Context, series seriesEntry, reader *episodeReader, episodes []episodeResource) (bool, error) {
	files := slices.ContainsFunc(episodes, func(e episodeResource) bool { return e.HasFile })
	deleted := s.HadFiles && !files
	s.HadFiles = s.HadFiles || files
	if !s.Placed || deleted {
		return false, nil
	}
	if !series.Monitored {
		return true, nil
	}
	for _, in := range s.In {
		all, err := reader.season(ctx, in)
		if err != nil {
			return false, err
		}
		own, monitored := 0, false
		for _, e := range episodes {
			if e.SeasonNumber == in {
				own++
				monitored = monitored || e.Monitored
			}
		}
		if own == len(all) {
			season, ok := series.season(in)
			monitored = !ok || season.Monitored
		}
		if !monitored {
			return true, nil
		}
	}
	return false, nil
}

// placeSeasons names the write that monitors the seasons to place, or nil when
// Sonarr monitors them.
func (c *OrderClient) placeSeasons(ctx context.Context, o Order, note *OrderNote, series seriesEntry, reader *episodeReader, units map[int][]episodeResource, place []int) (*Write, error) {
	wanted := map[int]bool{}
	for _, number := range place {
		for _, e := range units[number] {
			wanted[e.ID] = true
		}
	}
	// A season flag covers every episode, so it is set only when all of the
	// season's episodes were asked for.
	var flags []int
	for _, number := range place {
		for _, in := range note.Seasons[number].In {
			episodes, err := reader.season(ctx, in)
			if err != nil {
				return nil, err
			}
			whole := !slices.ContainsFunc(episodes, func(e episodeResource) bool { return !wanted[e.ID] })
			if season, ok := series.season(in); ok && whole && !season.Monitored && !slices.Contains(flags, in) {
				flags = append(flags, in)
			}
		}
	}
	var episodes []int
	for _, number := range place {
		for _, e := range units[number] {
			if !e.Monitored && !slices.Contains(episodes, e.ID) {
				episodes = append(episodes, e.ID)
			}
		}
	}
	return c.monitorSeries(ctx, o, series, flags, episodes, len(place) > 0 && !series.Monitored, false)
}

// seriesWrites lets one change of a series run at a time. Two requests for
// seasons of one series are worked on side by side.
var seriesWrites keyLock

// monitorSeries names the next write that turns on what is off: first the
// series and its season flags, then single episodes. Turning a season's flag
// on makes Sonarr monitor all of its episodes, so those are read again.
func (c *OrderClient) monitorSeries(ctx context.Context, o Order, series seriesEntry, flags, episodes []int, seriesOff, newSeasons bool) (*Write, error) {
	if len(flags) == 0 && len(episodes) == 0 && !seriesOff && !newSeasons {
		return nil, nil
	}
	if err := c.checkProfile(ctx, series.QualityProfileID, o.UHD, true); err != nil {
		return nil, err
	}
	notSearched := func(n *OrderNote) {
		// What was off has not been searched, whoever added it.
		n.Searched = false
		for _, season := range n.Seasons {
			if !season.Placed {
				season.Searched = false
			}
		}
	}
	path := "/api/v3/series/" + strconv.Itoa(series.ID)
	alone := func(do func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			unlock, err := seriesWrites.lock(ctx, strings.TrimRight(c.in.URL, "/")+path)
			if err != nil {
				return err
			}
			defer unlock()
			return do(ctx)
		}
	}
	if len(flags) == 0 && !seriesOff && !newSeasons {
		return &Write{Name: WriteMonitor, finish: notSearched, do: alone(func(ctx context.Context) error {
			return c.client.DoJSON(ctx, http.MethodPut, "/api/v3/episode/monitor", map[string]any{"episodeIds": episodes, "monitored": true}, nil)
		})}, nil
	}
	return &Write{Name: WriteMonitor, finish: notSearched, do: alone(func(ctx context.Context) error {
		// Sonarr replaces the whole series, so send back what it has now.
		var raw map[string]any
		if err := c.client.GetJSON(ctx, path, &raw); err != nil {
			return err
		}
		if id, _ := raw["tvdbId"].(float64); int(id) != series.TVDBID {
			return fmt.Errorf("sonarr: series %d is not the one that was ordered", series.ID)
		}
		raw["monitored"] = true
		if newSeasons {
			raw["monitorNewItems"] = "all"
		}
		seasons, _ := raw["seasons"].([]any)
		for _, entry := range seasons {
			season, ok := entry.(map[string]any)
			if number, isNumber := season["seasonNumber"].(float64); ok && isNumber && slices.Contains(flags, int(number)) {
				season["monitored"] = true
			}
		}
		return c.client.DoJSON(ctx, http.MethodPut, path, raw, nil)
	})}, nil
}

// searchEpisodes names the search for the aired episodes among candidates that
// miss a file and are not on their way already. done runs once nothing is left
// to search for.
func (c *OrderClient) searchEpisodes(ctx context.Context, o Order, note *OrderNote, series seriesEntry, reader *episodeReader, candidates []episodeResource, queue []QueueResource, done func(*OrderNote)) (*Write, error) {
	if !c.WantsSearch() {
		note.Sent = ""
		return nil, nil
	}
	missing := slices.DeleteFunc(slices.Clone(candidates), func(e episodeResource) bool { return e.HasFile || !e.aired(c.now()) })
	if len(missing) > 0 {
		commands, err := c.recentCommands(ctx, note)
		if err != nil {
			return nil, err
		}
		missing = slices.DeleteFunc(missing, func(e episodeResource) bool {
			return slices.ContainsFunc(queue, func(q QueueResource) bool {
				return !q.failed() &&
					(q.EpisodeID == e.ID || q.EpisodeID == 0 && q.SeasonNumber != nil && *q.SeasonNumber == e.SeasonNumber)
			}) || slices.ContainsFunc(commands, func(cmd serviceCommand) bool { return cmd.searches(series.ID, e) })
		})
	}
	if len(missing) == 0 {
		if note.Sent == WriteSearch {
			note.SearchedAt = c.now()
		}
		note.Sent = ""
		done(note)
		return nil, nil
	}
	if err := c.checkProfile(ctx, series.QualityProfileID, o.UHD, true); err != nil {
		return nil, err
	}

	// Sonarr turns season packs down in an episode search, so a season that
	// is wanted as a whole is searched as one.
	var commands []map[string]any
	var single []int
	bySeason := map[int][]episodeResource{}
	for _, e := range missing {
		bySeason[e.SeasonNumber] = append(bySeason[e.SeasonNumber], e)
	}
	for _, number := range slices.Sorted(maps.Keys(bySeason)) {
		episodes, err := reader.season(ctx, number)
		if err != nil {
			return nil, err
		}
		whole := !slices.ContainsFunc(episodes, func(e episodeResource) bool {
			return !slices.ContainsFunc(candidates, func(v episodeResource) bool { return v.ID == e.ID })
		})
		if whole {
			commands = append(commands, map[string]any{"name": "SeasonSearch", "seriesId": series.ID, "seasonNumber": number})
			continue
		}
		for _, e := range bySeason[number] {
			single = append(single, e.ID)
		}
	}
	if len(single) > 0 {
		commands = append(commands, map[string]any{"name": "EpisodeSearch", "episodeIds": single})
	}
	return &Write{
		Name: WriteSearch,
		do: func(ctx context.Context) error {
			for _, command := range commands {
				if err := c.client.PostJSON(ctx, "/api/v3/command", command, nil); err != nil {
					return err
				}
			}
			return nil
		},
		finish: func(n *OrderNote) {
			n.SearchedAt = c.now()
			done(n)
		},
	}, nil
}

// searches reports whether the command looks for the episode.
func (cmd serviceCommand) searches(seriesID int, e episodeResource) bool {
	switch strings.ToLower(cmd.Name) {
	case "episodesearch":
		return slices.Contains(cmd.Body.EpisodeIDs, e.ID)
	case "seasonsearch":
		return cmd.Body.SeriesID == seriesID && cmd.Body.SeasonNumber != nil && *cmd.Body.SeasonNumber == e.SeasonNumber
	case "seriessearch":
		return cmd.Body.SeriesID == seriesID
	case "missingepisodesearch":
		return cmd.Body.SeriesID == seriesID || cmd.Body.SeriesID == 0
	}
	return false
}

// episodeState sums up a requested season. Like Sonarr, it leaves out missing
// episodes that are not monitored, so an administrator can give up on one. off
// is whether the whole season was turned off.
func (c *OrderClient) episodeState(ctx context.Context, note *OrderNote, series seriesEntry, episodes []episodeResource, season *SeasonNote, queue []QueueResource, off bool) Unit {
	var unit Unit
	released, wanted := 0, false
	for _, e := range episodes {
		aired := e.aired(c.now())
		switch {
		case e.HasFile:
			released++
			unit.Aired++
			unit.Files++
		case aired:
			released++
			if e.Monitored || !season.Placed {
				unit.Aired++
				wanted = true
			}
		case !e.AirDateUTC.IsZero() && (unit.Next.IsZero() || e.AirDateUTC.Before(unit.Next)):
			unit.Next = e.AirDateUTC
		}
	}
	if unit.Files > 0 && !wanted {
		unit.State = OnDisk
		if season.Short {
			unit.State = Unlisted
		}
		return unit
	}
	own := slices.DeleteFunc(slices.Clone(queue), func(q QueueResource) bool {
		if q.EpisodeID > 0 {
			return !slices.ContainsFunc(episodes, func(e episodeResource) bool { return e.ID == q.EpisodeID })
		}
		return q.SeasonNumber == nil || season.Episodes != nil || !slices.Contains(season.In, *q.SeasonNumber)
	})
	if state, ok := c.queueState(ctx, note, own); ok {
		unit.State, unit.Progress = state.State, state.Progress
		return unit
	}
	switch {
	case off:
		unit.State = Unmonitored
	case released == 0:
		unit.State = Unreleased
	case season.Placed && (!series.Monitored || !wanted):
		unit.State = Unmonitored
	default:
		unit.State = Wanted
	}
	return unit
}

// planWholeSeries follows a request for a whole series, under the settings'
// choice of what to monitor.
func (c *OrderClient) planWholeSeries(ctx context.Context, o Order, note *OrderNote, series seriesEntry) (Report, *Write, error) {
	if note.Sent == WriteAdd && series.Monitored {
		// Sonarr has applied the choice and searched, as the add asked.
		note.Placed, note.Searched, note.SearchedAt = true, c.WantsSearch(), c.now()
	}
	if note.Sent != WriteSearch {
		note.Sent = ""
	}
	queue, err := get[[]QueueResource](ctx, c, "/api/v3/queue/details?seriesId="+strconv.Itoa(series.ID))
	if err != nil {
		return Report{}, nil, err
	}
	report := Report{Units: map[int]Unit{WholeTitle: c.seriesState(ctx, note, series, queue)}}
	if note.Placed && (note.Searched || !c.WantsSearch()) {
		return report, nil, nil
	}

	// The series was there before. Extend what it monitors.
	reader := &episodeReader{c: c, series: series.ID, read: map[int][]episodeResource{}}
	policy := c.in.Monitor
	wanted, err := policyEpisodes(ctx, policy, series, reader, c.now())
	if err != nil {
		return Report{}, nil, err
	}
	if !note.Placed {
		var flags, episodes []int
		for _, e := range wanted {
			if !e.Monitored {
				episodes = append(episodes, e.ID)
			}
			if season, ok := series.season(e.SeasonNumber); ok && !season.Monitored && !slices.Contains(flags, e.SeasonNumber) {
				if all := reader.read[e.SeasonNumber]; !slices.ContainsFunc(all, func(v episodeResource) bool {
					return !slices.ContainsFunc(wanted, func(w episodeResource) bool { return w.ID == v.ID })
				}) {
					flags = append(flags, e.SeasonNumber)
				}
			}
		}
		newSeasons := (policy == "all" || policy == "future") && series.MonitorNewItems == "none"
		write, err := c.monitorSeries(ctx, o, series, flags, episodes, !series.Monitored, newSeasons)
		if write != nil || err != nil {
			return report, write, err
		}
		note.Placed = true
	}
	write, err := c.searchEpisodes(ctx, o, note, series, reader, wanted, queue, func(n *OrderNote) { n.Searched = true })
	return report, write, err
}

// policyEpisodes returns the regular episodes a monitoring choice covers, as
// Sonarr applies it to a new series.
func policyEpisodes(ctx context.Context, policy string, series seriesEntry, reader *episodeReader, now time.Time) ([]episodeResource, error) {
	first, last := 0, 0
	for _, season := range series.Seasons {
		if n := season.SeasonNumber; n > 0 {
			if first == 0 || n < first {
				first = n
			}
			last = max(last, n)
		}
	}
	var out []episodeResource
	for _, season := range series.Seasons {
		n := season.SeasonNumber
		if n <= 0 || (policy == "firstSeason" || policy == "pilot") && n != first || policy == "lastSeason" && n != last {
			continue
		}
		episodes, err := reader.season(ctx, n)
		if err != nil {
			return nil, err
		}
		for _, e := range episodes {
			switch policy {
			case "pilot":
				if e.EpisodeNumber != 1 {
					continue
				}
			case "future":
				if e.aired(now) {
					continue
				}
			case "recent":
				if e.aired(now.AddDate(0, 0, -90)) {
					continue
				}
			}
			out = append(out, e)
		}
	}
	return out, nil
}

// seriesState sums up a whole series from Sonarr's own counts.
func (c *OrderClient) seriesState(ctx context.Context, note *OrderNote, series seriesEntry, queue []QueueResource) Unit {
	var unit Unit
	for _, season := range series.Seasons {
		stats := season.Statistics
		if season.SeasonNumber <= 0 || stats == nil {
			continue
		}
		unit.Aired += stats.EpisodeCount
		unit.Files += stats.EpisodeFileCount
		if next := stats.NextAiring; next != nil && (unit.Next.IsZero() || next.Before(unit.Next)) {
			unit.Next = *next
		}
	}
	if note.Placed && unit.Files > 0 && unit.Files >= unit.Aired {
		unit.State = OnDisk
		return unit
	}
	own := slices.DeleteFunc(slices.Clone(queue), func(q QueueResource) bool { return q.SeasonNumber != nil && *q.SeasonNumber == 0 })
	if state, ok := c.queueState(ctx, note, own); ok {
		unit.State, unit.Progress = state.State, state.Progress
		return unit
	}
	switch {
	case note.Placed && !series.Monitored:
		unit.State = Unmonitored
	case note.Placed && unit.Aired == 0:
		unit.State = Unreleased
	default:
		unit.State = Wanted
	}
	return unit
}
