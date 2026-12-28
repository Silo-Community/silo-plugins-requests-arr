package requests

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

// IDs of the form fields.
const (
	fieldVersions = "versions"
	fieldSeasons  = "seasons"
	fieldReason   = "reason"
)

// Act performs one action. It only saves the decision; Handle talks to Radarr
// and Sonarr.
func (s *Server) Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	host, err := s.connected()
	if err != nil {
		return nil, err
	}
	if req.GetKind() == pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE {
		return s.create(ctx, host, req)
	}
	// The plugin's own work may write the request between the read and the
	// commit. That takes nothing back of what the person saw, so it is tried
	// again. When a decision came in between, it stays stale.
	for tries := 1; ; tries++ {
		answer, err := s.change(ctx, host, req)
		if answer.GetStale() == nil || tries == 3 {
			return answer, err
		}
	}
}

func (s *Server) create(ctx context.Context, host Host, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	title := req.GetTitle()
	mediaType := title.GetMediaType()
	if mediaType != movie && mediaType != series {
		return refuse("unsupported", "Only movies and series can be requested."), nil
	}
	current := s.current()
	planned := current.plan(mediaType, req.GetRules())
	offered := planned.versions
	if len(offered) == 0 {
		return refuse("not_set_up", plainKind(mediaType)+" cannot be requested yet. Ask an administrator to set this up."), nil
	}
	if !identified(title) {
		return refuse("unknown_title", "Silo does not have enough information to request this title."), nil
	}

	// A season card names the seasons the host validated. A form must
	// never replace that selection or widen it to the whole series.
	if _, supplied := req.GetValues().GetFields()[fieldSeasons]; len(req.GetSeasons()) > 0 && (mediaType != series || supplied) {
		return refuse("invalid_seasons", "Choose a valid season."), nil
	}
	choice, invalid := readChoice(req, offered)
	if invalid != nil && !req.GetPreview() {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Invalid{Invalid: &pluginv1.RequestInvalid{FieldErrors: invalid}}}, nil
	}
	held, err := s.holdings(ctx, host, req, !current.offers4K(mediaType))
	if err != nil {
		return nil, err
	}
	// Nobody has to choose what there is no choice in.
	allowed := allowedVersions(req.GetViewer(), offered)
	if req.GetPreview() || req.GetInteractive() && len(allowed) > 1 && !choice.versionsGiven {
		form := createForm(req, allowed, choice, held)
		if form == nil {
			return refuseTaken(title, allowed, choice.seasons, held), nil
		}
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: form}}, nil
	}

	versions := slices.DeleteFunc(slices.Clone(choice.versions), func(v string) bool { return held.has(v, choice.seasons) })
	if len(versions) == 0 {
		return refuse(requestsystem.RefusedAvailable, alreadyAvailable(title, choice.versions, choice.seasons)), nil
	}
	if message := conflict(title, versions, choice.seasons, held.taken); message != "" {
		return refuse(requestsystem.RefusedRequested, message), nil
	}
	// The form does not offer these. A client that names seasons without one
	// cannot know, and gets the others.
	if there := held.seasonsThere(choice); choice.fromList && len(there) > 0 {
		return refuse(requestsystem.RefusedAvailable, alreadyAvailable(title, choice.versions, there)+askForOthers), nil
	}

	data := newData(req.GetOrigin(), versions, planned.routes, choice.seasons)
	if facts := req.GetTitleFacts(); facts != nil {
		data.Anime = new(facts.GetAnime())
	}
	if len(choice.seasons) > 0 {
		data.learnAll(choice.seasons, req.GetTitleSeasons())
	}
	record := &pluginv1.RequestRecord{Title: title, DueAt: timestamppb.New(s.now())}
	for _, season := range choice.seasons {
		record.Seasons = append(record.Seasons, int32(season)) //nolint:gosec // readChoice bounds it
	}
	// Silo decides whether it needs approval. This guess only picks the words;
	// Handle corrects them.
	if err := data.render(record, needsApproval(req.GetViewer(), slices.Contains(versions, uhd))); err != nil {
		return nil, err
	}
	records, problem, err := host.Commit(ctx, []*pluginv1.RequestRecordWrite{{Write: &pluginv1.RequestRecordWrite_Create{Create: record}}}, req.GetActToken())
	if err != nil {
		return nil, err
	}
	if problem != nil {
		return refuseProblem(problem, title), nil
	}
	message := "Requested."
	if records[0].GetApproval() == pendingApproval {
		message = "Sent for approval."
	}
	return finished(records[0], message), nil
}

// change performs an action on a record.
func (s *Server) change(ctx context.Context, host Host, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	records, err := host.GetRecords(ctx, []string{req.GetRecordId()})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return refuse("gone", "This request no longer exists."), nil
	}
	record := proto.CloneOf(records[0])
	data, err := decodeData(record)
	if err != nil {
		return nil, err
	}
	offered := slices.ContainsFunc(record.GetActions(), func(a *pluginv1.RequestAction) bool { return a.GetKind() == req.GetKind() })
	if !offered {
		// The buttons the person saw belonged to an earlier state.
		return stale(record.GetId()), nil
	}

	message := ""
	switch req.GetKind() {
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE:
		data.reroute(req.GetRules())
		message = "Approved."
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE:
		if req.GetPreview() {
			return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: declineForm(record.GetTitle())}}, nil
		}
		data.End = &ending{Kind: endDeclined, Reason: clipText(req.GetValues().GetFields()[fieldReason].GetStringValue())}
		message = "Declined."
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL:
		data.End = &ending{Kind: endCancelled}
		message = "Cancelled."
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY:
		data.again(s.current(), record.GetTitle().GetMediaType())
		data.reroute(req.GetRules())
		message = "Trying again."
	default:
		return refuse("unsupported", "That action is not supported."), nil
	}
	if req.GetPreview() {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: &pluginv1.RequestForm{Title: quoted(record.GetTitle())}}}, nil
	}

	// While this request was stopped someone may have asked for the whole
	// series or one of its seasons. Those claims have different unique keys.
	if req.GetKind() == pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY && record.GetTitle().GetMediaType() == series {
		taken, err := requestedParts(ctx, host, record.GetTitle(), record.GetId())
		if err != nil {
			return nil, err
		}
		for _, o := range data.Orders {
			if !o.open() {
				continue
			}
			var seasons []int
			for _, p := range o.Parts {
				if p.State == open && p.Season != arr.WholeTitle {
					seasons = append(seasons, p.Season)
				}
			}
			if problem := conflict(record.GetTitle(), []string{o.Version}, seasons, taken); problem != "" {
				return refuse(requestsystem.RefusedRequested, problem), nil
			}
		}
	}
	record.DueAt = timestamppb.New(s.now())
	if req.GetKind() == pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL {
		record.DueAt = nil
	}
	if err := data.render(record, false); err != nil {
		return nil, err
	}
	written, problem, err := host.Commit(ctx, update(record), req.GetActToken())
	if err != nil {
		return nil, err
	}
	switch problem.GetCode() {
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED:
		if written[0].GetApproval() == pendingApproval {
			message = "Sent for approval." // opened again, it has to be approved again
		}
		return finished(written[0], message), nil
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
		if problem.GetPermission() != requestsystem.PermissionApprove {
			return refuse("requester_not_allowed", "The requester no longer has permission to request this."), nil
		}
	}
	return refuseProblem(problem, record.GetTitle()), nil
}

// choice is what a person asked for.
type choice struct {
	versions      []string
	versionsGiven bool
	seasons       []int // none for the whole series
	fromList      bool  // the seasons were picked in a form that lists them
}

// maxSeasons is what fits in a record's unique keys: one per season and version.
const maxSeasons = requestsystem.MaxUniqueKeys

func readChoice(req *pluginv1.RequestActionRequest, offered []string) (choice, map[string]string) {
	out := choice{versions: []string{standard}}
	invalid := map[string]string{}
	values := req.GetValues().GetFields()
	if given, ok := values[fieldVersions]; ok {
		out.versions, out.versionsGiven = nil, true
		for _, version := range stringsOf(given) {
			if !slices.Contains(offered, version) {
				invalid[fieldVersions] = versionName(version) + " cannot be requested."
				if version != uhd {
					invalid[fieldVersions] = "That version does not exist."
				}
			} else if !slices.Contains(out.versions, version) {
				out.versions = append(out.versions, version)
			}
		}
		if len(out.versions) == 0 && invalid[fieldVersions] == "" {
			invalid[fieldVersions] = "Choose at least one version."
		}
		slices.SortFunc(out.versions, func(a, b string) int { return slices.Index(offered, a) - slices.Index(offered, b) })
	}
	if req.GetTitle().GetMediaType() == series {
		if len(req.GetSeasons()) > 0 {
			for _, season := range req.GetSeasons() {
				out.seasons = append(out.seasons, int(season))
			}
		} else if given, ok := values[fieldSeasons]; ok {
			seasons, problem := parseSeasons(stringsOf(given))
			if problem != "" {
				invalid[fieldSeasons] = problem
			}
			out.seasons = seasons
			listed := listedSeasons(req)
			out.fromList = len(listed) > 0
			unknown := slices.IndexFunc(seasons, func(number int) bool {
				return !slices.ContainsFunc(listed, func(s *pluginv1.RequestTitleSeason) bool { return int(s.GetNumber()) == number })
			})
			if out.fromList && unknown >= 0 {
				invalid[fieldSeasons] = "This series has no " + seasonWords(seasons[unknown:unknown+1]) + "."
			}
		}
		slices.Sort(out.seasons)
		out.seasons = slices.Compact(out.seasons)
		if limit := maxSeasons / max(len(out.versions), 1); len(out.seasons) > limit {
			invalid[fieldSeasons] = tooManySeasons(limit)
		}
	}
	if len(invalid) == 0 {
		return out, nil
	}
	return out, invalid
}

func tooManySeasons(limit int) string {
	return fmt.Sprintf("Request at most %d seasons at a time, or request the whole series.", limit)
}

// stringsOf reads a list, or a single value, of a form.
func stringsOf(value *structpb.Value) []string {
	switch v := value.GetKind().(type) {
	case *structpb.Value_ListValue:
		var out []string
		for _, item := range v.ListValue.GetValues() {
			out = append(out, stringsOf(item)...)
		}
		return out
	case *structpb.Value_StringValue:
		return []string{v.StringValue}
	case *structpb.Value_NumberValue:
		return []string{strconv.FormatFloat(v.NumberValue, 'f', -1, 64)}
	}
	return nil
}

var (
	seasonRange = regexp.MustCompile(`^(\d{1,5})(?:-(\d{1,5}))?$`)
	dash        = regexp.MustCompile(`\s*[-–]\s*`)
)

const seasonsHint = "Enter season numbers, such as 1, 3-5."

// parseSeasons reads "1, 3-5", or says what is wrong with it. Nothing means
// the whole series.
func parseSeasons(texts []string) (seasons []int, problem string) {
	for _, text := range texts {
		text = dash.ReplaceAllString(text, "-")
		for _, word := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
			match := seasonRange.FindStringSubmatch(word)
			if match == nil {
				return nil, seasonsHint
			}
			first, _ := strconv.Atoi(match[1])
			last := first
			if match[2] != "" {
				last, _ = strconv.Atoi(match[2])
			}
			if last < first {
				return nil, seasonsHint
			}
			if last-first > maxSeasons {
				return nil, tooManySeasons(maxSeasons)
			}
			for n := first; n <= last; n++ {
				seasons = append(seasons, n)
			}
		}
	}
	return seasons, ""
}

// listedSeasons are the seasons Silo knows of a series, the specials last, or
// none when a form cannot list them.
func listedSeasons(req *pluginv1.RequestActionRequest) []*pluginv1.RequestTitleSeason {
	var out []*pluginv1.RequestTitleSeason
	for _, season := range req.GetTitleSeasons() {
		if season.GetNumber() >= 0 && !slices.ContainsFunc(out, func(s *pluginv1.RequestTitleSeason) bool { return s.GetNumber() == season.GetNumber() }) {
			out = append(out, season)
		}
	}
	if len(out) > requestsystem.MaxOptions {
		return nil
	}
	slices.SortFunc(out, func(a, b *pluginv1.RequestTitleSeason) int {
		if (a.GetNumber() == 0) != (b.GetNumber() == 0) {
			return cmp.Compare(b.GetNumber(), a.GetNumber())
		}
		return cmp.Compare(a.GetNumber(), b.GetNumber())
	})
	return out
}

// holdings are what this person has of a title, and what anyone has asked for.
type holdings struct {
	mediaType string
	library   shelf
	anyFile   bool // there is one version, and every file counts for it
	taken     map[partKey]bool
}

func (s *Server) holdings(ctx context.Context, host Host, req *pluginv1.RequestActionRequest, anyFile bool) (holdings, error) {
	viewer, title := req.GetViewer(), req.GetTitle()
	facts, err := host.LibraryFactsFor(ctx, viewer.GetAccountId(), viewer.GetProfileId(), []*pluginv1.RequestTitle{title})
	if err != nil {
		return holdings{}, err
	}
	if len(facts) != 1 {
		return holdings{}, errors.New("the library did not answer for the title")
	}
	taken, err := requestedParts(ctx, host, title, "")
	return holdings{mediaType: title.GetMediaType(), library: newShelf(facts[0], s.now()), anyFile: anyFile, taken: taken}, err
}

func requestedParts(ctx context.Context, host Host, title *pluginv1.RequestTitle, except string) (map[partKey]bool, error) {
	records, err := host.FindRecordsByTitle(ctx, title, true)
	if err != nil {
		return nil, err
	}
	taken := map[partKey]bool{}
	for _, record := range records {
		if record.GetId() == except {
			continue
		}
		data, err := decodeData(record)
		if err != nil {
			return nil, err
		}
		for _, o := range data.Orders {
			for _, p := range o.Parts {
				if p.State == open {
					taken[partKey{title.GetMediaType(), o.Version, p.Season}] = true
				}
			}
		}
	}
	return taken, nil
}

// has reports whether the library has all of these seasons in the version. No
// seasons means the whole title.
func (h holdings) has(version string, seasons []int) bool {
	if len(seasons) == 0 {
		seasons = []int{arr.WholeTitle}
	}
	return !slices.ContainsFunc(seasons, func(season int) bool {
		return !h.library.complete(partKey{h.mediaType, version, season}, h.anyFile)
	})
}

// seasonsThere returns the seasons of a choice that are there in every version
// chosen.
func (h holdings) seasonsThere(c choice) []int {
	return slices.DeleteFunc(slices.Clone(c.seasons), func(season int) bool {
		return slices.ContainsFunc(c.versions, func(v string) bool { return !h.has(v, []int{season}) })
	})
}

const (
	inLibrary   = "Already in your library"
	isRequested = "Already requested"
)

// season says why a season cannot be asked for in these versions, or returns
// "". A request in one of them is enough; the library has to have them all.
func (h holdings) season(versions []string, number int) string {
	if slices.ContainsFunc(versions, func(v string) bool {
		return h.taken[partKey{h.mediaType, v, number}] || number > 0 && h.taken[partKey{h.mediaType, v, arr.WholeTitle}]
	}) {
		return isRequested
	}
	if len(versions) > 0 && !slices.ContainsFunc(versions, func(v string) bool { return !h.has(v, []int{number}) }) {
		return inLibrary
	}
	return ""
}

// version says why nothing of a title can be asked for in a version, or
// returns "". A list of the seasons decides, because a request for the whole
// series leaves out the specials. Without one, seasons that are in the library
// close nothing.
func (h holdings) version(version string, listed []*pluginv1.RequestTitleSeason) string {
	switch {
	case len(listed) == 0 && h.taken[partKey{h.mediaType, version, arr.WholeTitle}]:
		return isRequested
	case h.mediaType == movie && h.has(version, nil):
		return inLibrary
	}
	reason := ""
	for _, season := range listed {
		covered := h.season([]string{version}, int(season.GetNumber()))
		if covered == "" {
			return ""
		}
		if reason != isRequested {
			reason = covered
		}
	}
	return reason
}

const askForOthers = " Request the other seasons instead."

// conflict says what of a choice is requested already, or returns "".
func conflict(title *pluginv1.RequestTitle, versions []string, seasons []int, taken map[partKey]bool) string {
	for _, version := range versions {
		key := partKey{title.GetMediaType(), version, arr.WholeTitle}
		in := ""
		if version == uhd {
			in = " in 4K"
		}
		if taken[key] && !slices.Equal(seasons, []int{0}) { // a whole series leaves out the specials
			if title.GetMediaType() == series && len(seasons) > 0 {
				return "The whole series " + quoted(title) + " is already requested" + in + "."
			}
			return quoted(title) + " is already requested" + in + "."
		}
		var overlap []int
		for other := range taken {
			if other.version == version && other.season != arr.WholeTitle &&
				(len(seasons) == 0 && other.season > 0 || slices.Contains(seasons, other.season)) {
				overlap = append(overlap, other.season)
			}
		}
		if len(overlap) > 0 {
			words := seasonWords(overlap)
			verb := plural(len(overlap), " is", " are")
			if len(overlap) == 1 && overlap[0] == 0 {
				verb = " are"
			}
			return strings.ToUpper(words[:1]) + words[1:] + " of " + quoted(title) + verb + " already requested" + in + "." + askForOthers
		}
	}
	return ""
}

func alreadyAvailable(title *pluginv1.RequestTitle, versions []string, seasons []int) string {
	what := quoted(title)
	if len(seasons) > 0 {
		words := seasonWords(seasons)
		what = strings.ToUpper(words[:1]) + words[1:] + " of " + what
	}
	if slices.Equal(versions, []string{uhd}) {
		return what + " " + isAre(seasons) + " already in your library in 4K."
	}
	return what + " " + isAre(seasons) + " already in your library."
}

func isAre(seasons []int) string {
	if len(seasons) > 1 || slices.Equal(seasons, []int{0}) {
		return "are"
	}
	return "is"
}

// refuseTaken answers a preview when nothing is left to ask for.
func refuseTaken(title *pluginv1.RequestTitle, offered []string, seasons []int, held holdings) *pluginv1.RequestActionResponse {
	missing := slices.DeleteFunc(slices.Clone(offered), func(v string) bool { return held.has(v, seasons) })
	if message := conflict(title, missing, seasons, held.taken); message != "" {
		return refuse(requestsystem.RefusedRequested, strings.TrimSuffix(message, askForOthers))
	}
	return refuse(requestsystem.RefusedAvailable, alreadyAvailable(title, []string{standard}, seasons))
}

// allowedVersions leaves out 4K for a person who may not have it.
func allowedVersions(viewer *pluginv1.RequestViewer, offered []string) []string {
	return slices.DeleteFunc(slices.Clone(offered), func(version string) bool {
		return version == uhd && !holds(viewer, requestsystem.Permission4K)
	})
}

// createForm asks for the seasons, and for the version when the person has a
// choice. It returns nil when every allowed version is there or requested
// already.
func createForm(req *pluginv1.RequestActionRequest, allowed []string, chosen choice, held holdings) *pluginv1.RequestForm {
	title := req.GetTitle()
	fixed := len(req.GetSeasons()) > 0
	var listed []*pluginv1.RequestTitleSeason
	if !fixed {
		listed = listedSeasons(req)
	}
	form := &pluginv1.RequestForm{Title: clip("Request "+quoted(title), requestsystem.MaxLabelRunes), SubmitLabel: "Request"}
	var free []string
	var options []*pluginv1.RequestFieldOption
	for _, version := range allowed {
		option := &pluginv1.RequestFieldOption{Value: version, Label: versionName(version)}
		switch {
		case !fixed:
			option.DisabledReason = held.version(version, listed)
		case held.has(version, chosen.seasons):
			option.DisabledReason = inLibrary
		case conflict(title, []string{version}, chosen.seasons, held.taken) != "":
			option.DisabledReason = isRequested
		}
		if version == uhd {
			option.Permission = requestsystem.Permission4K
		}
		if option.DisabledReason == "" {
			free = append(free, version)
		}
		options = append(options, option)
	}
	if len(free) == 0 {
		return nil
	}
	selected := free[:1]
	if chosen.versionsGiven {
		selected = slices.DeleteFunc(slices.Clone(chosen.versions), func(v string) bool { return !slices.Contains(free, v) })
	}
	if len(allowed) > 1 {
		form.Fields = append(form.Fields, &pluginv1.RequestField{
			Id: fieldVersions, Type: "multiselect", Label: "Version", Required: true, Options: options, DefaultValue: listValue(selected),
			// Another version can have other seasons left to ask for.
			Reloads: slices.ContainsFunc(listed, func(s *pluginv1.RequestTitleSeason) bool {
				number := int(s.GetNumber())
				return held.season([]string{standard}, number) != held.season([]string{uhd}, number)
			}),
		})
	}
	if title.GetMediaType() != series || fixed {
		return form
	}
	field, none := seasonText(chosen.seasons), "Leave empty for the whole series. "
	if len(listed) > 0 {
		field, none = seasonPicker(listed, selected, chosen.seasons, held), "Leave unselected to request the whole series (without specials)."
	}
	field.Help = none + field.Help
	form.Fields = append(form.Fields, field)
	return form
}

func seasonText(chosen []int) *pluginv1.RequestField {
	field := &pluginv1.RequestField{
		Id: fieldSeasons, Type: "text", Label: "Seasons",
		Help: seasonsHint + " Use 0 for specials.",
	}
	if len(chosen) > 0 {
		field.DefaultValue = structpb.NewStringValue(strings.Join(numbers(chosen), ", "))
	}
	return field
}

// seasonPicker lists the seasons of a series and marks those that the versions
// have no use for.
func seasonPicker(listed []*pluginv1.RequestTitleSeason, versions []string, chosen []int, held holdings) *pluginv1.RequestField {
	field := &pluginv1.RequestField{Id: fieldSeasons, Type: "multiselect", Label: "Seasons"}
	var preselected []string
	for _, season := range listed {
		number := int(season.GetNumber())
		label := fmt.Sprintf("Season %d", number)
		if number == 0 {
			label = "Specials"
		}
		if count := season.GetEpisodeCount(); count > 0 {
			label += fmt.Sprintf(" (%d %s)", count, plural(int(count), "episode", "episodes"))
		}
		option := &pluginv1.RequestFieldOption{Value: strconv.Itoa(number), Label: label, DisabledReason: held.season(versions, number)}
		field.Options = append(field.Options, option)
		if option.DisabledReason == "" && slices.Contains(chosen, number) {
			preselected = append(preselected, option.Value)
		}
	}
	if len(preselected) > 0 {
		field.DefaultValue = listValue(preselected)
	}
	return field
}

func numbers(seasons []int) []string {
	out := make([]string, len(seasons))
	for i, n := range seasons {
		out[i] = strconv.Itoa(n)
	}
	return out
}

func declineForm(title *pluginv1.RequestTitle) *pluginv1.RequestForm {
	return &pluginv1.RequestForm{
		Title: clip("Decline "+quoted(title), requestsystem.MaxLabelRunes), SubmitLabel: "Decline",
		Fields: []*pluginv1.RequestField{{Id: fieldReason, Type: "text", Label: "Reason", Help: "Shown to the requester."}},
	}
}

func listValue(values []string) *structpb.Value {
	list := &structpb.ListValue{}
	for _, value := range values {
		list.Values = append(list.Values, structpb.NewStringValue(value))
	}
	return structpb.NewListValue(list)
}

func grant(viewer *pluginv1.RequestViewer, key string) pluginv1.RequestPermissionLevel {
	for _, grant := range viewer.GetGrants() {
		if grant.GetKey() == key {
			return grant.GetLevel()
		}
	}
	return pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_OFF
}

func holds(viewer *pluginv1.RequestViewer, key string) bool {
	return grant(viewer, key) >= pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
}

func needsApproval(viewer *pluginv1.RequestViewer, with4K bool) bool {
	const approval = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	return grant(viewer, requestsystem.PermissionRequest) == approval || with4K && grant(viewer, requestsystem.Permission4K) == approval
}

// identified reports whether Radarr or Sonarr can find the title.
func identified(title *pluginv1.RequestTitle) bool {
	tmdb, tvdb := number(title, "tmdb"), number(title, "tvdb")
	if title.GetMediaType() == movie {
		return tmdb > 0
	}
	return tmdb > 0 || tvdb > 0
}

func number(title *pluginv1.RequestTitle, provider string) int {
	n, err := strconv.Atoi(title.GetExternalIds()[provider])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func plainKind(mediaType string) string {
	if mediaType == movie {
		return "Movies"
	}
	return "Series"
}

func refuse(code, message string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{
		Refused: &pluginv1.RequestRefused{Code: code, Message: clipText(message)},
	}}
}

func stale(id string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Stale{Stale: &pluginv1.RequestStale{RecordId: id}}}
}

func finished(record *pluginv1.RequestRecord, message string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{
		Done: &pluginv1.RequestDone{RecordIds: []string{record.GetId()}, Message: message},
	}}
}

// refuseProblem puts the host's reason into a sentence.
func refuseProblem(problem *pluginv1.RequestCommitProblem, title *pluginv1.RequestTitle) *pluginv1.RequestActionResponse {
	in4K := problem.GetPermission() == requestsystem.Permission4K
	switch problem.GetCode() {
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE:
		return stale(problem.GetRecordId())
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE:
		return refuse(requestsystem.RefusedRequested, quoted(title)+" is already requested.")
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT:
		if in4K {
			return refuse("limit", "You have no 4K requests left for now.")
		}
		return refuse("limit", "You have no requests left for now.")
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
		if in4K {
			return refuse("not_allowed", "You do not have permission to request 4K.")
		}
		return refuse("not_allowed", "You do not have permission to do this.")
	}
	return refuse("approval", "This request is still waiting for approval.")
}
