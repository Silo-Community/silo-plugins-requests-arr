package requests

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

const (
	waiting   = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	working   = pluginv1.RequestPhase_REQUEST_PHASE_WORKING
	attention = pluginv1.RequestPhase_REQUEST_PHASE_ATTENTION
	done      = pluginv1.RequestPhase_REQUEST_PHASE_DONE
	ended     = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
	removed   = pluginv1.RequestPhase_REQUEST_PHASE_REMOVED

	pendingApproval = pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING
)

const dataVersion = 1

// recordData is the private data of a record. What people see of a record is
// always drawn from it, see render.
type recordData struct {
	Version int      `json:"v"`
	Origin  string   `json:"origin,omitempty"`
	Orders  []*order `json:"orders"`
	End     *ending  `json:"end,omitempty"`
	// Anime is Silo's decision at creation. Older requests have no decision.
	Anime *bool `json:"anime,omitempty"`
	// Seasons describe the seasons as Silo numbers them, for a Sonarr that
	// numbers them differently. Those nobody asked for are here too: they show
	// which of Sonarr's seasons are not the requested ones.
	Seasons []arr.SeasonDetail `json:"seasons,omitempty"`
	// Attempt counts how often a person tried again. It keeps a notification
	// about the new attempt apart from one about the last.
	Attempt int `json:"attempt,omitempty"`
	// Asked counts how often it went back to waiting for approval.
	Asked int `json:"asked,omitempty"`
	// Told are the keys of the notifications that were sent.
	Told []string `json:"told,omitempty"`
}

// order is one version of the title, at one service.
type order struct {
	Version string `json:"version"`
	// Route is where a rule sends it, nil for the main server.
	Route *route `json:"route,omitempty"`
	// Server is the address the order went to. An entry ID means nothing at
	// another one.
	Server string        `json:"server,omitempty"`
	Note   arr.OrderNote `json:"note"`
	Parts  []*part       `json:"parts"`
	// Refused is when the service last turned the order down.
	Refused  time.Time `json:"refused,omitzero"`
	Refusals int       `json:"refusals,omitempty"`
	// Failures counts how often in a row the service could not be reached.
	Failures int `json:"failures,omitempty"`
	// A retry checks the original server first. If it no longer has the
	// title, IfGone is the route chosen at retry or approval (nil for main).
	CheckEntry bool   `json:"check_entry,omitempty"`
	IfGone     *route `json:"if_gone,omitempty"`
}

// part is what a person follows on its own: a movie, a series or one season.
type part struct {
	Season int       `json:"season"` // arr.WholeTitle for a movie or whole series
	State  partState `json:"state,omitempty"`
	// AnyFile: a 4K file counts for this Standard part.
	AnyFile bool `json:"any_file,omitempty"`
	// Only4K: this Standard part is gone, and a 4K file is there instead.
	Only4K bool `json:"only_4k,omitempty"`
	// Delivered is the set of regular seasons present when a whole series arrived.
	Delivered []int `json:"delivered,omitempty"`
	// OnDiskAt is when the service first had the files, LostAt when they were
	// first found missing after that, and WantedAt when a search began.
	// AddingAt is when the service was first seen adding the title.
	OnDiskAt time.Time `json:"on_disk_at,omitzero"`
	LostAt   time.Time `json:"lost_at,omitzero"`
	WantedAt time.Time `json:"wanted_at,omitzero"`
	AddingAt time.Time `json:"adding_at,omitzero"`
	View     view      `json:"view"`
}

type partState string

const (
	open     partState = ""
	partDone partState = "done"
	partLost partState = "removed" // was delivered or downloaded, and deleted since
	partGone partState = "gone"    // removed from Radarr or Sonarr before it was delivered
)

// view is what a part shows. It stays as it is while a service is down.
type view struct {
	Phase  pluginv1.RequestPhase `json:"phase"`
	Label  string                `json:"label"`
	Detail string                `json:"detail,omitempty"`
	Reason string                `json:"reason,omitempty"`
	Done   int64                 `json:"done,omitempty"`
	Total  int64                 `json:"total,omitempty"`
}

// ending is why a record ended.
type ending struct {
	Kind   endKind `json:"kind"`
	Reason string  `json:"reason,omitempty"`
}

type endKind string

const (
	endCancelled endKind = "cancelled"
	endDeclined  endKind = "declined"
	endGone      endKind = "gone"
	endAccess    endKind = "access"
	endAvailable endKind = "available" // the title was there before anyone approved it
)

func (e *ending) label() string {
	switch e.Kind {
	case endDeclined:
		return "" // the clients' own word
	case endGone:
		return "Removed before arrival"
	case endAccess:
		return "Stopped"
	case endAvailable:
		return "Available"
	}
	return "Cancelled"
}

func newData(origin string, versions []string, routes map[string]*route, seasons []int) *recordData {
	data := &recordData{Version: dataVersion, Origin: origin}
	if len(seasons) == 0 {
		seasons = []int{arr.WholeTitle}
	}
	for _, version := range versions {
		o := &order{Version: version, Route: routes[version]}
		for _, season := range seasons {
			o.Parts = append(o.Parts, &part{Season: season, View: requested})
		}
		data.Orders = append(data.Orders, o)
	}
	return data
}

func decodeData(record *pluginv1.RequestRecord) (*recordData, error) {
	var data recordData
	if err := json.Unmarshal(record.GetData(), &data); err != nil {
		return nil, fmt.Errorf("request %s: reading its data: %w", record.GetId(), err)
	}
	if data.Version != dataVersion {
		return nil, fmt.Errorf("request %s was written by another version of this plugin (%d)", record.GetId(), data.Version)
	}
	return &data, nil
}

func (o *order) open() bool {
	return slices.ContainsFunc(o.Parts, func(p *part) bool { return p.State == open })
}

// maxKnownSeasons bounds what a record keeps of a series.
const maxKnownSeasons = 200

// learn keeps what Silo knows of a season. The library can list only the first
// episodes of a season for a while, so the longer list stays.
func (d *recordData) learn(season arr.SeasonDetail) {
	i := slices.IndexFunc(d.Seasons, func(s arr.SeasonDetail) bool { return s.Number == season.Number })
	if i < 0 {
		if season.Number > 0 && len(d.Seasons) < maxKnownSeasons {
			d.Seasons = append(d.Seasons, season)
		}
		return
	}
	known := &d.Seasons[i]
	if season.FirstAirDate != "" && (known.FirstAirDate == "" || season.EpisodeCount >= known.EpisodeCount) {
		known.FirstAirDate = season.FirstAirDate
	}
	known.EpisodeCount = max(known.EpisodeCount, season.EpisodeCount)
	known.LastAirDate = max(known.LastAirDate, season.LastAirDate)
}

// learnAll keeps what came with a request, the requested seasons first.
func (d *recordData) learnAll(requested []int, seasons []*pluginv1.RequestTitleSeason) {
	for _, first := range []bool{true, false} {
		for _, season := range seasons {
			if number := int(season.GetNumber()); slices.Contains(requested, number) == first {
				d.learn(arr.SeasonDetail{Number: number, FirstAirDate: season.GetAirDate(), EpisodeCount: int(season.GetEpisodeCount())})
			}
		}
	}
}

// episodes returns how many episodes Silo knows of a season.
func (d *recordData) episodes(season int) int {
	i := slices.IndexFunc(d.Seasons, func(s arr.SeasonDetail) bool { return s.Number == season })
	if i < 0 {
		return 0
	}
	return d.Seasons[i].EpisodeCount
}

// unplaced reports a season that was ordered and of which something still has
// to be monitored.
func (o *order) unplaced(season int) bool {
	return season != arr.WholeTitle && o.sent() && o.Note.Unplaced(season)
}

// sent reports whether the service may know about the order.
func (o *order) sent() bool { return o.Note.EntryID != 0 || o.Note.Sent != "" }

// inFlight reports a change that may still be on its way. Another process can
// be sending it, or have died doing so.
func (o *order) inFlight(now time.Time) bool {
	added := o.Note.Sent == arr.WriteAdd && o.Note.EntryID != 0
	return o.Note.Sent != "" && !added && now.Before(o.Note.SentAt.Add(settleTime))
}

func (d *recordData) open() bool {
	return slices.ContainsFunc(d.Orders, (*order).open)
}

func (d *recordData) sent() bool {
	return slices.ContainsFunc(d.Orders, (*order).sent)
}

// partKey names a part across records.
type partKey struct {
	mediaType string
	version   string
	season    int
}

// titleKey names a title in unique keys. Silo's main ID comes first, so two
// requests use the same one.
func titleKey(title *pluginv1.RequestTitle) string {
	for _, provider := range []string{"tmdb", "tvdb", "imdb"} {
		if id := title.GetExternalIds()[provider]; id != "" {
			return title.GetMediaType() + ":" + provider + ":" + id
		}
	}
	return ""
}

func uniqueKey(title *pluginv1.RequestTitle, version string, season int) string {
	key := titleKey(title) + ":" + version
	if season != arr.WholeTitle {
		key += fmt.Sprintf(":s%d", season)
	}
	return key
}

// render writes everything people see of the record, and what the host needs
// to rule on it. pending is whether the record waits for approval.
func (d *recordData) render(record *pluginv1.RequestRecord, pending bool) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(raw) > requestsystem.MaxDataBytes {
		return errors.New("the request's data is too large")
	}
	record.Data = raw
	record.Failed = d.End != nil && (d.End.Kind == endGone || d.End.Kind == endAccess)
	record.Permissions = nil
	record.UniqueKeys = nil
	record.Parts = nil
	for _, o := range d.Orders {
		if o.Version == uhd {
			record.Permissions = []string{requestsystem.Permission4K}
		}
		for _, p := range o.Parts {
			shown := p.View
			switch {
			case p.State != open:
			case d.End != nil: // what did not arrive ends with the request
				shown = view{Phase: ended, Label: d.End.label()}
			case pending:
				shown = view{Phase: waiting}
			}
			record.Parts = append(record.Parts, &pluginv1.RequestPart{
				Label: d.partLabel(o.Version, p.Season), Phase: shown.Phase, Detail: shown.partDetail(), Done: shown.Done, Total: shown.Total,
			})
			if p.State == open {
				record.UniqueKeys = append(record.UniqueKeys, uniqueKey(record.GetTitle(), o.Version, p.Season))
			}
		}
	}
	record.Phase, record.Label, record.Detail, record.Reason = d.summary()
	switch {
	case d.End != nil:
		record.Phase, record.Label, record.Detail, record.Reason = ended, d.End.label(), "", d.End.Reason
		if d.End.Kind == endCancelled && d.sent() {
			record.Detail = "It was already sent and may still download."
		}
	case pending && d.open():
		record.Phase, record.Label, record.Detail, record.Reason = waiting, "", "", ""
	}
	if !requestsystem.OpenPhase(record.Phase) {
		record.UniqueKeys = nil
	}
	record.Actions = d.actions(record.Phase, pending)
	return nil
}

func (d *recordData) partLabel(version string, season int) string {
	name := versionName(version)
	switch {
	case season == arr.WholeTitle:
		return name
	case season == 0:
		if len(d.Orders) > 1 || version != standard {
			return "Specials (" + name + ")"
		}
		return "Specials"
	case len(d.Orders) > 1 || version != standard:
		return fmt.Sprintf("Season %d (%s)", season, name)
	}
	return fmt.Sprintf("Season %d", season)
}

// partDetail is a part's one line of text. A part has no label of its own for
// its state, so the label leads. A client has a word for the phase of a part
// without any.
func (v view) partDetail() string {
	text := cmp.Or(v.Reason, v.Detail)
	if v.Label == "" || text == "" {
		return v.Label + text
	}
	return v.Label + ". " + text
}

// summary draws the record's own line from its parts: the one that needs a
// person first, then the one that is furthest along.
func (d *recordData) summary() (phase pluginv1.RequestPhase, label, detail, reason string) {
	rank := func(v view) int {
		switch {
		case v.Phase == attention:
			return 4
		case v.Phase == working && v.Total > 0:
			return 3
		case v.Phase == working:
			return 2
		}
		return 1
	}
	var lead *part
	var leadLabel string
	counts := map[partState]int{}
	var lost, only4K, gone, missing []string
	total := 0
	for _, o := range d.Orders {
		for _, p := range o.Parts {
			total++
			counts[p.State]++
			name := d.partLabel(o.Version, p.Season)
			switch {
			case p.State == partDone && p.View.Detail != "":
				missing = append(missing, p.View.Detail)
			case p.State == partLost && p.Only4K:
				only4K = append(only4K, name)
			case p.State == partLost:
				lost = append(lost, name)
			case p.State == partGone:
				gone = append(gone, name)
			}
			if p.State == open && (lead == nil || rank(p.View) > rank(lead.View)) {
				lead, leadLabel = p, name
			}
		}
	}
	if len(lost) > 0 {
		missing = append(missing, joinWords(lost)+" "+wasOrWere(lost)+" deleted.")
	}
	if len(only4K) > 0 {
		missing = append(missing, joinWords(only4K)+": only the 4K version is left.")
	}
	if len(gone) > 0 {
		missing = append(missing, joinWords(gone)+" "+wasOrWere(gone)+" removed before arrival.")
	}
	switch {
	case lead != nil:
		detail, reason = lead.View.Detail, lead.View.Reason
		if total > 1 {
			if detail != "" {
				detail = leadLabel + ": " + detail
			}
			if reason != "" {
				reason = leadLabel + ": " + reason
			}
			if counts[partDone] > 0 {
				detail = strings.TrimSpace(fmt.Sprintf("%d of %d available. ", counts[partDone], total) + detail)
			}
		}
		return lead.View.Phase, lead.View.Label, detail, reason
	case counts[partDone] > 0:
		return done, "", clipText(strings.Join(missing, " ")), ""
	case len(only4K) > 0 && len(lost) == 0:
		return removed, only4KView.Label, only4KView.Detail + " You can request Standard again.", ""
	case len(only4K) > 0:
		return removed, "", strings.Join(missing, " ") + " You can request them again.", ""
	case counts[partLost] > 0:
		return removed, "", "It was deleted. You can request it again.", ""
	}
	return ended, "Removed before arrival", "", "This title was removed before it arrived. An administrator can try again."
}

const (
	actApprove = "approve"
	actDecline = "decline"
	actCancel  = "cancel"
	actRetry   = "retry"
)

// actions are what a person can do with the record in this state. Silo drops
// those that are not theirs to take.
func (d *recordData) actions(phase pluginv1.RequestPhase, pending bool) []*pluginv1.RequestAction {
	// Sending an order again is up to whoever may approve one.
	retry := &pluginv1.RequestAction{
		Id: actRetry, Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY, Style: "primary",
		Permission: requestsystem.PermissionApprove,
	}
	cancel := &pluginv1.RequestAction{
		Id: actCancel, Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL, Style: "danger",
		ConfirmText: "Cancel this request?",
	}
	if d.sent() {
		cancel.ConfirmText = "Cancel this request? It was already sent and may still download."
	}
	switch {
	case d.End != nil:
		if d.End.Kind == endGone || d.End.Kind == endAccess {
			return []*pluginv1.RequestAction{retry}
		}
		return nil
	case pending:
		return []*pluginv1.RequestAction{
			{Id: actApprove, Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE, Style: "primary"},
			{Id: actDecline, Kind: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE, Style: "danger", NeedsInput: true},
			cancel,
		}
	case phase == attention:
		return []*pluginv1.RequestAction{retry, cancel}
	case requestsystem.OpenPhase(phase):
		return []*pluginv1.RequestAction{cancel}
	}
	return nil
}

// again forgets what went wrong, so the next look at the service starts over:
// an entry that is there is monitored and searched again, a missing one added.
func (d *recordData) again(s settings, mediaType string) {
	stopped := d.End != nil && d.End.Kind == endAccess
	d.End = nil
	d.Attempt++
	for _, o := range d.Orders {
		stuck, stays := false, o.staysPut(s, mediaType)
		for _, p := range o.Parts {
			if p.State == partGone || p.State == open && (stopped || p.View.Phase == attention) {
				stuck = true
				*p = part{Season: p.Season, View: requested}
			}
		}
		if stuck {
			next := order{Version: o.Version, Route: o.Route, Parts: o.Parts, CheckEntry: stays}
			if stays {
				next.Server = o.Server
				next.Note.EntryID, next.Note.TVDBID = o.Note.EntryID, o.Note.TVDBID
			}
			*o = next
		}
	}
}

// staysPut reports whether trying again must not take the order elsewhere: its
// server has the title, and can still fetch it, also after a failed download.
func (o *order) staysPut(s settings, mediaType string) bool {
	_, found, _ := s.find(mediaType, o.Version, o.Route)
	if found == nil || o.Server != found.address() {
		return false // it was never sent, or nobody follows it there any more
	}
	return o.open()
}
