package requests

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"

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
	name      string // only for administrators
}

// slots are the main servers, which get what no rule sends elsewhere.
var slots = []slot{
	{"radarr", "radarr", movie, standard, "Radarr"},
	{"radarr_4k", "radarr", movie, uhd, "4K Radarr"},
	{"sonarr", "sonarr", series, standard, "Sonarr"},
	{"sonarr_4k", "sonarr", series, uhd, "4K Sonarr"},
}

// more are the lists of further servers, which only rules send titles to. An
// administrator names each and says which version it is for.
var more = []slot{
	{key: "more_radarr", kind: "radarr", mediaType: movie},
	{key: "more_sonarr", kind: "sonarr", mediaType: series},
}

func slotByKey(from []slot, key string) (slot, bool) {
	i := slices.IndexFunc(from, func(s slot) bool { return s.key == key })
	if i < 0 {
		return slot{}, false
	}
	return from[i], true
}

// slotOf returns the slot of a configuration entry. given holds the name and
// version of one that is in a list.
func slotOf(key string, given *service) (slot, bool) {
	if in, ok := slotByKey(slots, key); ok {
		return in, true
	}
	list, _, ok := config.SplitEntryKey(key)
	if !ok {
		return slot{}, false
	}
	in, ok := slotByKey(more, list)
	if !ok {
		return slot{}, false
	}
	in.key, in.name, in.version = key, given.Name, given.Version
	return in, true
}

// isMain reports whether the server is one of the four main ones.
func (in slot) isMain() bool {
	_, ok := slotByKey(slots, in.key)
	return ok
}

// quoted names the server in a sentence for administrators.
func (in slot) quoted() string {
	if in.isMain() {
		return in.name
	}
	return "“" + in.name + "”"
}

func slotFor(mediaType, version string) slot {
	i := slices.IndexFunc(slots, func(s slot) bool { return s.mediaType == mediaType && s.version == version })
	return slots[i]
}

// service is one configured Radarr or Sonarr. The JSON names are those of the
// plugin's configuration.
type service struct {
	// Name and Version are of a server in a list.
	Name    string `json:"name"`
	Version string `json:"version"`

	arr.Instance
}

func newService() service {
	return service{
		Version: standard,
		Instance: arr.Instance{
			SearchOnAdd: true, MonitorMovies: true, MinimumAvailability: "released",
			Monitor: arr.DefaultSeriesMonitorPolicy, SeriesType: "standard", SeasonFolder: true,
		},
	}
}

func (s *service) complete() bool {
	return s != nil && s.URL != "" && s.APIKey != "" && s.QualityProfileID > 0 && s.RootFolder != ""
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
		return "Remove the username and password from the address."
	case u.RawQuery != "" || u.Fragment != "":
		return "Enter only the address, without ? or #."
	}
	return ""
}

// maxName bounds the name of a server in a list.
const maxName = 60

// settings are the configured services by the key of their entry. A value is never changed;
// a save replaces it.
type settings map[string]*service

// readSettings decodes the entries Silo passes at start. An entry that cannot
// be read is left out, so the plugin starts and can be set up again.
func readSettings(entries []*pluginv1.ConfigEntry) (settings, error) {
	out := settings{}
	var problems []error
	for _, entry := range entries {
		key := entry.GetKey()
		if _, ok := slotOf(key, &service{}); !ok {
			continue
		}
		decoded, err := decodeService(entry.GetValue().AsMap())
		if err != nil {
			problems = append(problems, fmt.Errorf("settings of %s: %w", key, err))
			continue
		}
		if decoded.URL != "" {
			out[key] = decoded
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
	out.URL, out.APIKey = strings.TrimRight(strings.TrimSpace(out.URL), "/"), strings.TrimSpace(out.APIKey)
	out.Name = clip(out.Name, maxName)
	return &out, nil
}

// servers are those a title of this type can be sent to in a version: the main
// one first, the others by name.
func (s settings) servers(mediaType, version string) []slot {
	var out []slot
	for key, found := range s {
		in, ok := slotOf(key, found)
		if ok && found.complete() && in.mediaType == mediaType && in.version == version {
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(a, b slot) int {
		if a.isMain() != b.isMain() {
			if a.isMain() {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)), strings.Compare(a.key, b.key))
	})
	return out
}

// takes reports whether titles of this type can be requested at all. 4K is an
// addition to a Standard server, never on its own.
func (s settings) takes(mediaType string) bool { return len(s.servers(mediaType, standard)) > 0 }

// offers4K reports whether 4K can be requested, though not for every title: a
// rule can rule it out, or be needed for it.
func (s settings) offers4K(mediaType string) bool {
	return s.takes(mediaType) && len(s.servers(mediaType, uhd)) > 0
}
