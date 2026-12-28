package requests

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

const (
	needsAsking = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	allowed     = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED

	kindCreate  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	kindApprove = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	kindDecline = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	kindCancel  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	kindRetry   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY
)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type person struct{ account, profile string }

var (
	alice = person{"1", "alice"}
	bob   = person{"2", "bob"}
	boss  = person{"9", "boss"}
)

// fakeHost is Silo's side of request_system.v1 in memory. It enforces the
// rules of docs/request-system.md and of Silo's record store, and fails the
// test on a write no host would take.
type fakeHost struct {
	t     testing.TB
	clock *clock

	mu      sync.Mutex
	records map[string]*hostRecord
	names   int
	grants  map[person]map[string]pluginv1.RequestPermissionLevel
	limits  map[person]map[string]int // requests left, by permission
	library map[string]*pluginv1.LibraryTitleFacts
	hidden  map[person]bool                        // sees nothing of the library
	visible map[person]*pluginv1.LibraryTitleFacts // sees only part of a title
	told    []string                               // "audience kind: text", once per dedupe key
	keys    map[string]bool
	call    *hostCall
	// fuse is asked before and after every commit. An error from the first
	// stops the commit, one from the second loses the answer.
	before, after func() error
	commits       int
	dead          bool // the plugin's process is gone: nothing reaches Silo
}

var errDead = errors.New("the process is gone")

type hostRecord struct {
	*pluginv1.RequestRecord
	approved []string
	decided  int64
	started  bool
	claim    int64 // due time of the delivery under way, in microseconds
}

// hostCall is the Act call being answered.
type hostCall struct {
	token     string
	person    person
	kind      pluginv1.RequestActionKind
	recordID  string
	revision  int64
	title     *pluginv1.RequestTitle
	digest    [32]byte
	committed []string
}

func newHost(t testing.TB, clock *clock) *fakeHost {
	return &fakeHost{
		t: t, clock: clock, records: map[string]*hostRecord{}, library: map[string]*pluginv1.LibraryTitleFacts{},
		keys: map[string]bool{}, hidden: map[person]bool{}, limits: map[person]map[string]int{},
		grants: map[person]map[string]pluginv1.RequestPermissionLevel{
			alice: {"request": allowed, "request.4k": allowed},
			bob:   {"request": allowed, "request.4k": allowed},
			boss:  {"request": allowed, "request.4k": allowed, "request.approve": allowed},
		},
	}
}

func hostKeys(title *pluginv1.RequestTitle) []string {
	var out []string
	for provider, id := range title.GetExternalIds() {
		out = append(out, title.GetMediaType()+":"+provider+":"+id)
	}
	return out
}

func sameTitle(a, b *pluginv1.RequestTitle) bool {
	return slices.ContainsFunc(hostKeys(a), func(key string) bool { return slices.Contains(hostKeys(b), key) })
}

func (h *fakeHost) GetRecords(_ context.Context, ids []string) ([]*pluginv1.RequestRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dead {
		return nil, errDead
	}
	var out []*pluginv1.RequestRecord
	for _, id := range ids {
		if record := h.records[id]; record != nil {
			out = append(out, proto.CloneOf(record.RequestRecord))
		}
	}
	return out, nil
}

func (h *fakeHost) FindRecordsByTitle(_ context.Context, title *pluginv1.RequestTitle, openOnly bool) ([]*pluginv1.RequestRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dead {
		return nil, errDead
	}
	var out []*pluginv1.RequestRecord
	for _, record := range h.records {
		if sameTitle(record.Title, title) && (!openOnly || requestsystem.OpenPhase(record.Phase)) {
			out = append(out, proto.CloneOf(record.RequestRecord))
		}
	}
	slices.SortFunc(out, func(a, b *pluginv1.RequestRecord) int { return strings.Compare(b.Id, a.Id) })
	return out, nil
}

func (h *fakeHost) facts(titles []*pluginv1.RequestTitle, hide bool) []*pluginv1.LibraryTitleFacts {
	out := make([]*pluginv1.LibraryTitleFacts, len(titles))
	for i, title := range titles {
		out[i] = &pluginv1.LibraryTitleFacts{}
		for _, key := range hostKeys(title) {
			if facts := h.library[key]; facts != nil && !hide {
				out[i] = proto.CloneOf(facts)
			}
		}
	}
	return out
}

func (h *fakeHost) LibraryFacts(_ context.Context, titles []*pluginv1.RequestTitle) ([]*pluginv1.LibraryTitleFacts, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.facts(titles, false), nil
}

func (h *fakeHost) LibraryFactsFor(_ context.Context, account, profile string, titles []*pluginv1.RequestTitle) ([]*pluginv1.LibraryTitleFacts, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	viewer := person{account, profile}
	if facts := h.visible[viewer]; facts != nil && len(titles) == 1 {
		return []*pluginv1.LibraryTitleFacts{proto.CloneOf(facts)}, nil
	}
	return h.facts(titles, h.hidden[viewer]), nil
}

func (h *fakeHost) Notify(_ context.Context, req *pluginv1.NotifyRequestRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dead {
		return errDead
	}
	if err := requestsystem.ValidateNotification(req); err != nil {
		h.t.Errorf("invalid notification: %v", err)
	}
	if h.records[req.GetRecordId()] == nil {
		return errors.New("no such record")
	}
	if key := req.GetRecordId() + "|" + req.GetDedupeKey(); !h.keys[key] {
		h.keys[key] = true
		h.told = append(h.told, req.GetAudience()+" "+req.GetKind()+": "+req.GetText())
	}
	return nil
}

func (h *fakeHost) Commit(_ context.Context, writes []*pluginv1.RequestRecordWrite, token string) ([]*pluginv1.RequestRecord, *pluginv1.RequestCommitProblem, error) {
	if h.before != nil {
		if err := h.before(); err != nil {
			return nil, nil, err
		}
	}
	records, problem, err := h.commit(writes, token)
	if err == nil && h.after != nil {
		if err := h.after(); err != nil {
			return nil, nil, err
		}
	}
	return records, problem, err
}

type refused struct{ *pluginv1.RequestCommitProblem }

func (refused) Error() string { return "refused" }

func deny(code pluginv1.RequestCommitProblemCode, id, permission string) error {
	return refused{&pluginv1.RequestCommitProblem{Code: code, RecordId: id, Permission: permission}}
}

const (
	problemStale      = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE
	problemDuplicate  = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_DUPLICATE
	problemPermission = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION
	problemLimit      = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_LIMIT
	problemApproval   = pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL
)

func (h *fakeHost) commit(writes []*pluginv1.RequestRecordWrite, token string) ([]*pluginv1.RequestRecord, *pluginv1.RequestCommitProblem, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&pluginv1.CommitRequestRecordsRequest{Writes: writes, ActToken: token})
	digest := sha256.Sum256(raw)
	if token != "" {
		if h.call == nil || h.call.token != token {
			return nil, nil, errors.New("the act token belongs to no action being answered")
		}
		if h.call.committed != nil {
			if h.call.digest != digest {
				return nil, nil, errors.New("the action already has its commit")
			}
			var out []*pluginv1.RequestRecord
			for _, id := range h.call.committed {
				out = append(out, proto.CloneOf(h.records[id].RequestRecord))
			}
			return out, nil, nil
		}
	}
	next := map[string]*hostRecord{}
	var ids []string
	for _, write := range writes {
		if err := requestsystem.ValidateRecordWrite(write); err != nil {
			h.t.Errorf("invalid write: %v", err)
			return nil, nil, err
		}
		var record *hostRecord
		var err error
		if create := write.GetCreate(); create != nil {
			record, err = h.create(create, token)
		} else {
			record, err = h.update(write.GetUpdate(), token)
		}
		if err != nil {
			if problem, ok := errors.AsType[refused](err); ok {
				return nil, problem.RequestCommitProblem, nil
			}
			h.t.Errorf("the host does not take this write: %v", err)
			return nil, nil, err
		}
		next[record.Id] = record
		ids = append(ids, record.Id)
	}
	var out []*pluginv1.RequestRecord
	for _, id := range ids {
		h.records[id] = next[id]
		out = append(out, proto.CloneOf(next[id].RequestRecord))
	}
	if token != "" {
		h.call.digest, h.call.committed = digest, ids
	}
	h.commits++
	return out, nil, nil
}

func delivered(phase pluginv1.RequestPhase) bool {
	return phase == working || phase == done || phase == removed
}

func (h *fakeHost) create(write *pluginv1.RequestRecord, token string) (*hostRecord, error) {
	if token == "" || h.call.kind != kindCreate {
		return nil, errors.New("only a create action creates")
	}
	if !sameTitle(write.Title, h.call.title) {
		return nil, errors.New("the title is not the action's")
	}
	h.names++
	record := &hostRecord{RequestRecord: proto.CloneOf(write), decided: 1}
	record.Id, record.Revision = fmt.Sprintf("r%03d", h.names), 1
	record.AccountId, record.ProfileId = h.call.person.account, h.call.person.profile
	record.Approval = pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED
	record.Permissions = withRequest(record.Permissions)
	if err := h.access(record, record.Permissions); err != nil {
		return nil, err
	}
	if record.Approval == pendingApproval && delivered(record.Phase) {
		return nil, deny(problemApproval, "", "")
	}
	for _, key := range record.Permissions {
		if left, limited := h.limits[h.call.person][key]; limited {
			if left <= 0 {
				return nil, deny(problemLimit, "", key)
			}
			defer func() { h.limits[h.call.person][key]-- }()
		}
	}
	record.started = delivered(record.Phase)
	return record, h.finish(record)
}

func withRequest(permissions []string) []string {
	out := append([]string{"request"}, permissions...)
	slices.Sort(out)
	return slices.Compact(out)
}

// access checks what the requester holds now.
func (h *fakeHost) access(record *hostRecord, mustHold []string) error {
	grants := h.grants[person{record.AccountId, record.ProfileId}]
	for _, key := range mustHold {
		if grants[key] < needsAsking {
			return deny(problemPermission, record.Id, key)
		}
	}
	for _, key := range record.Permissions {
		if grants[key] == needsAsking && !slices.Contains(record.approved, key) && record.Approval != pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED {
			record.Approval = pendingApproval
		}
	}
	return nil
}

func (h *fakeHost) update(write *pluginv1.RequestRecord, token string) (*hostRecord, error) {
	old := h.records[write.Id]
	if old == nil || old.Revision != write.Revision {
		return nil, deny(problemStale, write.Id, "")
	}
	if !proto.Equal(write.Title, old.Title) || !slices.Equal(write.Seasons, old.Seasons) {
		return nil, errors.New("title and seasons are fixed")
	}
	if (old.Phase == done || old.Phase == removed) && write.Phase != done && write.Phase != removed {
		return nil, errors.New("a delivered request stays done or removed")
	}
	next := &hostRecord{RequestRecord: proto.CloneOf(write), approved: old.approved, decided: old.decided, claim: old.claim}
	next.Permissions = withRequest(next.Permissions)
	next.Approval, next.CreatedAt = old.Approval, old.CreatedAt
	next.Revision++

	var kind pluginv1.RequestActionKind
	if token != "" && h.call.recordID == old.Id {
		kind = h.call.kind
	}
	approves := kind == kindApprove && next.Phase != ended
	declines := kind == kindDecline && next.Phase == ended
	reopens := old.Phase == ended && next.Phase != ended
	if reopens && !approves && kind != kindRetry {
		return nil, errors.New("only a person can open an ended request again")
	}
	if approves || declines || reopens {
		if h.call.revision < old.decided {
			return nil, deny(problemStale, old.Id, "")
		}
	}
	if (approves || declines) && h.grants[h.call.person]["request.approve"] != allowed {
		return nil, deny(problemPermission, old.Id, "request.approve")
	}
	if approves {
		next.Approval, next.approved = pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED, old.Permissions
	}
	if declines {
		next.Approval, next.approved = pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED, nil
	}

	started := old.started && old.Approval != pendingApproval && next.Phase != waiting && next.Phase != ended
	next.started = started || delivered(next.Phase)
	var mustHold []string
	if reopens || approves || next.started && !started {
		mustHold = next.Permissions
	}
	if len(mustHold) > 0 || !started && next.Phase != ended {
		if err := h.access(next, mustHold); err != nil {
			return nil, err
		}
	}
	if next.Approval == pendingApproval && delivered(next.Phase) {
		return nil, deny(problemApproval, old.Id, "")
	}
	if next.Approval != old.Approval || (old.Phase == ended) != (next.Phase == ended) {
		next.decided = next.Revision
	}
	return next, h.finish(next)
}

func (h *fakeHost) finish(record *hostRecord) error {
	record.UpdatedAt = timestamppb.New(h.clock.now())
	if record.DueAt != nil {
		record.DueAt = timestamppb.New(record.DueAt.AsTime().Truncate(time.Microsecond))
	}
	if old := h.records[record.Id]; old == nil || micros(old.DueAt) != micros(record.DueAt) {
		record.claim = 0
	}
	if !requestsystem.OpenPhase(record.Phase) {
		return nil
	}
	for id, other := range h.records {
		if id == record.Id || !requestsystem.OpenPhase(other.Phase) {
			continue
		}
		if slices.ContainsFunc(record.UniqueKeys, func(key string) bool { return slices.Contains(other.UniqueKeys, key) }) {
			return deny(problemDuplicate, id, "")
		}
	}
	return nil
}

func micros(at *timestamppb.Timestamp) int64 {
	if at == nil {
		return 0
	}
	return at.AsTime().UnixMicro()
}

// world is a plugin with its host and services.
type world struct {
	t       testing.TB
	clock   *clock
	host    *fakeHost
	plugin  *Server
	config  settings
	radarr  *arrtest.Radarr
	radarr4 *arrtest.Radarr
	sonarr  *arrtest.Sonarr
	sonarr4 *arrtest.Sonarr
	more    []*arrtest.Service // servers only rules send titles to
	events  int
}

var (
	start   = time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	dune    = &pluginv1.RequestTitle{MediaType: movie, ExternalIds: map[string]string{"tmdb": "438631"}, Name: "Dune", Year: 2021}
	arcane  = &pluginv1.RequestTitle{MediaType: series, ExternalIds: map[string]string{"tmdb": "94605", "tvdb": "371028"}, Name: "Arcane", Year: 2021}
	duneTV  = arrtest.Movie{TMDBID: 438631, Title: "Dune", Release: start.AddDate(-1, 0, 0)}
	arcTVDB = 371028
)

// arcaneIn is the series as a service knows it: two seasons of three episodes
// that aired, and a third that starts in a month.
func arcaneIn() arrtest.Series {
	return arrtest.Series{TVDBID: arcTVDB, TMDBID: 94605, Title: "Arcane", Episodes: slices.Concat(
		arrtest.Weekly(1, 3, start.AddDate(-2, 0, 0)), arrtest.Weekly(2, 3, start.AddDate(-1, 0, 0)), arrtest.Weekly(3, 3, start.AddDate(0, 1, 0)),
	)}
}

// newWorld starts a plugin with all four services set up.
func newWorld(t testing.TB) *world {
	w := &world{t: t, clock: &clock{at: start}}
	w.host = newHost(t, w.clock)
	w.radarr = arrtest.NewRadarr(t, w.clock.now, duneTV)
	w.radarr4 = arrtest.NewRadarr(t, w.clock.now, duneTV)
	w.sonarr = arrtest.NewSonarr(t, w.clock.now, arcaneIn())
	w.sonarr4 = arrtest.NewSonarr(t, w.clock.now, arcaneIn())
	set := func(url string, profile int) *service {
		s := newService()
		s.URL, s.APIKey, s.RootFolder, s.QualityProfileID = url, arrtest.Key, arrtest.Folder, profile
		return &s
	}
	w.config = settings{
		"radarr": set(w.radarr.URL, arrtest.ProfileHD), "radarr_4k": set(w.radarr4.URL, arrtest.ProfileUHD),
		"sonarr": set(w.sonarr.URL, arrtest.ProfileHD), "sonarr_4k": set(w.sonarr4.URL, arrtest.ProfileUHD),
	}
	w.restart()
	return w
}

// configure changes the settings the way an administrator does.
func (w *world) configure(change func(settings)) {
	next := settings{}
	for key, s := range w.config {
		copied := *s
		next[key] = &copied
	}
	change(next)
	w.config = next
	w.plugin.settings.Store(&next)
}

// services are all servers.
func (w *world) services() []*arrtest.Service {
	return append([]*arrtest.Service{&w.radarr.Service, &w.radarr4.Service, &w.sonarr.Service, &w.sonarr4.Service}, w.more...)
}

// restart replaces the plugin's process.
func (w *world) restart() {
	w.plugin = New(func() Host { return w.host })
	w.plugin.now = w.clock.now
	w.plugin.settings.Store(&w.config)
}

func (w *world) viewer(p person) *pluginv1.RequestViewer {
	viewer := &pluginv1.RequestViewer{AccountId: p.account, ProfileId: p.profile, Vocabulary: 1}
	for key, level := range w.host.grants[p] {
		viewer.Grants = append(viewer.Grants, &pluginv1.RequestGrant{Key: key, Level: level})
	}
	return viewer
}

// act performs an action the way the host does.
func (w *world) act(p person, req *pluginv1.RequestActionRequest) *pluginv1.RequestActionResponse {
	w.t.Helper()
	req.Viewer = w.viewer(p)
	if req.Origin == "" {
		req.Origin = "direct"
	}
	if !req.GetPreview() {
		req.ActToken = "token"
		w.host.call = &hostCall{token: "token", person: p, kind: req.GetKind(), recordID: req.GetRecordId(), revision: req.GetRecordRevision(), title: req.GetTitle()}
		if record := w.host.records[req.GetRecordId()]; record != nil && w.host.call.revision == 0 {
			w.host.call.revision = record.Revision
		}
		defer func() { w.host.call = nil }()
	}
	before := w.host.commits
	resp, err := w.plugin.Act(context.Background(), req)
	if err != nil {
		w.t.Fatalf("Act: %v", err)
	}
	if err := requestsystem.ValidateActionResponse(resp); err != nil {
		w.t.Fatalf("invalid response: %v", err)
	}
	if wrote := w.host.commits > before; wrote != (resp.GetDone() != nil) {
		w.t.Errorf("wrote = %v with the answer %v", wrote, resp)
	}
	return resp
}

func values(pairs ...any) *structpb.Struct {
	m := map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		m[pairs[i].(string)] = pairs[i+1]
	}
	out, err := structpb.NewStruct(m)
	if err != nil {
		panic(err)
	}
	return out
}

func anys(words ...string) []any {
	var out []any
	for _, word := range words {
		out = append(out, word)
	}
	return out
}

// request creates a request and returns its ID.
func (w *world) request(p person, title *pluginv1.RequestTitle, versions []string, seasons ...int32) string {
	w.t.Helper()
	req := &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Seasons: seasons}
	if versions != nil {
		req.Values = values(fieldVersions, anys(versions...))
	}
	resp := w.act(p, req)
	if resp.GetDone() == nil {
		w.t.Fatalf("the request was not made: %v", resp)
	}
	return resp.GetDone().GetRecordIds()[0]
}

func (w *world) do(p person, kind pluginv1.RequestActionKind, id string, pairs ...any) *pluginv1.RequestActionResponse {
	w.t.Helper()
	return w.act(p, &pluginv1.RequestActionRequest{Kind: kind, RecordId: id, Values: values(pairs...)})
}

func (w *world) record(id string) *hostRecord {
	w.t.Helper()
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	if w.host.records[id] == nil {
		w.t.Fatalf("no record %s", id)
	}
	return w.host.records[id]
}

// clientWord is what an app calls a phase that the plugin has no word for.
func clientWord(phase pluginv1.RequestPhase, approval pluginv1.RequestApproval) string {
	switch {
	case phase == waiting && approval == pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING:
		return "Waiting for approval"
	case phase == ended && approval == pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED:
		return "Declined"
	}
	return map[pluginv1.RequestPhase]string{
		waiting: "Waiting", working: "In progress", done: "Available", attention: "Needs attention", ended: "Ended", removed: "Removed",
	}[phase]
}

// shows checks what an app shows of a request.
func (w *world) shows(id string, phase pluginv1.RequestPhase, label string) {
	w.t.Helper()
	r := w.record(id)
	if got := cmp.Or(r.Label, clientWord(r.Phase, r.Approval)); r.Phase != phase || got != label {
		w.t.Errorf("the request shows %v %q (detail %q, reason %q), want %v %q", r.Phase, got, r.Detail, r.Reason, phase, label)
	}
}

// parts returns what an app shows of the parts, as "label: detail".
func (w *world) parts(id string) []string {
	var out []string
	r := w.record(id)
	for _, p := range r.Parts {
		out = append(out, p.Label+": "+cmp.Or(p.Detail, clientWord(p.Phase, r.Approval)))
	}
	return out
}

func (w *world) offers(id string, want ...string) {
	w.t.Helper()
	var got []string
	for _, action := range w.record(id).Actions {
		got = append(got, action.Id)
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("actions = %v, want %v", got, want)
	}
}

func (w *world) handle(events ...*pluginv1.RequestEvent) []string {
	w.t.Helper()
	resp, err := w.plugin.Handle(context.Background(), &pluginv1.HandleRequestEventsRequest{Events: events})
	if err != nil {
		w.t.Fatalf("Handle: %v", err)
	}
	return resp.GetHandledIds()
}

func (w *world) event(event any) *pluginv1.RequestEvent {
	w.events++
	out := &pluginv1.RequestEvent{Id: fmt.Sprintf("e%d", w.events)}
	switch e := event.(type) {
	case *pluginv1.RequestTitle:
		out.Event = &pluginv1.RequestEvent_LibraryChanged{LibraryChanged: e}
	case *pluginv1.RequestRecordRef:
		out.Event = &pluginv1.RequestEvent_RecordDue{RecordDue: e}
	case *pluginv1.RequestPersonRemoved:
		out.Event = &pluginv1.RequestEvent_PersonRemoved{PersonRemoved: e}
	case *pluginv1.RequestWatchlistRemoved:
		out.Event = &pluginv1.RequestEvent_WatchlistRemoved{WatchlistRemoved: e}
	}
	return out
}

// deliver hands over the records that are due, as Silo does: acknowledging one
// clears its due time unless the plugin has set another.
func (w *world) deliver() int {
	w.t.Helper()
	now := w.clock.now().UnixMicro()
	due := map[string]string{}
	var events []*pluginv1.RequestEvent
	w.host.mu.Lock()
	for id, record := range w.host.records {
		if at := micros(record.DueAt); at != 0 && at <= now {
			record.claim = at
			event := w.event(&pluginv1.RequestRecordRef{Id: id, Revision: record.Revision})
			due[event.Id] = id
			events = append(events, event)
		}
	}
	w.host.mu.Unlock()
	if len(events) == 0 {
		return 0
	}
	handled := w.handle(events...)
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	for _, event := range handled {
		if record := w.host.records[due[event]]; record != nil && record.claim != 0 {
			record.DueAt, record.claim = nil, 0
			if requestsystem.OpenPhase(record.Phase) && record.Approval != pendingApproval {
				w.t.Errorf("request %s is open and will never be looked at again", record.Id)
			}
		}
	}
	return len(events)
}

// pass lets time go by and delivers whatever becomes due.
func (w *world) pass(d time.Duration) {
	w.t.Helper()
	end := w.clock.now().Add(d)
	for range 2000 {
		w.deliver()
		next := end
		w.host.mu.Lock()
		for _, record := range w.host.records {
			if record.DueAt != nil {
				at := record.DueAt.AsTime()
				if !at.After(w.clock.now()) {
					at = w.clock.now().Add(time.Second) // it came back unfinished
				}
				if at.Before(next) {
					next = at
				}
			}
		}
		w.host.mu.Unlock()
		if !next.Before(end) {
			w.clock.add(end.Sub(w.clock.now()))
			w.deliver()
			return
		}
		w.clock.add(next.Sub(w.clock.now()))
	}
	w.t.Fatal("the plugin keeps asking to be called")
}

// inLibrary stores what the library holds and tells the plugin.
func (w *world) inLibrary(title *pluginv1.RequestTitle, facts *pluginv1.LibraryTitleFacts) {
	w.t.Helper()
	w.host.mu.Lock()
	for _, key := range hostKeys(title) {
		w.host.library[key] = facts
	}
	w.host.mu.Unlock()
	if event := w.event(title); !slices.Equal(w.handle(event), []string{event.Id}) {
		w.t.Errorf("a library change was not acknowledged")
	}
}

func files(heights ...int32) []*pluginv1.LibraryFileFacts {
	var out []*pluginv1.LibraryFileFacts
	for _, height := range heights {
		out = append(out, &pluginv1.LibraryFileFacts{Height: height})
	}
	return out
}

func movieFacts(heights ...int32) *pluginv1.LibraryTitleFacts {
	return &pluginv1.LibraryTitleFacts{Present: len(heights) > 0, Files: files(heights...)}
}

// seriesFacts is Arcane in the library, with every known episode listed. have
// names the episodes with files, as season*1000+number, and their height.
func seriesFacts(have map[int]int32) *pluginv1.LibraryTitleFacts {
	out := &pluginv1.LibraryTitleFacts{Present: len(have) > 0}
	for _, e := range arcaneIn().Episodes {
		if len(out.Seasons) == 0 || int(out.Seasons[len(out.Seasons)-1].Number) != e.Season {
			out.Seasons = append(out.Seasons, &pluginv1.LibrarySeasonFacts{Number: int32(e.Season)})
		}
		episode := &pluginv1.LibraryEpisodeFacts{Number: int32(e.Number), AirDate: e.Aired.Format(time.DateOnly)}
		if height := have[e.ID]; height > 0 {
			episode.Files = files(height)
		}
		season := out.Seasons[len(out.Seasons)-1]
		season.Episodes = append(season.Episodes, episode)
	}
	return out
}

func season(number int, height int32) map[int]int32 {
	return map[int]int32{number*1000 + 1: height, number*1000 + 2: height, number*1000 + 3: height}
}

func join(sets ...map[int]int32) map[int]int32 {
	out := map[int]int32{}
	for _, set := range sets {
		for id, height := range set {
			out[id] = height
		}
	}
	return out
}

func (w *world) told(want string) {
	w.t.Helper()
	w.host.mu.Lock()
	defer w.host.mu.Unlock()
	if !slices.Contains(w.host.told, want) {
		w.t.Errorf("nobody was told %q, only %q", want, w.host.told)
	}
}

const (
	addMovie    = "POST /api/v3/movie"
	addSeries   = "POST /api/v3/series"
	editMovie   = "PUT /api/v3/movie/editor"
	sendCommand = "POST /api/v3/command"
)

func replies(status int, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	}
}

func down(w http.ResponseWriter, _ *http.Request) bool {
	arrtest.Drop(w)
	return true
}
