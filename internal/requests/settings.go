package requests

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// The versions a person can choose.
const (
	standard = "standard"
	uhd      = "4k"
)

func versionName(version string) string {
	if version == uhd {
		return "4K"
	}
	return "Standard"
}

const (
	movie  = "movie"
	series = "series"
)

// slot is one of the services an administrator can set up. Its key names the
// entry in the plugin's configuration.
type slot struct {
	key       string
	kind      string // "radarr" or "sonarr"
	mediaType string
	version   string
	name      string
}

var slots = []slot{
	{"radarr", "radarr", movie, standard, "Radarr"},
	{"radarr_4k", "radarr", movie, uhd, "4K Radarr"},
	{"sonarr", "sonarr", series, standard, "Sonarr"},
	{"sonarr_4k", "sonarr", series, uhd, "4K Sonarr"},
}

func slotByKey(key string) (slot, bool) {
	i := slices.IndexFunc(slots, func(s slot) bool { return s.key == key })
	if i < 0 {
		return slot{}, false
	}
	return slots[i], true
}

func slotFor(mediaType, version string) slot {
	i := slices.IndexFunc(slots, func(s slot) bool { return s.mediaType == mediaType && s.version == version })
	return slots[i]
}

// service is one configured Radarr or Sonarr. The JSON names are those of the
// plugin's configuration.
type service struct {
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
}

// newService holds what applies until an administrator chooses otherwise.
func newService() service {
	return service{
		SearchOnAdd: true, MonitorMovies: true, MinimumAvailability: "released",
		Monitor: arr.DefaultSeriesMonitorPolicy, SeriesType: "standard", SeasonFolder: true,
	}
}

func (s *service) complete() bool {
	return s != nil && s.URL != "" && s.APIKey != "" && s.QualityProfileID > 0 && s.RootFolder != ""
}

// searches reports whether the service looks for what is added to it.
func (s *service) searches(in slot) bool {
	return s.SearchOnAdd && (in.kind == "sonarr" || s.MonitorMovies)
}

// address identifies the server an order went to. The scheme is left out, so
// putting the same server behind HTTPS does not look like a move.
func (s *service) address() string { return serverAddress(s.URL) }

func serverAddress(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
}

var (
	minimumAvailabilities = []string{"announced", "inCinemas", "released"}
	seriesTypes           = []string{"standard", "daily", "anime"}
)

// checkAddress says what is wrong with an address, or returns "". Credentials
// in it would be shown to every administrator.
func checkAddress(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "":
		return "Enter an address that starts with http:// or https://."
	case u.User != nil:
		return "Leave the user name and password out of the address."
	case u.RawQuery != "" || u.Fragment != "":
		return "Enter only the address, without ? or #."
	}
	return ""
}

// instance is the service as the shared Radarr and Sonarr code takes it.
func (s *service) instance(in slot) arr.Instance {
	out := arr.Instance{
		ID: in.key, Kind: in.kind, Enabled: true, BaseURL: s.URL, APIKeyRef: s.APIKey,
		RootFolder: s.RootFolder, QualityProfileID: positive(s.QualityProfileID), Tags: s.Tags,
		AnimeEnabled: s.AnimeEnabled, AnimeRootFolder: s.AnimeRootFolder,
		AnimeQualityProfileID: positive(s.AnimeQualityProfileID), AnimeTags: s.AnimeTags,
	}
	if in.kind == "radarr" {
		out.Options = map[string]any{
			"monitored": s.MonitorMovies, "search_on_add": s.SearchOnAdd, "minimum_availability": s.MinimumAvailability,
		}
		return out
	}
	out.Options = map[string]any{
		"search_on_add": s.SearchOnAdd, "monitor": s.Monitor, "series_type": s.SeriesType,
		"season_folder": s.SeasonFolder, "metadata_language": s.MetadataLanguage,
	}
	return out
}

func positive(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

// settings are the configured services by slot key. A value is never changed;
// a save replaces it.
type settings map[string]*service

// readSettings decodes the entries Silo passes at start. An entry that cannot
// be read is left out, so the plugin starts and can be set up again.
func readSettings(entries []*pluginv1.ConfigEntry) (settings, error) {
	out := settings{}
	var problems []error
	for _, entry := range entries {
		in, ok := slotByKey(entry.GetKey())
		if !ok {
			continue
		}
		decoded, err := decodeService(entry.GetValue().AsMap())
		if err != nil {
			problems = append(problems, fmt.Errorf("settings of %s: %w", in.name, err))
			continue
		}
		if decoded.URL != "" {
			out[in.key] = decoded
		}
	}
	return out, errors.Join(problems...)
}

func decodeService(value map[string]any) (*service, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	out := newService()
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// config is the service as Silo stores it.
func (s *service) config() (map[string]any, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// MarshalJSON writes empty lists as lists, which the configuration's schema
// asks for.
func (s service) MarshalJSON() ([]byte, error) {
	type plain service
	if s.Tags == nil {
		s.Tags = []int{}
	}
	if s.AnimeTags == nil {
		s.AnimeTags = []int{}
	}
	return json.Marshal(plain(s))
}

// versions are what a person can choose for a media type. 4K is an addition
// to a standard server, never on its own.
func (s settings) versions(mediaType string) []string {
	if !s[slotFor(mediaType, standard).key].complete() {
		return nil
	}
	if s[slotFor(mediaType, uhd).key].complete() {
		return []string{standard, uhd}
	}
	return []string{standard}
}

func (s settings) offers4K(mediaType string) bool { return len(s.versions(mediaType)) > 1 }

// for a title's version returns its service, or nil when none is set up.
func (s settings) service(mediaType, version string) *service {
	if found := s[slotFor(mediaType, version).key]; found.complete() {
		return found
	}
	return nil
}
