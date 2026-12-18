package arr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// SeriesMonitorPolicies are the Sonarr v4 addOptions.monitor values a
// connection may choose. The policy decides which episodes a new series
// monitors, and so how many episodes search_on_add asks the indexers for:
// "all" searches every aired episode of the series.
var SeriesMonitorPolicies = []string{"all", "future", "recent", "lastSeason", "firstSeason", "pilot"}

// DefaultSeriesMonitorPolicy applies when a connection has no monitor setting.
// It must match the manifest's default_value so the admin form shows the
// policy that is actually sent.
const DefaultSeriesMonitorPolicy = "all"

func monitorsNewSeasons(policy string) bool {
	return policy == "all" || policy == "recent" || policy == "future"
}

// IsSeriesMonitorPolicy reports whether policy is one of SeriesMonitorPolicies.
func IsSeriesMonitorPolicy(policy string) bool {
	return slices.Contains(SeriesMonitorPolicies, policy)
}

type SonarrClient struct {
	httpClient *http.Client
	// addPoll and addWait pace the wait for Sonarr to finish adding a series
	// (see waitUntilAdded); zero means the defaults.
	addPoll time.Duration
	addWait time.Duration
}

type seriesResource struct {
	Status           string           `json:"status,omitempty"`
	ID               int              `json:"id,omitempty"`
	Title            string           `json:"title,omitempty"`
	TVDBID           int              `json:"tvdbId,omitempty"`
	TMDBID           int              `json:"tmdbId,omitempty"`
	TitleSlug        string           `json:"titleSlug,omitempty"`
	QualityProfileID int              `json:"qualityProfileId,omitempty"`
	RootFolderPath   string           `json:"rootFolderPath,omitempty"`
	SeasonFolder     bool             `json:"seasonFolder"`
	Monitored        bool             `json:"monitored"`
	SeriesType       string           `json:"seriesType,omitempty"`
	Tags             []int            `json:"tags,omitempty"`
	Seasons          []seasonResource `json:"seasons,omitempty"`
	MonitorNewItems  string           `json:"monitorNewItems,omitempty"`
	// Language is the series' metadata language. Sonarr v4 has none and
	// ignores it.
	Language   *languageRef      `json:"language,omitempty"`
	AddOptions *addSeriesOptions `json:"addOptions,omitempty"`
}

// languageRef names a Sonarr language. Sonarr matches languages by id alone.
type languageRef struct {
	ID int `json:"id"`
}

// seasonResource is one entry of a Sonarr series' seasons list.
type seasonResource struct {
	SeasonNumber int  `json:"seasonNumber"`
	Monitored    bool `json:"monitored"`
	// Statistics is read-only; it is nil in what the plugin sends.
	Statistics *seriesStatisticsSubset `json:"statistics,omitempty"`
}

type addSeriesOptions struct {
	Monitor                      string `json:"monitor,omitempty"`
	SearchForMissingEpisodes     bool   `json:"searchForMissingEpisodes"`
	SearchForCutoffUnmetEpisodes bool   `json:"searchForCutoffUnmetEpisodes,omitempty"`
}

// seriesStatusResource is the subset of Sonarr's SeriesResource needed to decide
// whether a series is fulfilled. Kept separate from seriesResource so the add
// payload does not grow read-only fields.
type seriesStatusResource struct {
	ID         int                    `json:"id,omitempty"`
	Statistics seriesStatisticsSubset `json:"statistics"`
	Seasons    []seasonResource       `json:"seasons"`
	// AddOptions is set until Sonarr has finished adding the series (its
	// refresh, disk scan and post-add handling).
	AddOptions *struct{} `json:"addOptions"`
}

type seriesStatisticsSubset struct {
	// EpisodeCount counts only episodes that have aired and are monitored (or
	// have a file), so it does not grow with an ongoing show's unaired
	// episodes. Sonarr reports it per series and per season.
	EpisodeCount     int `json:"episodeCount"`
	EpisodeFileCount int `json:"episodeFileCount"`
}

// complete reports whether every counted episode is on disk. Zero counted
// episodes is not completion: a freshly added series has none yet.
func (s *seriesStatisticsSubset) complete() bool {
	return s != nil && s.EpisodeCount > 0 && s.EpisodeFileCount >= s.EpisodeCount
}

func NewSonarrClient(httpClient *http.Client) *SonarrClient {
	return &SonarrClient{httpClient: httpClient}
}

func (c *SonarrClient) ListSeriesIntegrationOptions(ctx context.Context, integration Instance) (*IntegrationOptions, error) {
	client := httpclient.New(integration.BaseURL, integration.APIKeyRef, c.httpClient)
	rootFolders, err := ListRootFolders(ctx, client)
	if err != nil {
		return nil, err
	}
	qualityProfiles, err := ListQualityProfiles(ctx, client, nil)
	if err != nil {
		return nil, err
	}
	tags, err := ListTags(ctx, client)
	if err != nil {
		return nil, err
	}
	languages, err := ListMetadataLanguages(ctx, client)
	if err != nil {
		return nil, err
	}
	return &IntegrationOptions{
		Kind:              "sonarr",
		RootFolders:       rootFolders,
		QualityProfiles:   qualityProfiles,
		Tags:              tags,
		MetadataLanguages: languages,
	}, nil
}

// SubmitSeries adds the requested series to Sonarr, or adopts it when Sonarr
// already has it.
//
// A request for the whole series (no seasons) adds it under the connection's
// monitor policy or extends an existing series under that policy. A request that names
// seasons acquires only those: a new series is added with only the requested
// seasons monitored (with TMDB air dates, it is added with none and the
// matched seasons or episodes are monitored once Sonarr finishes adding
// it). An existing series keeps its other monitoring settings. The requested
// seasons replace the monitor policy, which would otherwise pick seasons of
// its own. Repeating a request converges: seasons already monitored stay so,
// and a season with every aired episode on disk is not searched again.
func (c *SonarrClient) SubmitSeries(ctx context.Context, req Request, integration Instance) (FulfillmentResult, error) {
	if req.MediaType != MediaTypeSeries {
		return FulfillmentResult{}, fmt.Errorf("sonarr: request is not a series")
	}
	if integration.QualityProfileID == nil {
		return FulfillmentResult{}, fmt.Errorf("sonarr: quality profile is required")
	}
	if req.TVDBID == nil || *req.TVDBID <= 0 {
		return FulfillmentResult{}, fmt.Errorf("sonarr: tvdb_id is required")
	}

	client := httpclient.New(integration.BaseURL, integration.APIKeyRef, c.httpClient)
	existing, found, err := c.findSeriesByTVDBID(ctx, client, *req.TVDBID)
	if err != nil {
		return FulfillmentResult{}, err
	}
	if found {
		return c.reuseSeries(ctx, client, existing, req, integration)
	}

	series, err := c.lookupSeries(ctx, client, *req.TVDBID)
	if err != nil {
		return FulfillmentResult{}, err
	}
	search := searchOnAdd(integration)
	series.RootFolderPath = integration.RootFolder
	series.QualityProfileID = *integration.QualityProfileID
	series.SeasonFolder = BoolOption(integration.Options, "season_folder", true)
	series.Monitored = BoolOption(integration.Options, "monitored", true)
	series.SeriesType = StringOption(integration.Options, "series_type", "standard")
	series.Tags = integration.Tags
	if series.Language, err = metadataLanguage(ctx, client, integration); err != nil {
		return FulfillmentResult{}, err
	}
	byAirDate := datedSeasons(req)
	if byAirDate {
		// Sonarr lists the episodes to match only after it adds the series,
		// so it is added with nothing monitored or searched and its seasons
		// are monitored once matched (see finishSeriesAdd).
		seasons := make([]seasonResource, 0, len(series.Seasons))
		for _, season := range series.Seasons {
			seasons = append(seasons, seasonResource{SeasonNumber: season.SeasonNumber})
		}
		series.Monitored = true
		series.Seasons = seasons
		series.MonitorNewItems = "none"
		series.AddOptions = &addSeriesOptions{}
	} else if len(req.Seasons) > 0 {
		seasons, err := monitorOnlySeasons(series.Seasons, req.Seasons)
		if err != nil {
			return FulfillmentResult{}, err
		}
		// Monitored stays true: an unmonitored series grabs nothing. Leaving
		// addOptions.monitor unset makes Sonarr take each season's monitored
		// flag as sent, and searchForMissingEpisodes then searches only the
		// episodes of those seasons. Seasons Sonarr learns of later are left
		// unmonitored; the host requests them when they are wanted.
		series.Monitored = true
		series.Seasons = seasons
		series.MonitorNewItems = "none"
		series.AddOptions = &addSeriesOptions{
			SearchForMissingEpisodes:     search,
			SearchForCutoffUnmetEpisodes: BoolOption(integration.Options, "search_for_cutoff_unmet", false),
		}
	} else {
		// The whole series follows the connection's monitor policy, which
		// decides the seasons itself.
		series.Seasons = nil
		series.MonitorNewItems = ""
		series.AddOptions = &addSeriesOptions{
			Monitor:                      StringOption(integration.Options, "monitor", DefaultSeriesMonitorPolicy),
			SearchForMissingEpisodes:     search,
			SearchForCutoffUnmetEpisodes: BoolOption(integration.Options, "search_for_cutoff_unmet", false),
		}
	}

	// A dated add leaves all episodes unmonitored. Keep time to find the
	// series and finish setup if Sonarr creates it but its reply stalls.
	postCtx := ctx
	if deadline, ok := ctx.Deadline(); byAirDate && ok {
		reserve := min(5*time.Second, time.Until(deadline)/2)
		var cancel context.CancelFunc
		postCtx, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}
	var created seriesResource
	if postErr := client.PostJSON(postCtx, "/api/v3/series", series, &created); postErr != nil {
		// A duplicate never applied our settings. A dated add requested
		// neither monitoring nor search, even if its reply was lost.
		status, rejected := errors.AsType[*httpclient.StatusError](postErr)
		duplicate := duplicateSeries(postErr)
		if duplicate || byAirDate && (!rejected || temporarySonarrError(postErr)) {
			if existing, found := c.waitForSeriesID(ctx, client, *req.TVDBID); found {
				return c.reuseSeries(ctx, client, existing, req, integration)
			}
			if duplicate {
				return FulfillmentResult{}, ErrStillAdding
			}
			// The router normally treats a 429 as a definitive rejection.
			// An intermediary may have returned it after the add was submitted.
			if rejected && status.StatusCode == http.StatusTooManyRequests {
				return FulfillmentResult{}, errors.New("sonarr: could not confirm the series add after rate limiting")
			}
			return FulfillmentResult{}, postErr
		}
		if existing, found, lookupErr := c.findSeriesByTVDBID(ctx, client, *req.TVDBID); lookupErr == nil && found {
			if !integration.matchesChoices(existing.QualityProfileID, existing.RootFolderPath) {
				return FulfillmentResult{}, ErrChoiceConflict
			}
			// A lost add reply may already have scheduled a search. Never
			// submit another command while resolving that uncertainty.
			if ok, err := seriesMonitoringConfirmed(ctx, client, existing, req, integration); err == nil && ok {
				return resultFromSeries(existing), nil
			}
		}
		return FulfillmentResult{}, postErr
	}
	if created.ID == 0 {
		// POST accepted but Sonarr returned an empty body. Recover the new
		// series' Sonarr ID by listing series filtered by TVDB ID; without the
		// ID the reconcile loop cannot advance the request.
		if existing, found, lookupErr := c.findSeriesByTVDBID(ctx, client, *req.TVDBID); lookupErr == nil && found {
			if !byAirDate {
				// Add already requested these seasons. Only verify the existing
				// settings here, without scheduling a second search.
				req.Seasons = nil
			}
			return c.finishSeriesAdd(ctx, client, existing, req, integration)
		}
		if byAirDate {
			// There is no add-time search to make progress without the ID.
			return FulfillmentResult{}, ErrStillAdding
		}
		return AcceptedWithoutResponse("sonarr"), nil
	}
	if byAirDate {
		return c.finishSeriesAdd(ctx, client, created, req, integration)
	}
	return resultFromSeries(created), nil
}

// A matching TVDB ID alone cannot distinguish a concurrent add from a
// lost acknowledgement. Sonarr marks an actual duplicate with a validator
// code independent of the localized error message.
func duplicateSeries(err error) bool {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || status.StatusCode != http.StatusBadRequest {
		return false
	}
	var failures []struct {
		ErrorCode string `json:"errorCode"`
	}
	if json.Unmarshal([]byte(status.Body), &failures) != nil {
		return false
	}
	for _, failure := range failures {
		if failure.ErrorCode == "SeriesExistsValidator" {
			return true
		}
	}
	return false
}

// searchOnAdd reports whether the connection searches for what it adds.
func searchOnAdd(integration Instance) bool {
	return BoolOption(
		integration.Options,
		"search_for_missing_episodes",
		BoolOption(integration.Options, "search_on_add", true),
	)
}

// monitorOnlySeasons returns the series' seasons with only the requested ones
// monitored. It fails when Sonarr knows none of them, since adding the series
// would then acquire nothing.
func monitorOnlySeasons(available []seasonResource, requested []int) ([]seasonResource, error) {
	out := make([]seasonResource, 0, len(available))
	matched := false
	for _, season := range available {
		monitored := slices.Contains(requested, season.SeasonNumber)
		matched = matched || monitored
		out = append(out, seasonResource{SeasonNumber: season.SeasonNumber, Monitored: monitored})
	}
	if !matched {
		return nil, noRequestedSeasonError(requested)
	}
	return out, nil
}

func noRequestedSeasonError(requested []int) error {
	return fmt.Errorf("sonarr: the series has none of the requested seasons (%s) yet", joinInts(requested))
}

// Once a series is identified, pre-monitoring reads can safely time out
// with ErrStillAdding. Leave the host time to receive that reply. Never
// convert a timeout from a monitoring or search write into an automatic retry.
func seriesReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-time.Second))
	}
	return context.WithCancel(ctx)
}

// finishSeriesAdd configures a successfully added series. An add with air
// dates postponed monitoring and searches until Sonarr listed the episodes.
// Otherwise the POST already requested them, even if its body was empty.
func (c *SonarrClient) finishSeriesAdd(ctx context.Context, client *httpclient.Client, existing seriesResource, req Request, integration Instance) (FulfillmentResult, error) {
	if !integration.matchesChoices(existing.QualityProfileID, existing.RootFolderPath) {
		return FulfillmentResult{}, ErrChoiceConflict
	}
	if len(req.Seasons) == 0 {
		return resultFromSeries(existing), nil
	}
	selection := seasonSelection{whole: req.Seasons}
	var episodes []episodeResource
	if datedSeasons(req) {
		readCtx, cancel := seriesReadContext(ctx)
		defer cancel()
		added, err := c.waitUntilAdded(readCtx, client, existing.ID)
		if readCtx.Err() != nil && ctx.Err() == nil {
			return FulfillmentResult{}, ErrStillAdding
		}
		if err != nil {
			return FulfillmentResult{}, err
		}
		episodes, err = regularEpisodes(readCtx, client, existing.ID, added)
		if (readCtx.Err() != nil || temporarySonarrError(err)) && ctx.Err() == nil {
			return FulfillmentResult{}, ErrStillAdding
		}
		if err != nil {
			return FulfillmentResult{}, err
		}
		selection = matchSeasons(episodes, req)
	}
	if err := c.addSeasons(ctx, client, existing.ID, selection, episodes, integration, false, false); err != nil {
		return FulfillmentResult{}, err
	}
	return resultFromSeries(existing), nil
}

// Enable whole seasons through the series flags. A change to a season flag
// affects every episode, so leave the flag alone for partial matches.
func (c *SonarrClient) addSeasons(ctx context.Context, client *httpclient.Client, seriesID int, selection seasonSelection, episodes []episodeResource, integration Instance, reuse, wholeSeries bool) error {
	requested := selection.whole
	path := "/api/v3/series/" + strconv.Itoa(seriesID)
	var raw map[string]any
	readCtx, cancel := seriesReadContext(ctx)
	err := client.GetJSON(readCtx, path, &raw)
	expired := readCtx.Err() != nil
	cancel()
	if expired && ctx.Err() == nil {
		return ErrStillAdding
	}
	if err != nil {
		return err
	}
	var current seriesResource
	if err := remarshal(raw, &current); err != nil {
		return fmt.Errorf("sonarr: read series %d: %w", seriesID, err)
	}

	// The series may have changed while Sonarr was adding its episodes.
	if !integration.matchesChoices(current.QualityProfileID, current.RootFolderPath) {
		return ErrChoiceConflict
	}
	changed := !current.Monitored
	if wholeSeries && current.MonitorNewItems == "none" {
		policy := StringOption(integration.Options, "monitor", DefaultSeriesMonitorPolicy)
		if monitorsNewSeasons(policy) {
			raw["monitorNewItems"] = "all"
			changed = true
		}
	}
	known := len(selection.partial) > 0
	var toSearch []int
	var restore []episodeResource
	for _, season := range current.Seasons {
		if off, ok := selection.future[season.SeasonNumber]; ok && !season.Monitored {
			changed = true
			restore = append(restore, off...)
		}
		if !slices.Contains(requested, season.SeasonNumber) {
			continue
		}
		known = true
		changed = changed || !season.Monitored
		// A monitored season's statistics count its aired episodes, so one
		// with all of them on disk has nothing to fetch and a repeated
		// request does not search it again. An unmonitored season's
		// statistics leave out its missing episodes, so it is searched.
		if !season.Monitored || !season.Statistics.complete() {
			toSearch = append(toSearch, season.SeasonNumber)
		}
	}
	if !known && !wholeSeries {
		return noRequestedSeasonError(requested)
	}

	var monitorIDs, searchIDs []int
	for _, e := range episodes {
		if !selection.partial[e.ID] {
			continue
		}
		if e.ID <= 0 {
			return fmt.Errorf("sonarr: missing episode ID in season %d", e.SeasonNumber)
		}
		if !e.Monitored {
			monitorIDs = append(monitorIDs, e.ID)
		}
		if !e.HasFile {
			searchIDs = append(searchIDs, e.ID)
		}
	}

	if changed {
		raw["monitored"] = true
		seasons, _ := raw["seasons"].([]any)
		for _, entry := range seasons {
			season, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if n, ok := season["seasonNumber"].(float64); ok {
				_, future := selection.future[int(n)]
				if future || slices.Contains(requested, int(n)) {
					season["monitored"] = true
				}
			}
		}
		if err := updateSeriesFlags(ctx, client, path, raw, restore); err != nil {
			return err
		}
		episodes = nil // The series PUT changed episode flags.
	}

	// A season already monitored can still hold unmonitored episodes (a
	// "future" or "recent" policy leaves the aired ones off), which Sonarr
	// would neither search nor count. Monitor them too.
	if err := c.monitorSeasonEpisodes(ctx, client, seriesID, requested, episodes, monitorIDs); err != nil {
		return err
	}

	if reuse || !searchOnAdd(integration) {
		return nil
	}
	for _, seasonNumber := range toSearch {
		command := map[string]any{"name": "SeasonSearch", "seriesId": seriesID, "seasonNumber": seasonNumber}
		if err := client.PostJSON(ctx, "/api/v3/command", command, nil); err != nil {
			return err
		}
	}
	if len(searchIDs) > 0 {
		command := map[string]any{"name": "EpisodeSearch", "episodeIds": searchIDs}
		return client.PostJSON(ctx, "/api/v3/command", command, nil)
	}
	return nil
}

type episodeResource struct {
	ID            int       `json:"id"`
	SeasonNumber  int       `json:"seasonNumber"`
	EpisodeNumber int       `json:"episodeNumber"`
	Monitored     bool      `json:"monitored"`
	AirDate       string    `json:"airDate"`
	HasFile       bool      `json:"hasFile"`
	AirDateUTC    time.Time `json:"airDateUtc"`
}

func (e episodeResource) aired(now time.Time) bool {
	if !e.AirDateUTC.IsZero() {
		return !e.AirDateUTC.After(now)
	}
	return e.AirDate != "" && e.AirDate < now.Format(time.DateOnly)
}

// Add missing whole-season monitoring to the partial episode IDs and
// apply both in one update. Read one season at a time when the matching
// snapshot is unavailable or stale.
func (c *SonarrClient) monitorSeasonEpisodes(ctx context.Context, client *httpclient.Client, seriesID int, requested []int, snapshot []episodeResource, ids []int) error {
	for _, episode := range snapshot {
		if !episode.Monitored && slices.Contains(requested, episode.SeasonNumber) {
			ids = append(ids, episode.ID)
		}
	}
	for _, seasonNumber := range requested {
		if snapshot != nil && seasonNumber > 0 {
			continue // The matching pass already read every regular season.
		}
		episodes, err := seasonEpisodes(ctx, client, seriesID, seasonNumber)
		if err != nil {
			return err
		}
		for _, episode := range episodes {
			if !episode.Monitored && episode.SeasonNumber == seasonNumber {
				ids = append(ids, episode.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	body := map[string]any{"episodeIds": ids, "monitored": true}
	return client.DoJSON(ctx, http.MethodPut, "/api/v3/episode/monitor", body, nil)
}

func remarshal(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, to)
}

// metadataLanguage is the language a new series takes its metadata in: the
// connection's metadata_language, else Sonarr's preferred language. Sonarr v5
// would otherwise add every series through the v3 API in English. It is nil
// for Sonarr v4, which has no per-series language. The lookup stays in
// English: Sonarr fetches the series again in its language when adding it.
func metadataLanguage(ctx context.Context, client *httpclient.Client, integration Instance) (*languageRef, error) {
	if id := IntOption(integration.Options, "metadata_language", 0); id > 0 {
		return &languageRef{ID: id}, nil
	}
	preferred, ok, err := PreferredMetadataLanguage(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("sonarr: read the preferred metadata language: %w", err)
	}
	if !ok || preferred <= 0 {
		return nil, nil
	}
	return &languageRef{ID: preferred}, nil
}

func joinInts(values []int) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		parts = append(parts, strconv.Itoa(v))
	}
	return strings.Join(parts, ", ")
}

func (c *SonarrClient) findSeriesByTVDBID(ctx context.Context, client *httpclient.Client, tvdbID int) (seriesResource, bool, error) {
	values := url.Values{}
	values.Set("tvdbId", strconv.Itoa(tvdbID))
	var matches []seriesResource
	if err := client.GetJSON(ctx, "/api/v3/series?"+values.Encode(), &matches); err != nil {
		return seriesResource{}, false, err
	}
	for _, s := range matches {
		if s.ID > 0 && s.TVDBID == tvdbID {
			return s, true, nil
		}
	}
	return seriesResource{}, false, nil
}

func (c *SonarrClient) CheckSeriesStatus(ctx context.Context, req Request, integration Instance) (FulfillmentStatus, error) {
	client := httpclient.New(integration.BaseURL, integration.APIKeyRef, c.httpClient)
	seriesID, _ := strconv.Atoi(req.ExternalID)
	if seriesID <= 0 {
		return FulfillmentStatus{
			Status:          StatusQueued,
			IntegrationKind: "sonarr",
			ExternalStatus:  "external_id_unavailable",
		}, nil
	}

	var series *seriesStatusResource
	selection := seasonSelection{whole: req.Seasons}
	var episodes []episodeResource
	if datedSeasons(req) {
		// Resolve the same seasons and episode IDs used for submission.
		read, err := c.seriesByID(ctx, client, seriesID)
		if isNotFound(err) {
			return removedStatus("sonarr", seriesID, "series"), nil
		}
		if err != nil {
			return FulfillmentStatus{}, err
		}
		series = &read
		episodes, err = regularEpisodes(ctx, client, seriesID, series.Seasons)
		if err != nil {
			return FulfillmentStatus{}, err
		}
		selection = matchSeasons(episodes, req)
	}
	queues, err := c.queueDetails(ctx, client, seriesID)
	if err != nil {
		return FulfillmentStatus{}, err
	}
	if len(req.Seasons) > 0 {
		queues = slices.DeleteFunc(queues, func(q QueueResource) bool {
			if selection.partial[q.EpisodeID] {
				return false
			}
			if q.SeasonNumber != nil {
				return !slices.Contains(selection.whole, *q.SeasonNumber)
			}
			// Sonarr normally supplies episode and season together. A held
			// release without either cannot be attributed to this request.
			// A partial match always needs an episode ID.
			return len(selection.partial) > 0 || heldRelease(q)
		})
	}
	// Imported episodes leave Sonarr's queue, so an empty queue alone cannot say
	// whether the series was fulfilled — see the equivalent note in
	// RadarrClient.CheckMovieStatus. A series has no hasFile, so the closest
	// analogue is "every aired, monitored episode is on disk". Anything short of
	// that stays queued: the queue goes briefly empty between grabs, and
	// completing there would strand a half-downloaded series. A season request
	// counts only the episodes of its seasons.
	if len(queues) == 0 {
		if series == nil {
			read, err := c.seriesByID(ctx, client, seriesID)
			if isNotFound(err) {
				return removedStatus("sonarr", seriesID, "series"), nil
			}
			if err != nil {
				return FulfillmentStatus{}, err
			}
			series = &read
		}
		stats := series.Statistics
		if len(req.Seasons) > 0 {
			stats = seriesStatisticsSubset{}
			for _, season := range series.Seasons {
				if season.Statistics != nil && slices.Contains(selection.whole, season.SeasonNumber) {
					stats.EpisodeCount += season.Statistics.EpisodeCount
					stats.EpisodeFileCount += season.Statistics.EpisodeFileCount
				}
			}
		}
		// Sonarr's season totals include unrelated episodes for a partial
		// match and omit unmonitored missing episodes for a newly listed
		// split. Count partial matches directly and flag gaps for retry.
		now := time.Now().UTC()
		for _, e := range episodes {
			partial := selection.partial[e.ID]
			if !partial && !slices.Contains(selection.whole, e.SeasonNumber) {
				continue
			}
			if !e.HasFile && !e.aired(now) {
				continue
			}
			if !e.Monitored && !e.HasFile {
				return FulfillmentStatus{
					Status:          StatusFailed,
					IntegrationKind: "sonarr",
					ExternalID:      req.ExternalID,
					ExternalStatus:  "unmonitored",
					Message:         fmt.Sprintf("Sonarr has unmonitored missing episodes in season %d. Retry the request to monitor them.", e.SeasonNumber),
				}, nil
			}
			if partial {
				stats.EpisodeCount++
				if e.HasFile {
					stats.EpisodeFileCount++
				}
			}
		}
		if stats.complete() {
			return FulfillmentStatus{
				Status:          StatusCompleted,
				IntegrationKind: "sonarr",
				ExternalID:      strconv.Itoa(seriesID),
				ExternalStatus:  "imported",
			}, nil
		}
	}
	return statusFromQueue(ctx, client, "sonarr", seriesID, queues), nil
}

func (c *SonarrClient) seriesByID(ctx context.Context, client *httpclient.Client, seriesID int) (seriesStatusResource, error) {
	var series seriesStatusResource
	if err := client.GetJSON(ctx, "/api/v3/series/"+strconv.Itoa(seriesID), &series); err != nil {
		return seriesStatusResource{}, err
	}
	return series, nil
}

func (c *SonarrClient) lookupSeries(ctx context.Context, client *httpclient.Client, tvdbID int) (seriesResource, error) {
	values := url.Values{}
	values.Set("term", "tvdb:"+strconv.Itoa(tvdbID))
	var matches []seriesResource
	if err := client.GetJSON(ctx, "/api/v3/series/lookup?"+values.Encode(), &matches); err != nil {
		return seriesResource{}, err
	}
	for _, match := range matches {
		if match.TVDBID == tvdbID {
			return match, nil
		}
	}
	return seriesResource{}, fmt.Errorf("sonarr: no series found for tvdb_id %d", tvdbID)
}

func (c *SonarrClient) queueDetails(ctx context.Context, client *httpclient.Client, seriesID int) ([]QueueResource, error) {
	values := url.Values{}
	values.Set("seriesId", strconv.Itoa(seriesID))
	var queues []QueueResource
	if err := client.GetJSON(ctx, "/api/v3/queue/details?"+values.Encode(), &queues); err != nil {
		return nil, err
	}
	return queues, nil
}

func resultFromSeries(series seriesResource) FulfillmentResult {
	externalID := ""
	if series.ID > 0 {
		externalID = strconv.Itoa(series.ID)
	}
	return FulfillmentResult{
		IntegrationKind: "sonarr",
		ExternalID:      externalID,
		ExternalStatus:  "queued",
	}
}
