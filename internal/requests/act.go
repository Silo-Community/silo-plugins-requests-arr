package requests

import (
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
	return s.change(ctx, host, req)
}

func (s *Server) create(ctx context.Context, host Host, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	title := req.GetTitle()
	mediaType := title.GetMediaType()
	if mediaType != movie && mediaType != series {
		return refuse("unsupported", "Only movies and series can be requested."), nil
	}
	current := s.current()
	offered := current.versions(mediaType)
	if len(offered) == 0 {
		return refuse("not_set_up", plainKind(mediaType)+" can not be requested yet. An administrator has to set up "+arr.KindLabel(slotFor(mediaType, standard).kind)+"."), nil
	}
	if !identified(title) {
		return refuse("unknown_title", "Silo does not know this title well enough to request it."), nil
	}

	choice, invalid := readChoice(req, offered)
	if invalid != nil && !req.GetPreview() {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Invalid{Invalid: &pluginv1.RequestInvalid{FieldErrors: invalid}}}, nil
	}
	there, err := s.alreadyThere(ctx, host, req, offered, choice.seasons)
	if err != nil {
		return nil, err
	}
	taken, err := requestedParts(ctx, host, title)
	if err != nil {
		return nil, err
	}
	// Nobody has to choose what there is no choice in.
	if req.GetPreview() || req.GetInteractive() && len(offered) > 1 && !choice.versionsGiven {
		form := createForm(req, offered, choice, there, taken)
		if form == nil {
			return refuseTaken(title, offered, choice.seasons, there, taken), nil
		}
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: form}}, nil
	}

	versions := slices.DeleteFunc(slices.Clone(choice.versions), func(v string) bool { return there[v] })
	if len(versions) == 0 {
		return refuse("available", alreadyAvailable(title, choice.versions, choice.seasons)), nil
	}
	if message := conflict(title, versions, choice.seasons, taken); message != "" {
		return refuse("already_requested", message), nil
	}

	data := newData(req.GetOrigin(), versions, choice.seasons)
	record := &pluginv1.RequestRecord{Title: title, DueAt: timestamppb.New(s.now())}
	for _, season := range choice.seasons {
		record.Seasons = append(record.Seasons, int32(season)) //nolint:gosec // readChoice bounds it
	}
	// Silo decides whether it needs approval. The guess only saves a try.
	pending := needsApproval(req.GetViewer(), slices.Contains(versions, uhd))
	records, problem, err := s.commitNew(ctx, host, data, record, pending, req.GetActToken())
	if err == nil && problem.GetCode() == pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL {
		records, problem, err = s.commitNew(ctx, host, data, record, true, req.GetActToken())
	}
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

func (s *Server) commitNew(ctx context.Context, host Host, data *recordData, record *pluginv1.RequestRecord, pending bool, token string) ([]*pluginv1.RequestRecord, *pluginv1.RequestCommitProblem, error) {
	if err := data.render(record, pending); err != nil {
		return nil, nil, err
	}
	return host.Commit(ctx, []*pluginv1.RequestRecordWrite{{Write: &pluginv1.RequestRecordWrite_Create{Create: record}}}, token)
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

	pending := false
	message := ""
	switch req.GetKind() {
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE:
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
		data.again()
		pending = record.GetApproval() == pendingApproval
		message = "Trying again."
	default:
		return refuse("unsupported", "This plugin does not know that action."), nil
	}
	if req.GetPreview() {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: &pluginv1.RequestForm{Title: quoted(record.GetTitle())}}}, nil
	}

	record.DueAt = timestamppb.New(s.now())
	if req.GetKind() == pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL {
		record.DueAt = nil
	}
	if err := data.render(record, pending); err != nil {
		return nil, err
	}
	written, problem, err := host.Commit(ctx, update(record), req.GetActToken())
	if err == nil && problem.GetCode() == pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL && data.End == nil {
		// Opened again, it has to be approved again.
		if err := data.render(record, true); err != nil {
			return nil, err
		}
		message = "Sent for approval."
		written, problem, err = host.Commit(ctx, update(record), req.GetActToken())
	}
	if err != nil {
		return nil, err
	}
	switch problem.GetCode() {
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED:
		return finished(written[0], message), nil
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
		if problem.GetPermission() != requestsystem.PermissionApprove {
			return refuse("requester_not_allowed", "The person who asked may not request this any more."), nil
		}
	}
	return refuseProblem(problem, record.GetTitle()), nil
}

// choice is what a person asked for.
type choice struct {
	versions      []string
	versionsGiven bool
	seasons       []int // none for the whole series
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
				invalid[fieldVersions] = versionName(version) + " can not be requested."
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
		for _, season := range req.GetSeasons() {
			out.seasons = append(out.seasons, int(season))
		}
		if given, ok := values[fieldSeasons]; ok {
			seasons, err := parseSeasons(stringsOf(given))
			if err != nil {
				invalid[fieldSeasons] = err.Error()
			}
			out.seasons = seasons
		}
		slices.Sort(out.seasons)
		out.seasons = slices.Compact(out.seasons)
		if limit := maxSeasons / max(len(out.versions), 1); len(out.seasons) > limit {
			invalid[fieldSeasons] = fmt.Sprintf("Ask for at most %d seasons at a time, or for the whole series.", limit)
		}
	}
	if len(invalid) == 0 {
		return out, nil
	}
	return out, invalid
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

var seasonRange = regexp.MustCompile(`^(\d{1,5})(?:-(\d{1,5}))?$`)

// parseSeasons reads "1, 3-5". Nothing means the whole series.
func parseSeasons(texts []string) ([]int, error) {
	var out []int
	for _, text := range texts {
		text = strings.NewReplacer("–", "-", " -", "-", "- ", "-").Replace(text)
		for _, word := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
			match := seasonRange.FindStringSubmatch(word)
			if match == nil {
				return nil, errors.New("Enter season numbers, such as 1, 3-5.")
			}
			first, _ := strconv.Atoi(match[1])
			last := first
			if match[2] != "" {
				last, _ = strconv.Atoi(match[2])
			}
			if last < first || last-first > maxSeasons {
				return nil, fmt.Errorf("Ask for at most %d seasons at a time, or for the whole series.", maxSeasons)
			}
			for n := first; n <= last; n++ {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// alreadyThere returns the versions of what was asked for that this person
// already has.
func (s *Server) alreadyThere(ctx context.Context, host Host, req *pluginv1.RequestActionRequest, versions []string, seasons []int) (map[string]bool, error) {
	viewer := req.GetViewer()
	facts, err := host.LibraryFactsFor(ctx, viewer.GetAccountId(), viewer.GetProfileId(), []*pluginv1.RequestTitle{req.GetTitle()})
	if err != nil {
		return nil, err
	}
	if len(facts) != 1 {
		return nil, errors.New("the library did not answer for the title")
	}
	if len(seasons) == 0 {
		seasons = []int{arr.WholeTitle}
	}
	library := newShelf(facts[0], s.now())
	out := map[string]bool{}
	for _, version := range versions {
		out[version] = !slices.ContainsFunc(seasons, func(season int) bool {
			return !library.complete(partKey{req.GetTitle().GetMediaType(), version, season}, len(versions) == 1)
		})
	}
	return out, nil
}

// requestedParts returns the parts of a title that open requests ask for.
func requestedParts(ctx context.Context, host Host, title *pluginv1.RequestTitle) (map[partKey]bool, error) {
	records, err := host.FindRecordsByTitle(ctx, title, true)
	if err != nil {
		return nil, err
	}
	out := map[partKey]bool{}
	for _, record := range records {
		data, err := decodeData(record)
		if err != nil {
			return nil, err
		}
		for _, o := range data.Orders {
			for _, p := range o.Parts {
				if p.State == open {
					out[partKey{title.GetMediaType(), o.Version, p.Season}] = true
				}
			}
		}
	}
	return out, nil
}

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
			return strings.ToUpper(words[:1]) + words[1:] + " of " + quoted(title) + verb + " already requested" + in + ". Ask for the other seasons by number."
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
func refuseTaken(title *pluginv1.RequestTitle, offered []string, seasons []int, there map[string]bool, taken map[partKey]bool) *pluginv1.RequestActionResponse {
	missing := slices.DeleteFunc(slices.Clone(offered), func(v string) bool { return there[v] })
	if message := conflict(title, missing, seasons, taken); message != "" {
		return refuse("already_requested", message)
	}
	return refuse("available", alreadyAvailable(title, []string{standard}, seasons))
}

// createForm asks for the version and the seasons. It returns nil when every
// version is there or requested already.
func createForm(req *pluginv1.RequestActionRequest, offered []string, chosen choice, there map[string]bool, taken map[partKey]bool) *pluginv1.RequestForm {
	title := req.GetTitle()
	form := &pluginv1.RequestForm{Title: clip("Request "+quoted(title), requestsystem.MaxLabelRunes), SubmitLabel: "Request"}
	// Seasons can still change in the form, so only a movie is settled here.
	settled := func(version string) string {
		switch {
		case there[version] && title.GetMediaType() == movie:
			return "Already in your library"
		case taken[partKey{title.GetMediaType(), version, arr.WholeTitle}]:
			return "Already requested"
		}
		return ""
	}
	var free []string
	var options []*pluginv1.RequestFieldOption
	for _, version := range offered {
		if version == uhd && !holds(req.GetViewer(), requestsystem.Permission4K) {
			continue
		}
		option := &pluginv1.RequestFieldOption{Value: version, Label: versionName(version), DisabledReason: settled(version)}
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
	if len(offered) > 1 {
		selected := free[:1]
		if chosen.versionsGiven {
			selected = slices.DeleteFunc(slices.Clone(chosen.versions), func(v string) bool { return !slices.Contains(free, v) })
		}
		form.Fields = append(form.Fields, &pluginv1.RequestField{
			Id: fieldVersions, Type: "multiselect", Label: "Version", Required: true, Options: options, DefaultValue: listValue(selected),
		})
	}
	if title.GetMediaType() == series {
		field := &pluginv1.RequestField{
			Id: fieldSeasons, Type: "text", Label: "Seasons",
			Help: "Leave empty for the whole series, or enter numbers such as 1, 3-5. The specials are season 0.",
		}
		if len(chosen.seasons) > 0 {
			numbers := make([]string, len(chosen.seasons))
			for i, n := range chosen.seasons {
				numbers[i] = strconv.Itoa(n)
			}
			field.DefaultValue = structpb.NewStringValue(strings.Join(numbers, ", "))
		}
		form.Fields = append(form.Fields, field)
	}
	return form
}

func declineForm(title *pluginv1.RequestTitle) *pluginv1.RequestForm {
	return &pluginv1.RequestForm{
		Title: clip("Decline "+quoted(title), requestsystem.MaxLabelRunes), SubmitLabel: "Decline",
		Fields: []*pluginv1.RequestField{{Id: fieldReason, Type: "text", Label: "Reason", Help: "The person who asked can read it."}},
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
		return refuse("already_requested", quoted(title)+" is already requested.")
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT:
		if in4K {
			return refuse("limit", "You have no 4K requests left for now.")
		}
		return refuse("limit", "You have no requests left for now.")
	case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
		if in4K {
			return refuse("not_allowed", "You may not request 4K.")
		}
		return refuse("not_allowed", "You may not do this.")
	}
	return refuse("approval", "This request still waits for approval.")
}
