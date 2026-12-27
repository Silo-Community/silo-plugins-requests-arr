package requests

import (
	"strconv"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"google.golang.org/protobuf/types/known/structpb"
)

// Choices of a rule's server menus that are no server.
const (
	serverLater = "later" // a later rule decides, or the main server
	serverNone  = "none"  // no 4K copy
	// same leaves a setting as it is on the server.
	same = "same"
)

// A rule's fields. Each server has its own fields for what a rule can change on
// it, so a profile chosen on one server is never taken for another's.
func serverField(version string) string { return version + "_server" }

func overrideField(version, setting, key string) string {
	if _, id, ok := config.SplitEntryKey(key); ok {
		key = id
	}
	return version + "_" + setting + "." + key
}

const (
	setProfile      = "profile"
	setFolder       = "folder"
	setTags         = "tags"
	setAvailability = "availability"
	setSeriesType   = "series_type"
)

// route is where a rule sends one version of a title. A record without one
// went to the main server.
type route struct {
	// Server is the key of its settings entry, or serverNone.
	Server string `json:"server"`
	// Rule is the rule's name then, for administrators.
	Rule string `json:"rule,omitempty"`
	// What the rule changes on the server. Empty is as the server has it.
	Profile      int    `json:"profile,omitempty"`
	Folder       string `json:"folder,omitempty"`
	Tags         []int  `json:"tags,omitempty"`
	Availability string `json:"availability,omitempty"`
	SeriesType   string `json:"series_type,omitempty"`
}

// readRoute reads what a rule says about a version, or nil when it leaves the
// version to later rules.
func readRoute(version, name string, values *structpb.Struct) *route {
	fields := values.GetFields()
	text := func(id string) string {
		if found := stringsOf(fields[id]); len(found) > 0 && found[0] != same {
			return found[0]
		}
		return ""
	}
	key := text(serverField(version))
	if key == "" || key == serverLater {
		return nil
	}
	out := &route{
		Server: key, Rule: name,
		Folder:       text(overrideField(version, setFolder, key)),
		Availability: text(overrideField(version, setAvailability, key)),
		SeriesType:   text(overrideField(version, setSeriesType, key)),
	}
	out.Profile, _ = strconv.Atoi(text(overrideField(version, setProfile, key)))
	for _, tag := range stringsOf(fields[overrideField(version, setTags, key)]) {
		if id, err := strconv.Atoi(tag); err == nil {
			out.Tags = append(out.Tags, id)
		}
	}
	return out
}

// decide returns the first rule that says something about a version, and what.
// Without any the version goes to the main server.
func decide(version string, rules []*pluginv1.RequestRule) (*pluginv1.RequestRule, *route) {
	for _, rule := range rules {
		if found := readRoute(version, clip(rule.GetName(), maxName), rule.GetValues()); found != nil {
			return rule, found
		}
	}
	return nil, nil
}

// plan is what can be requested of one title, and where each version goes.
type plan struct {
	versions []string
	routes   map[string]*route
	no4K     bool // a rule says so
}

// plan applies the rules that match a title. A version is offered when a rule
// or the main server takes it. A rule that cannot be followed is found when the
// order is due, where those who approve are told.
func (s settings) plan(mediaType string, rules []*pluginv1.RequestRule) plan {
	out := plan{routes: map[string]*route{}}
	for _, version := range []string{standard, uhd} {
		_, to := decide(version, rules)
		switch {
		case to != nil && to.Server == serverNone && version == uhd:
			out.no4K = true
			continue
		case to == nil && !s[slotFor(mediaType, version).key].complete():
			if version == standard {
				return out // 4K is never on its own
			}
			continue
		}
		out.versions = append(out.versions, version)
		out.routes[version] = to
	}
	return out
}

// find returns the server of a route, with the settings a rule changed. problem
// says for administrators why there is none.
func (s settings) find(mediaType, version string, to *route) (in slot, found *service, problem string) {
	if to == nil {
		in = slotFor(mediaType, version)
		if found = s[in.key]; !found.complete() {
			return in, nil, "No " + in.name + " server is set up."
		}
		return in, found, ""
	}
	rule := "The rule “" + to.Rule + "”"
	if to.Server == serverNone {
		return slotFor(mediaType, version), nil, rule + " does not allow a " + versionName(version) + " copy of this title."
	}
	found = s[to.Server]
	if !found.complete() {
		return slotFor(mediaType, version), nil, rule + " sends " + versionName(version) + " to a server that was removed."
	}
	in, ok := slotOf(to.Server, found)
	switch {
	case !ok || in.mediaType != mediaType:
		return in, nil, rule + " sends this title to a server for a different media type."
	case in.version != version:
		return in, nil, rule + " sends " + versionName(version) + " to " + in.quoted() + ", which is a " + versionName(in.version) + " server."
	}
	return in, to.apply(found), ""
}

// apply returns the server's settings as the rule has them. What a rule sets
// holds for anime too.
func (r *route) apply(found *service) *service {
	out := *found
	if r.Profile > 0 {
		out.QualityProfileID, out.AnimeQualityProfileID = r.Profile, 0
	}
	if r.Folder != "" {
		out.RootFolder, out.AnimeRootFolder = r.Folder, ""
	}
	if len(r.Tags) > 0 {
		out.Tags, out.AnimeTags = r.Tags, nil
	}
	if r.Availability != "" {
		out.MinimumAvailability = r.Availability
	}
	if r.SeriesType != "" {
		out.SeriesType, out.fixedSeriesType = r.SeriesType, true
	}
	return &out
}

// reroute applies the rules as they are now to what is not ordered yet. An
// order stays with its server once that may know of it, or the title would be
// fetched twice.
func (d *recordData) reroute(rules []*pluginv1.RequestRule) {
	for _, o := range d.Orders {
		switch {
		case o.CheckEntry:
			_, o.IfGone = decide(o.Version, rules)
		case !o.sent():
			_, o.Route = decide(o.Version, rules)
		}
	}
}
