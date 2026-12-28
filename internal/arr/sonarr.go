package arr

import (
	"context"
	"fmt"
	"slices"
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

// IsSeriesMonitorPolicy reports whether policy is one of SeriesMonitorPolicies.
func IsSeriesMonitorPolicy(policy string) bool {
	return slices.Contains(SeriesMonitorPolicies, policy)
}

type seriesResource struct {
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
	Language   *languageRef     `json:"language,omitempty"`
	AddOptions addSeriesOptions `json:"addOptions,omitempty"`
}

// languageRef names a Sonarr language. Sonarr matches languages by id alone.
type languageRef struct {
	ID int `json:"id"`
}

// seasonResource is one entry of a Sonarr series' seasons list.
type seasonResource struct {
	SeasonNumber int  `json:"seasonNumber"`
	Monitored    bool `json:"monitored"`
}

type addSeriesOptions struct {
	Monitor                  string `json:"monitor,omitempty"`
	SearchForMissingEpisodes bool   `json:"searchForMissingEpisodes"`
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

// metadataLanguage is the language a new series takes its metadata in: the
// connection's metadata_language, else Sonarr's preferred language. Sonarr v5
// would otherwise add every series through the v3 API in English. It is nil
// for Sonarr v4, which has no per-series language. The lookup stays in
// English: Sonarr fetches the series again in its language when adding it.
func metadataLanguage(ctx context.Context, client *httpclient.Client, id int) (*languageRef, error) {
	if id > 0 {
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
