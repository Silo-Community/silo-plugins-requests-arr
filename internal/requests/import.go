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

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// PlanImport translates built-in routing without changing the running plugin.
// Silo supplies addresses and API keys and checks the proposed servers before saving.
func (*Server) PlanImport(_ context.Context, req *pluginv1.PlanRequestImportRequest) (*pluginv1.PlanRequestImportResponse, error) {
	refuse := func(message string) (*pluginv1.PlanRequestImportResponse, error) {
		return &pluginv1.PlanRequestImportResponse{Problem: message}, nil
	}
	if len(req.GetConnections()) == 0 {
		return refuse("Enable a Radarr or Sonarr server before importing.")
	}
	fallback := map[string]*pluginv1.ImportRoute{}
	for _, r := range req.GetRoutes() {
		if !req.GetAdvanced() || r.GetMediaType() != movie && r.GetMediaType() != series {
			return refuse("Check the routing mode and media types before importing.")
		}
		if r.GetFallback() {
			if fallback[r.GetMediaType()] != nil || r.GetHd().GetConnectionId() == "" || r.GetSkipUhd() {
				return refuse("Choose one Standard server for Everything else in each set of routing rules.")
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
		media := map[string]string{"radarr": movie, "sonarr": series}[arr.StringOption(cfg, "service_kind", "")]
		if media == "" || len(c.GetSupportedMediaTypes()) > 0 && !slices.Contains(c.GetSupportedMediaTypes(), media) {
			return refuse("Check that each Radarr server accepts movies and each Sonarr server accepts series.")
		}
		version, defaultKey := standard, "is_default"
		if arr.BoolOption(cfg, "is_4k", false) || arr.BoolOption(cfg, "is_default_4k", false) {
			version, defaultKey = uhd, "is_default_4k"
		}
		target := slotFor(media, version)
		// Standard picks the sole server of each tier. Advanced uses the
		// router's old default flags only for types with no routing rules.
		main := !req.GetAdvanced() || arr.BoolOption(cfg, defaultKey, false)
		if r := fallback[media]; r != nil {
			main = c.GetId() == destination(r, version).GetConnectionId()
		}
		if c.GetId() == "" || servers[c.GetId()].key != "" || main && mains[target.key] {
			return refuse("Choose one default server for each version before importing.")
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
		servers[c.GetId()] = importServer{target, values}
		if main {
			// Keep the original settings for rules that use this server.
			if overrides := destination(fallback[media], version).GetOverrides(); overrides != nil {
				values = maps.Clone(values)
				for k, v := range overrides.AsMap() {
					if _, supported := values[k]; !supported {
						return refuse("Everything else changes settings this plugin cannot import.")
					}
					values[k] = v
				}
			}
		}
		encoded, err := structpb.NewStruct(values)
		if err != nil {
			return refuse("Check the settings of each server before importing.")
		}
		out.Connections = append(out.Connections, &pluginv1.ImportedConnection{ConnectionId: c.GetId(), Key: target.key, Values: encoded})
	}
	for _, in := range servers {
		if !mains[slotFor(in.mediaType, standard).key] {
			return refuse("Set up a default Standard server for each media type before importing.")
		}
	}
	for _, r := range req.GetRoutes() {
		if fallback[r.GetMediaType()] == nil {
			return refuse("Choose a server for Everything else before importing routing rules.")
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
				return refuse("Check that each routing rule selects an enabled server for its media type and version.")
			}
			if !r.GetFallback() && !to.setRule(values, d.GetOverrides().AsMap(), destination(fallback[r.GetMediaType()], version)) {
				return refuse("A routing rule changes settings this plugin cannot import. Check the server overrides.")
			}
		}
		if !r.GetFallback() {
			if len(values) == 0 {
				return refuse("Choose a server or skip 4K in each routing rule before importing.")
			}
			rule, err := structpb.NewStruct(values)
			if err != nil {
				return refuse("Check the settings in each routing rule.")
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
		"root_folder":        cfg["root_folder"],
		"quality_profile_id": arr.IntOption(cfg, "quality_profile_id", 0),
		"search_on_add":      arr.BoolOption(cfg, "search_on_add", defaults.SearchOnAdd),
		"tags":               []any{},
	}
	if cfg["tags"] != nil {
		values["tags"] = cfg["tags"]
	}
	if media == series {
		values["monitor"] = arr.StringOption(cfg, "monitor", defaults.Monitor)
		values["series_type"] = arr.StringOption(cfg, "series_type", defaults.SeriesType)
		values["season_folder"] = arr.BoolOption(cfg, "season_folder", defaults.SeasonFolder)
		values["metadata_language"] = arr.IntOption(cfg, "metadata_language", 0)
	} else {
		values["minimum_availability"] = arr.StringOption(cfg, "minimum_availability", defaults.MinimumAvailability)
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
	values map[string]any
}

func (s importServer) setRule(fields, overrides map[string]any, fallback *pluginv1.ImportDestination) bool {
	fields[serverField(s.version)] = s.key
	// A rule sending to the same server as Everything else used to inherit
	// the original server settings, not the overrides on Everything else.
	if s.isMain() {
		for k := range fallback.GetOverrides().GetFields() {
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
			id, err := strconv.Atoi(fmt.Sprint(raw))
			if err != nil || id <= 0 {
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
				id, err := strconv.Atoi(fmt.Sprint(v))
				if err != nil || id <= 0 {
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
