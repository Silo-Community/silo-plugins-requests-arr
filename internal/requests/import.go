package requests

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/types/known/structpb"
)

// PlanImport translates built-in routing without changing the running plugin.
// Silo supplies addresses and API keys and checks the proposed servers before saving.
func (*Server) PlanImport(_ context.Context, req *pluginv1.PlanRequestImportRequest) (*pluginv1.PlanRequestImportResponse, error) {
	refuse := func(message string) (*pluginv1.PlanRequestImportResponse, error) {
		return &pluginv1.PlanRequestImportResponse{Problem: message + " Enter the plugin settings manually."}, nil
	}
	if len(req.GetConnections()) == 0 {
		return refuse("No saved enabled Radarr or Sonarr server was found to import.")
	}
	fallback := map[string]*pluginv1.ImportRoute{}
	for _, r := range req.GetRoutes() {
		if !req.GetAdvanced() || r.GetMediaType() != movie && r.GetMediaType() != series {
			return refuse("The saved routing mode or media types cannot be imported.")
		}
		if r.GetFallback() {
			if fallback[r.GetMediaType()] != nil || r.GetHd().GetConnectionId() == "" || r.GetSkipUhd() {
				return refuse("The saved Everything else rule is missing a single Standard server and cannot be imported.")
			}
			fallback[r.GetMediaType()] = r
		}
	}
	out := &pluginv1.PlanRequestImportResponse{}
	servers := map[string]importServer{}
	mains := map[string]bool{}
	names := map[string][]string{}
	for _, in := range slots {
		names[in.kind] = append(names[in.kind], in.name)
	}
	for _, c := range req.GetConnections() {
		cfg := c.GetConfig().AsMap()
		if !normalizeSwitches(cfg, "is_4k", "is_default_4k", "is_default") {
			return refuse("The saved server settings could not be imported.")
		}
		media := map[string]string{"radarr": movie, "sonarr": series}[stringOption(cfg, "service_kind", "")]
		if media == "" || len(c.GetSupportedMediaTypes()) > 0 && !slices.Contains(c.GetSupportedMediaTypes(), media) {
			return refuse("A saved Radarr or Sonarr server has an incompatible media type and cannot be imported.")
		}
		version, defaultKey := standard, "is_default"
		if cfg["is_4k"] == true || cfg["is_default_4k"] == true {
			version, defaultKey = uhd, "is_default_4k"
		}
		target := slotFor(media, version)
		// Standard picks the sole server of each tier. Advanced uses the
		// router's old default flags only for types with no routing rules.
		main := !req.GetAdvanced() || cfg[defaultKey] == true
		if r := fallback[media]; r != nil {
			main = c.GetId() == destination(r, version).GetConnectionId()
		}
		if c.GetId() == "" || servers[c.GetId()].key != "" || main && mains[target.key] {
			return refuse("The saved settings do not name a single default server for each version and cannot be imported.")
		}
		values := importSettings(cfg, media, req.GetAdvanced(), fallback[media] != nil)
		if main {
			mains[target.key] = true
		} else {
			// Old connection IDs can predate the format of repeatable entry IDs.
			id := fmt.Sprintf("%x", sha256.Sum256([]byte(c.GetId())))[:16]
			target.key = config.EntryKey("more_"+target.kind, id)
			name := importName(c.GetName(), names[target.kind], req.GetConnections())
			names[target.kind] = append(names[target.kind], name)
			values["name"], values["version"] = name, version
		}
		server := importServer{slot: target, values: values}
		if cfg["anime_enabled"] == true || cfg["anime_enabled"] == "true" {
			server.animeProfile = cfg["anime_quality_profile_id"]
		}
		servers[c.GetId()] = server
		if main {
			// Keep the original settings for rules that use this server.
			if overrides := destination(fallback[media], version).GetOverrides(); overrides != nil {
				values = maps.Clone(values)
				for k, v := range overrides.AsMap() {
					if _, supported := values[k]; !supported {
						return refuse("The saved Everything else rule changes settings this plugin cannot import.")
					}
					values[k] = v
				}
			}
		}
		if !normalizeSettings(values) {
			return refuse("The saved server settings could not be imported.")
		}
		encoded, err := structpb.NewStruct(values)
		if err != nil {
			return refuse("The saved server settings could not be imported.")
		}
		out.Connections = append(out.Connections, &pluginv1.ImportedConnection{ConnectionId: c.GetId(), Key: target.key, Values: encoded})
	}
	for _, in := range servers {
		if !mains[slotFor(in.mediaType, standard).key] {
			return refuse("The saved settings are missing a default Standard server for a media type and cannot be imported.")
		}
	}
	for _, r := range req.GetRoutes() {
		if fallback[r.GetMediaType()] == nil {
			return refuse("The saved routing rules are missing an Everything else server and cannot be imported.")
		}
		values := map[string]any{}
		for _, version := range []string{standard, uhd} {
			d := destination(r, version)
			if d.GetConnectionId() == "" {
				if version == uhd && r.GetSkipUhd() {
					values[serverField(uhd)] = serverNone
				}
				continue
			}
			to := servers[d.GetConnectionId()]
			if to.mediaType != r.GetMediaType() || to.version != version || version == uhd && r.GetSkipUhd() {
				return refuse("A saved routing rule targets an incompatible server and cannot be imported.")
			}
			if !r.GetFallback() && !to.setRule(values, r, fallback[r.GetMediaType()]) {
				return refuse("A saved routing rule changes settings this plugin cannot import.")
			}
		}
		if !r.GetFallback() {
			if len(values) == 0 {
				return refuse("A saved routing rule has no destination or 4K choice and cannot be imported.")
			}
			rule, err := structpb.NewStruct(values)
			if err != nil {
				return refuse("The saved routing rule settings could not be imported.")
			}
			out.Rules = append(out.Rules, &pluginv1.ImportedRule{RouteId: r.GetId(), Values: rule})
		}
	}
	return out, nil
}

// Main servers use fixed names. On a collision, reserve the original
// names too so an extra server never takes one from a later connection.
func importName(raw string, used []string, original []*pluginv1.ImportConnection) string {
	taken := func(name string) bool {
		return slices.ContainsFunc(used, func(s string) bool { return strings.EqualFold(s, name) })
	}
	if name := clip(raw, maxName); !taken(name) {
		return name
	}
	for n := 2; ; n++ {
		suffix := " " + strconv.Itoa(n)
		name := clip(raw, maxName-len(suffix)) + suffix
		if !taken(name) && !slices.ContainsFunc(original, func(c *pluginv1.ImportConnection) bool {
			return strings.EqualFold(clip(c.GetName(), maxName), name)
		}) {
			return name
		}
	}
}

func destination(r *pluginv1.ImportRoute, version string) *pluginv1.ImportDestination {
	if version == uhd {
		return r.GetUhd()
	}
	return r.GetHd()
}

// Only copy settings the router used for this service. With explicit routing,
// anime overrides live on the rules. Standard still uses anime numbering on
// Sonarr, without applying any of the old server's anime overrides.
func importSettings(cfg map[string]any, media string, advanced, routed bool) map[string]any {
	defaults := newService()
	values := map[string]any{
		"root_folder":        stringOption(cfg, "root_folder", ""),
		"quality_profile_id": cfg["quality_profile_id"],
		"search_on_add":      defaults.SearchOnAdd,
		"tags":               []any{},
	}
	if media == series {
		values["monitor"] = stringOption(cfg, "monitor", defaults.Monitor)
		values["series_type"] = stringOption(cfg, "series_type", defaults.SeriesType)
		values["season_folder"] = defaults.SeasonFolder
		values["metadata_language"] = 0
	} else {
		values["minimum_availability"] = stringOption(cfg, "minimum_availability", defaults.MinimumAvailability)
	}
	for _, key := range []string{"tags", "search_on_add", "season_folder", "metadata_language"} {
		if _, used := values[key]; used && cfg[key] != nil {
			values[key] = cfg[key]
		}
	}
	if advanced && !routed {
		for _, k := range []string{"anime_enabled", "anime_root_folder", "anime_quality_profile_id", "anime_tags"} {
			if cfg[k] != nil {
				values[k] = cfg[k]
			}
		}
	}
	if !advanced && media == series {
		values["anime_enabled"] = true
	}
	return values
}

type importServer struct {
	slot
	values       map[string]any
	animeProfile any
}

func (s importServer) setRule(fields map[string]any, rule, fallback *pluginv1.ImportRoute) bool {
	fields[serverField(s.version)] = s.key
	overrides := destination(rule, s.version).GetOverrides().AsMap()
	// The request_routes migration copied the optional anime profile verbatim.
	// Only undo that copy when the original selector confirms it was unset.
	if rule.GetId() == "anime-"+s.mediaType && (s.mediaType == movie || overrides["series_type"] == "anime") {
		if raw := overrides["quality_profile_id"]; savedID(raw) == 0 && raw == s.animeProfile {
			delete(overrides, "quality_profile_id")
		}
	}
	// A rule sending to the same server as Everything else used to inherit
	// the original server settings, not the overrides on Everything else.
	if s.isMain() {
		for k := range destination(fallback, s.version).GetOverrides().GetFields() {
			if _, set := overrides[k]; !set {
				overrides[k] = s.values[k]
			}
		}
	}
	for k, raw := range overrides {
		var setting string
		var value any
		switch k {
		case "quality_profile_id":
			id := savedID(raw)
			if id <= 0 {
				return false
			}
			setting, value = setProfile, strconv.Itoa(id)
		case "root_folder":
			folder, _ := raw.(string)
			if folder == "" || folder == same || len(folder) > requestsystem.MaxIDBytes {
				return false
			}
			setting, value = setFolder, folder
		case "tags":
			ids, _ := raw.([]any)
			if len(ids) == 0 || len(ids) > requestsystem.MaxOptions {
				return false
			}
			tags := make([]any, len(ids))
			for i, v := range ids {
				id := savedID(v)
				if id <= 0 {
					return false
				}
				tags[i] = strconv.Itoa(id)
			}
			setting, value = setTags, tags
		case "minimum_availability":
			v, _ := raw.(string)
			if s.mediaType != movie || !slices.Contains(minimumAvailabilities, v) {
				return false
			}
			setting, value = setAvailability, v
		case "series_type":
			v, _ := raw.(string)
			if s.mediaType != series || !slices.Contains(seriesTypes, v) {
				return false
			}
			setting, value = setSeriesType, v
		default:
			return false
		}
		fields[overrideField(s.version, setting, s.key)] = value
	}
	return true
}

func normalizeSwitches(values map[string]any, keys ...string) bool {
	for _, key := range keys {
		if raw, found := values[key]; found {
			switch v := raw.(type) {
			case bool:
			case string:
				b, err := strconv.ParseBool(strings.TrimSpace(v))
				if err != nil {
					return false
				}
				values[key] = b
			default:
				return false
			}
		}
	}
	return true
}

func stringOption(options map[string]any, key, fallback string) string {
	value, ok := options[key]
	if !ok {
		return fallback
	}
	if typed, ok := value.(string); ok && strings.TrimSpace(typed) != "" {
		return strings.TrimSpace(typed)
	}
	return fallback
}

// The old form could store select values as strings. Normalize them after
// applying Everything else so the final server settings match the manifest.
func normalizeSettings(values map[string]any) bool {
	for key, raw := range values {
		switch key {
		case "quality_profile_id", "anime_quality_profile_id", "metadata_language":
			id := savedID(raw)
			if id < 0 || key == "quality_profile_id" && id == 0 {
				return false
			}
			values[key] = id
		case "tags", "anime_tags":
			ids, ok := raw.([]any)
			if !ok {
				return false
			}
			for i, tag := range ids {
				id := savedID(tag)
				if id <= 0 {
					return false
				}
				ids[i] = id
			}
		case "search_on_add", "season_folder", "anime_enabled":
			continue
		default:
			if _, ok := raw.(string); !ok {
				return false
			}
		}
	}
	return values["root_folder"] != "" && normalizeSwitches(values, "search_on_add", "season_folder", "anime_enabled")
}

// Zero means "use the server default" for some selectors. Never round an
// invalid ID to a different choice.
func savedID(raw any) int {
	switch v := raw.(type) {
	case float64:
		if float64(int(v)) == v {
			return int(v)
		}
	case int:
		return v
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return 0 // an unset selector, still rejected for required IDs
		}
		if n, err := strconv.Atoi(v); err == nil && int(float64(n)) == n {
			return n
		}
	}
	return -1
}
