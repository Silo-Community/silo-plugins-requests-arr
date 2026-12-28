// Package arr places and tracks orders with Radarr and Sonarr.
package arr

// Instance is a configured server, with any matching rule already applied.
type Instance struct {
	URL              string `json:"url"`
	APIKey           string `json:"api_key"`
	RootFolder       string `json:"root_folder"`
	QualityProfileID int    `json:"quality_profile_id"`
	Tags             []int  `json:"tags"`
	SearchOnAdd      bool   `json:"search_on_add"`

	MonitorMovies       bool   `json:"monitor_movies"`
	MinimumAvailability string `json:"minimum_availability"`

	Monitor          string `json:"monitor"`
	SeriesType       string `json:"series_type"`
	SeasonFolder     bool   `json:"season_folder"`
	MetadataLanguage int    `json:"metadata_language"`

	AnimeEnabled          bool   `json:"anime_enabled"`
	AnimeRootFolder       string `json:"anime_root_folder"`
	AnimeQualityProfileID int    `json:"anime_quality_profile_id"`
	AnimeTags             []int  `json:"anime_tags"`

	// A rule chose the series type, including for anime.
	FixedSeriesType bool `json:"-"`
}

// SeasonDetail is one requested season as the host numbers it. Sonarr splits
// or merges some series' seasons differently, so the season is matched as
// the first EpisodeCount regular episodes airing on or after FirstAirDate;
// without a date or count it is matched by Number.
type SeasonDetail struct {
	Number       int    `json:"number"`
	FirstAirDate string `json:"first_air_date"` // YYYY-MM-DD
	EpisodeCount int    `json:"episode_count"`
	// LastAirDate is the last date Silo has for an episode of the season, if it
	// lists them.
	LastAirDate string `json:"last_air_date,omitempty"`
}
