package requests

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// RuleForm asks where a rule sends each version of a title, and what it changes
// on the server it chose.
func (s *Server) RuleForm(ctx context.Context, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
	mediaType, current := req.GetMediaType(), s.current()
	if mediaType != movie && mediaType != series {
		return nil, status.Error(codes.InvalidArgument, "rules are for movies and series")
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	versions := []string{standard}
	if len(current.servers(mediaType, uhd)) > 0 || readRoute(uhd, "", req.GetValues()) != nil {
		versions = append(versions, uhd)
	}
	forms := make([]*ruleFields, len(versions))
	var group sync.WaitGroup
	for i, version := range versions {
		forms[i] = &ruleFields{mediaType: mediaType, version: version, wrong: problems{}}
		group.Go(func() { forms[i].fill(ctx, current, readRoute(version, "", req.GetValues())) })
	}
	group.Wait()

	out := &pluginv1.RequestRuleFormResponse{Form: &pluginv1.RequestForm{}, FieldErrors: map[string]string{}}
	decides := false
	for _, form := range forms {
		out.Form.Fields = append(out.Form.Fields, form.fields...)
		for field, problem := range form.wrong {
			out.FieldErrors[field] = problem
		}
		decides = decides || form.decides
	}
	if req.GetBeforeSave() && !decides {
		out.FieldErrors[serverField(standard)] = "Choose what this rule sets."
	}
	return out, nil
}

// ruleFields are the fields about one version.
type ruleFields struct {
	mediaType, version string

	fields  []*pluginv1.RequestField
	wrong   problems
	decides bool // the rule says something about the version
}

func (f *ruleFields) fill(ctx context.Context, current settings, chosen *route) {
	server := &pluginv1.RequestField{
		Id: serverField(f.version), Type: "select", Label: versionName(f.version) + " server", Reloads: true,
		Help:    "The first matching rule that chooses a server decides. Without one, the main server gets the title.",
		Options: []*pluginv1.RequestFieldOption{{Value: serverLater, Label: "Leave to later rules"}},
	}
	if f.version == uhd {
		server.Help = "The first matching rule that sets a 4K server or “No 4K copy” decides."
		server.Options = append(server.Options, &pluginv1.RequestFieldOption{Value: serverNone, Label: "No 4K copy"})
	}
	for _, in := range current.servers(f.mediaType, f.version) {
		server.Options = append(server.Options, &pluginv1.RequestFieldOption{Value: in.key, Label: cmp.Or(in.name, "Server without a name")})
	}
	f.fields = append(f.fields, server)
	server.DefaultValue = structpb.NewStringValue(serverLater)
	if chosen == nil {
		return
	}
	f.decides = true
	server.DefaultValue = structpb.NewStringValue(chosen.Server)
	if !slices.ContainsFunc(server.Options, func(o *pluginv1.RequestFieldOption) bool { return o.GetValue() == chosen.Server }) {
		server.Options = append(server.Options, &pluginv1.RequestFieldOption{Value: clip(chosen.Server, 200), Label: "A server that is not available"})
		server.DefaultValue = structpb.NewStringValue(clip(chosen.Server, 200))
		f.wrong[server.Id] = "This server was removed or is for another version. Choose another."
		return
	}
	if f.version == uhd && chosen.Server == serverNone {
		return
	}
	in, found, _ := current.find(f.mediaType, f.version, &route{Server: chosen.Server})
	offered, wrong := load(ctx, in, found)
	if len(wrong) > 0 {
		f.wrong[server.Id] = wrong["url"]
		offered = nil
	}
	f.overrides(in, chosen, offered)
}

// overrides are the fields for what a rule changes on its server. offered is
// nil when the server did not say what it has: the rule's own choices are
// listed then, so they are not lost.
func (f *ruleFields) overrides(in slot, chosen *route, offered *choices) {
	id := func(setting string) string { return overrideField(f.version, setting, in.key) }
	known := offered != nil
	if !known {
		offered = &choices{}
	}
	one := func(setting, label string, from []pick, known bool, value string) {
		field := &pluginv1.RequestField{
			Id: id(setting), Type: "select", Label: label, DefaultValue: structpb.NewStringValue(cmp.Or(value, same)),
			Options: slices.Concat([]*pluginv1.RequestFieldOption{{Value: same, Label: "As set on the server"}}, fieldOptions(from, known, value)),
		}
		f.fields = append(f.fields, field)
		if problem := unsuitable(f.version, value, from, pickOne); known && value != "" && problem != "" {
			f.wrong[field.Id] = problem
		}
	}
	profile := ""
	if chosen.Profile > 0 {
		profile = strconv.Itoa(chosen.Profile)
	}
	one(setProfile, versionName(f.version)+" quality profile", offered.profiles, known, profile)
	one(setFolder, versionName(f.version)+" root folder", offered.folders, known, chosen.Folder)

	tags := &pluginv1.RequestField{
		Id: id(setTags), Type: "multiselect", Label: versionName(f.version) + " tags", Help: "Leave empty for the server's own tags.",
		Options: fieldOptions(offered.tags, known, texts(chosen.Tags)...), DefaultValue: listValue(texts(chosen.Tags)),
	}
	if len(tags.Options) > 0 {
		f.fields = append(f.fields, tags)
	}
	if known && slices.ContainsFunc(texts(chosen.Tags), func(tag string) bool { return !has(offered.tags, tag) }) {
		f.wrong[tags.Id] = lostTags
	}

	// These do not depend on the server.
	if in.kind == "radarr" {
		one(setAvailability, versionName(f.version)+" minimum availability", availabilityPicks, true, chosen.Availability)
		return
	}
	one(setSeriesType, versionName(f.version)+" series type", seriesTypePicks, true, chosen.SeriesType)
}

var (
	availabilityPicks = []pick{{value: "announced", label: "Announced"}, {value: "inCinemas", label: "In cinemas"}, {value: "released", label: "Released"}}
	seriesTypePicks   = []pick{{value: "standard", label: "Standard"}, {value: "daily", label: "Daily"}, {value: "anime", label: "Anime"}}
)

// fieldOptions lists what a server offers, as far as a form can hold it, and
// what the rule has. known is whether the server said what it offers.
func fieldOptions(from []pick, known bool, chosen ...string) []*pluginv1.RequestFieldOption {
	var out []*pluginv1.RequestFieldOption
	add := func(p pick) {
		fits := p.value != "" && len(p.value) <= requestsystem.MaxIDBytes && p.value != same
		if fits && !slices.ContainsFunc(out, func(o *pluginv1.RequestFieldOption) bool { return o.GetValue() == p.value }) {
			label := cmp.Or(clip(p.label, requestsystem.MaxLabelRunes), clip(p.value, requestsystem.MaxLabelRunes))
			out = append(out, &pluginv1.RequestFieldOption{Value: p.value, Label: label})
		}
	}
	for _, value := range chosen {
		if !has(from, value) {
			label := value
			if known {
				label += " (no longer available)"
			}
			add(pick{value: value, label: label})
		}
	}
	limit := requestsystem.MaxOptions - 1
	if len(from) > limit-len(out) { // the chosen ones first, or they may not fit
		for _, p := range from {
			if slices.Contains(chosen, p.value) {
				add(p)
			}
		}
	}
	for _, p := range from {
		if len(out) == limit {
			break
		}
		add(p)
	}
	return out
}

// DescribeRules says what rules do, by the settings. Servers are only asked for
// the names of what a rule changes on them.
func (s *Server) DescribeRules(ctx context.Context, req *pluginv1.DescribeRequestRulesRequest) (*pluginv1.DescribeRequestRulesResponse, error) {
	mediaType, current := req.GetMediaType(), s.current()
	if mediaType != movie && mediaType != series {
		return nil, status.Error(codes.InvalidArgument, "rules are for movies and series")
	}
	known := s.names.read(ctx, s.now(), current.renamed(mediaType, req.GetRules()))
	out := &pluginv1.DescribeRequestRulesResponse{}
	for _, rule := range req.GetRules() {
		var does, wrong []string
		for _, version := range []string{standard, uhd} {
			to := readRoute(version, clip(rule.GetName(), maxName), rule.GetValues())
			if to == nil {
				continue
			}
			text, problem := current.describe(mediaType, version, to, known)
			if problem != "" {
				wrong = append(wrong, problem)
				continue
			}
			does = append(does, versionName(version)+": "+text)
		}
		if len(does)+len(wrong) == 0 {
			wrong = []string{"This rule sets nothing."}
		}
		out.Rules = append(out.Rules, &pluginv1.RequestRuleSummary{Summary: clipText(strings.Join(does, ". ")), Problem: clipText(strings.Join(wrong, " "))})
	}
	planned := current.plan(mediaType, req.GetRules())
	if len(planned.versions) == 0 {
		out.Outcomes = []*pluginv1.RequestRuleOutcome{{Label: versionName(standard), Detail: "Cannot be requested: no rule chooses a server, and there is no main one."}}
		return out, nil
	}
	shown := planned.versions
	if planned.no4K {
		shown = append(shown, uhd)
	}
	for _, version := range shown {
		rule, to := decide(version, req.GetRules())
		text, problem := current.describe(mediaType, version, to, known)
		out.Outcomes = append(out.Outcomes, &pluginv1.RequestRuleOutcome{Label: versionName(version), Detail: clipText(cmp.Or(problem, text)), RuleId: rule.GetId()})
	}
	return out, nil
}

// renamed are the servers, by address, on which these rules change something
// known by number.
func (s settings) renamed(mediaType string, rules []*pluginv1.RequestRule) map[string]*service {
	out := map[string]*service{}
	for _, rule := range rules {
		for _, version := range []string{standard, uhd} {
			to := readRoute(version, "", rule.GetValues())
			if to == nil || to.Profile == 0 && len(to.Tags) == 0 {
				continue
			}
			if _, found, _ := s.find(mediaType, version, to); found != nil {
				out[found.URL] = found
			}
		}
	}
	return out
}

// describe puts a route into words: "Anime, folder /anime, tag anime".
func (s settings) describe(mediaType, version string, to *route, known map[string]serverNames) (text, problem string) {
	if to != nil && to.Server == serverNone && version == uhd {
		return "no copy", ""
	}
	in, found, problem := s.find(mediaType, version, to)
	if found == nil || to == nil {
		return in.name, problem
	}
	words := []string{in.name}
	if to.Folder != "" {
		words = append(words, "folder "+to.Folder)
	}
	if to.Profile > 0 {
		words = append(words, known[found.URL].profile(to.Profile))
	}
	if len(to.Tags) > 0 {
		words = append(words, known[found.URL].tagged(to.Tags))
	}
	for _, setting := range []struct {
		value string
		from  []pick
		name  string
	}{{to.Availability, availabilityPicks, "minimum availability "}, {to.SeriesType, seriesTypePicks, "series type "}} {
		if i := slices.IndexFunc(setting.from, func(p pick) bool { return p.value == setting.value }); i >= 0 {
			words = append(words, setting.name+strings.ToLower(setting.from[i].label))
		}
	}
	return strings.Join(words, ", "), ""
}
