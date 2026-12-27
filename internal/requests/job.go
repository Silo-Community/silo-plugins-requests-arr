package requests

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

const (
	// writeTimeout bounds one change in Radarr or Sonarr. Adding a series
	// waits for its metadata.
	writeTimeout = time.Minute
	// settleTime is when a write whose outcome is unknown can no longer be on
	// its way. Nobody looks it up or repeats it before.
	settleTime = 3 * time.Minute
	// maxWrites bounds the changes made for one order in one go.
	maxWrites = 6
)

// How long to wait before looking again.
const (
	soon             = 15 * time.Second // the service is still adding the title
	whileDownloading = 30 * time.Second
	whileUnreleased  = 12 * time.Hour
	whileStuck       = time.Hour
	longestRefusal   = 24 * time.Hour
	longestOutage    = 30 * time.Minute
	// lostGrace covers a file that is being replaced by a better one.
	lostGrace = 10 * time.Minute
	// goneGrace is how long Silo gets to find files whose entry was deleted.
	goneGrace = 2 * time.Hour
	// addPatience is how long a service may take to add a title before someone
	// should look at it.
	addPatience = time.Hour
	// outagePatience is how often a service may be unavailable for a new order
	// before someone should look at it. That is after about half an hour.
	outagePatience = 6
	// scanPatience is how long Silo may take to find a downloaded file before
	// someone should look at it.
	scanPatience = 24 * time.Hour
)

// job is one look at one record.
type job struct {
	*worker
	record *pluginv1.RequestRecord
	data   *recordData

	due     time.Time // the next look; zero for none
	saved   bool
	intent  *intent  // the change that is about to be sent
	recheck bool     // the next save makes the request wait, see clear
	library shelf    // everything the server has: decides on work, never shown
	visible *shelf   // what the person who asked can see, once read
	trouble []string // what to tell those who approve
}

func (j *job) mediaType() string { return j.record.GetTitle().GetMediaType() }

// intent is a change that is noted in the record but not sent yet.
type intent struct {
	order  *order
	server string // where the order was before
}

// pending reports a request that must not be ordered: it waits for approval,
// or the host did not say that it may go on.
func (j *job) pending() bool {
	switch j.record.GetApproval() {
	case pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED, pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED:
		return false
	}
	return true
}

// later asks to look again after d. The earliest wins.
func (j *job) later(d time.Duration) { j.at(j.now().Add(d)) }

func (j *job) at(when time.Time) {
	if j.due.IsZero() || when.Before(j.due) {
		j.due = when
	}
}

func (j *job) run(ctx context.Context) error {
	if j.data.End != nil {
		return j.finishEnded(ctx)
	}
	facts, err := j.host.LibraryFacts(ctx, []*pluginv1.RequestTitle{j.record.GetTitle()})
	if err != nil {
		return fmt.Errorf("reading the library: %w", err)
	}
	if len(facts) != 1 {
		return errors.New("the library did not answer for the title")
	}
	j.library = newShelf(facts[0], j.now())
	for _, o := range j.data.Orders {
		for _, p := range o.Parts {
			if err := j.compare(ctx, o, p, nil); err != nil {
				return err
			}
		}
	}

	switch {
	case !j.data.open():
	case j.pending():
		j.askApproval(ctx)
	default:
		if j.record.GetApproval() == pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED {
			j.tell(ctx, "requester", "approved", "approved:"+strconv.Itoa(j.data.Asked), "Your request for "+quoted(j.record.GetTitle())+" was approved.")
		}
		for _, o := range j.data.Orders {
			if !o.open() {
				continue
			}
			if err := j.follow(ctx, o); err != nil {
				return err
			}
		}
	}
	j.announce(ctx)
	if !j.changed() {
		return nil
	}
	return j.save(ctx, j.due)
}

// changed reports whether there is anything to write. Saving nothing new would
// get in the way of another process that is at work on the record.
func (j *job) changed() bool {
	old := j.record.GetDueAt()
	same := old == nil && j.due.IsZero() || old != nil && old.AsTime().Equal(j.due.Truncate(time.Microsecond))
	return !same || !j.drawnAs(j.record)
}

// compare sets a part by what the library holds. unit is the service's answer
// when there is one.
func (j *job) compare(ctx context.Context, o *order, p *part, unit *arr.Unit) error {
	key := partKey{j.mediaType(), o.Version, p.Season}
	any := p.AnyFile || o.Version == standard && (!j.settings.offers4K(j.mediaType()) || unit != nil && unit.UHD)
	have, missing, seasons := j.library.count(key, any)
	// The service can know that no more episodes can be had than are there.
	arrived := have > 0 && (missing == 0 || unit != nil && unit.State == arr.OnDisk && have >= unit.Files)
	// Compare only the seasons that were delivered. A later premiere can
	// neither cause a loss nor make up for a season that disappeared.
	if len(p.Delivered) > 0 {
		if j.library.facts.GetSettling() {
			return nil
		}
		var lost []string
		for _, season := range p.Delivered {
			if !slices.Contains(seasons, season) {
				lost = append(lost, j.data.partLabel(o.Version, season))
			}
		}
		if len(lost) == len(p.Delivered) {
			return j.lose(ctx, p, key, any)
		}
		if p.State == partDone {
			p.View = availableView
			if len(lost) > 0 {
				p.View.Detail = clipText(joinWords(lost) + " " + wasOrWere(lost) + " deleted.")
			}
			return nil
		}
		// A later season's premiere does not change what must return.
		arrived = len(lost) == 0
		seasons = p.Delivered
	}
	switch p.State {
	case partDone:
		// Silo sends another event once it is sure that a copy is gone. Until
		// then a better one may be about to take its place.
		if have == 0 && !j.library.facts.GetSettling() {
			return j.lose(ctx, p, key, any)
		}
		return nil // more episodes airing later do not undo a delivery
	case partLost:
		switch {
		case arrived:
			if seen, err := j.canSee(ctx, key, any); err != nil || !seen {
				return err
			}
			for _, season := range p.Delivered {
				if !j.visible.complete(partKey{key.mediaType, key.version, season}, any) {
					return nil
				}
			}
			p.State, p.AnyFile, p.Only4K, p.View, p.Delivered = partDone, any, false, availableView, seasons
		case p.Only4K && !j.library.facts.GetSettling():
			return j.lose(ctx, p, key, any) // the 4K file can be gone by now
		}
		return nil
	case partGone:
		return nil
	}
	if !arrived {
		return nil
	}
	if o.unplaced(p.Season) && !j.library.whole(key, any, j.data.episodes(p.Season)) {
		return nil // nobody would fetch the rest
	}
	if seen, err := j.canSee(ctx, key, any); err != nil {
		return err
	} else if !seen {
		// Saying "available" would tell them of a library they cannot open.
		p.View = view{Phase: attention, Reason: "An administrator needs to check this request."}
		j.trouble = append(j.trouble, "is in a library the requester cannot access")
		j.later(whileUnreleased)
		return nil
	}
	*p = part{Season: p.Season, State: partDone, AnyFile: any, View: availableView, Delivered: seasons}
	return nil
}

var availableView = view{Phase: done}

func lostView(detail string) view { return view{Phase: removed, Detail: detail} }

// only4KView is a Standard part in whose place there is a 4K file.
var only4KView = view{Phase: removed, Label: "Only in 4K", Detail: "A 4K version is available instead."}

// lose marks a delivered part as gone. A Standard file can have been replaced
// by a 4K one, which is no deletion. A person who cannot see the 4K file did
// lose theirs, and is not told of the other.
func (j *job) lose(ctx context.Context, p *part, key partKey, any bool) error {
	p.State, p.Only4K, p.View = partLost, false, lostView("It was deleted from the library.")
	if key.version != standard || any {
		return nil
	}
	key.version = uhd
	if have, _, _ := j.library.count(key, false); have == 0 {
		return nil
	}
	seen, err := j.canSee(ctx, key, false)
	if err != nil {
		return err
	}
	if seen {
		p.Only4K, p.View = true, only4KView
	}
	return nil
}

// canSee reports whether the person who asked can see any of the part.
func (j *job) canSee(ctx context.Context, key partKey, any bool) (bool, error) {
	if j.visible == nil {
		facts, err := j.host.LibraryFactsFor(ctx, j.record.GetAccountId(), j.record.GetProfileId(), []*pluginv1.RequestTitle{j.record.GetTitle()})
		if err != nil {
			return false, fmt.Errorf("reading the requester's library: %w", err)
		}
		if len(facts) != 1 {
			return false, errors.New("the library did not answer for the title")
		}
		seen := newShelf(facts[0], j.now())
		j.visible = &seen
	}
	have, _, _ := j.visible.count(key, any)
	return have > 0, nil
}

// hidden reports a part that is in the library where the requester cannot see
// it. Ordering it would download it again.
func (j *job) hidden(o *order, p *part) bool {
	if j.visible == nil || p.State != open {
		return false
	}
	key, any := partKey{j.mediaType(), o.Version, p.Season}, o.Version == standard && !j.settings.offers4K(j.mediaType())
	seen, _, _ := j.visible.count(key, any)
	return seen == 0 && j.library.complete(key, any)
}

// follow takes an order as far as it can go now: it asks the service, makes
// the changes that are missing one at a time, and says when to look again.
func (j *job) follow(ctx context.Context, o *order) error {
	var wanted []*part
	for _, p := range o.Parts {
		if p.State == open && !j.hidden(o, p) {
			wanted = append(wanted, p)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	if o.inFlight(j.now()) {
		j.at(o.Note.SentAt.Add(settleTime))
		return nil
	}
	if !o.Refused.IsZero() && j.now().Before(o.Refused.Add(refusalPause(o.Refusals))) {
		j.at(o.Refused.Add(refusalPause(o.Refusals)))
		return nil
	}

	in, found, problem := j.settings.find(j.mediaType(), o.Version, o.Route)
	if found == nil {
		j.block(wanted, "This request is waiting on server setup. Ask an administrator for help.", problem)
		return nil
	}
	kind := arr.KindLabel(in.kind)
	// The IDs in the note belong to the server the order went to. Another one
	// is asked without them, and the note stays until it has the title.
	note, fresh := &o.Note, arr.OrderNote{}
	moved := o.Server != "" && o.Server != found.address()
	if moved {
		note = &fresh
	}
	client, err := j.client(in, found)
	if err != nil {
		j.outage(o, wanted, err)
		return nil
	}
	request := j.request(o, wanted)

	before := j.due
	for range maxWrites {
		j.due = before // each look says anew when the next one is
		report, write, err := client.Plan(ctx, request, note)
		if blocked, ok := errors.AsType[*arr.BlockedError](err); ok {
			detail := blocked.Error()
			if !in.isMain() {
				detail = in.quoted() + ": " + detail
			}
			j.block(wanted, blocked.Reason, detail)
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			j.markDown(in, err)
			j.outage(o, wanted, err)
			return nil
		}
		o.Failures = 0
		if o.CheckEntry {
			// A retry can beat the next poll after a deletion. Start over
			// once with the new route, even if that is the main server.
			if !moved && (report.Gone || write != nil && write.Name == arr.WriteAdd) {
				*o = order{Version: o.Version, Route: o.IfGone, Parts: o.Parts}
				return j.follow(ctx, o)
			}
			o.CheckEntry, o.IfGone = false, nil
		}
		if report.Gone {
			j.gone(wanted)
			return nil
		}
		if moved && write != nil && write.Name == arr.WriteAdd {
			// Not a deletion, and the other server may still deliver it.
			j.block(wanted, "Server settings changed. An administrator needs to check this request.", "The "+in.quoted()+" server changed and does not have this title.")
			return nil
		}
		if moved {
			o.Note, note, moved = fresh, &o.Note, false
		}
		if note.EntryID != 0 {
			o.Server = found.address()
		}
		if err := j.apply(ctx, o, wanted, report, kind, found.searches(in)); err != nil {
			return err
		}
		if write == nil || !o.open() {
			return nil
		}

		if write.Name == arr.WriteAdd {
			o.Server = "" // nothing of it is there
		}
		server := o.Server
		if err := j.clear(ctx, o, write, found.address()); err != nil {
			return err
		}
		j.due = before // send says when, if it fails
		if err := j.send(ctx, o, write, wanted, kind); err != nil {
			if o.Note.Sent == "" && o.Note.EntryID == 0 {
				o.Server = server
			}
			return nil //nolint:nilerr // send has said when to look again
		}
	}
	j.later(time.Minute) // the service does not keep what it is told
	return nil
}

// clear gets Silo's word that a change may be sent, and notes it in the same
// step. Silo checks a person's access and the approval when a waiting request
// starts working and not after that, so the request waits first: what was
// allowed when it was made, or when the last change was sent, may not be now.
//
// Whoever finds the note after a crash looks the order up before sending it
// again, and not before this change is over.
func (j *job) clear(ctx context.Context, o *order, write *arr.Write, address string) error {
	if j.record.GetPhase() != waiting {
		j.recheck = true
		err := j.save(ctx, j.now())
		j.recheck = false
		if err != nil {
			return err
		}
		if j.pending() || j.data.End != nil {
			return errStale // look at the request as it is now
		}
	}
	j.intent = &intent{o, o.Server}
	o.Note.Begin(write, j.now())
	o.Server = address
	if err := j.save(ctx, o.Note.SentAt.Add(settleTime)); err != nil {
		return err
	}
	if j.intent == nil || j.pending() || j.data.End != nil {
		return errStale
	}
	j.intent = nil
	return nil
}

// gone ends parts whose title someone deleted from the service. Files it had
// may stay behind, so those get time to be found.
func (j *job) gone(wanted []*part) {
	for _, p := range wanted {
		if !p.OnDiskAt.IsZero() {
			if p.LostAt.IsZero() {
				p.LostAt = j.now()
			}
			if j.now().Sub(p.LostAt) < goneGrace {
				j.later(10 * time.Minute)
				continue
			}
		}
		p.State, p.View = partGone, view{Phase: ended, Label: "Removed before arrival"}
	}
}

func (j *job) request(o *order, wanted []*part) arr.Order {
	title := j.record.GetTitle()
	out := arr.Order{UHD: o.Version == uhd, Anime: j.data.Anime, Request: arr.Request{
		MediaType: arr.MediaType(title.GetMediaType()), TMDBID: number(title, "tmdb"), Title: title.GetName(), Year: int(title.GetYear()),
	}}
	if tvdb := number(title, "tvdb"); tvdb > 0 {
		out.TVDBID = &tvdb
	}
	for _, p := range wanted {
		if p.Season != arr.WholeTitle {
			out.Seasons = append(out.Seasons, p.Season)
		}
	}
	if len(out.Seasons) > 0 {
		for _, season := range j.library.seasonDetails() {
			j.data.learn(season)
		}
		out.SeasonDetails = j.data.Seasons
	}
	return out
}

var errNotSent = errors.New("the write did not succeed")

// send makes one change. An error means the order can not go on now.
func (j *job) send(ctx context.Context, o *order, write *arr.Write, wanted []*part, kind string) error {
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	err := write.Do(writeCtx)
	if err == nil {
		o.Note.Finish(write)
		o.Refused, o.Refusals = time.Time{}, 0
		return nil
	}
	message, exists, refused := arr.Refused(err)
	switch {
	case exists:
		o.Note.Abort() // someone else added it just now
		return nil
	case refused:
		o.Note.Abort()
		o.Refused, o.Refusals = j.now(), o.Refusals+1
		j.at(o.Refused.Add(refusalPause(o.Refusals)))
		for _, p := range wanted {
			p.View = view{Phase: attention, Reason: "This request could not be placed. An administrator needs to check it."}
		}
		if message == "" {
			message = "no reason given"
		}
		j.trouble = append(j.trouble, "was rejected by "+kind+": "+message)
		return errNotSent
	}
	// It may have arrived. The note stays, and the due time already saved.
	logProblem(ctx, slog.LevelWarn, "the outcome of a change is unknown", "request", j.record.GetId(), "service", kind, "change", write.Name, "error", err)
	j.at(o.Note.SentAt.Add(settleTime))
	return errNotSent
}

// refusalPause doubles, from an hour to a day.
func refusalPause(refusals int) time.Duration {
	return min(whileStuck<<min(max(refusals-1, 0), 5), longestRefusal)
}

// apply shows what the service says and compares it with the library.
func (j *job) apply(ctx context.Context, o *order, wanted []*part, report arr.Report, kind string, searches bool) error {
	for _, p := range wanted {
		unit, ok := report.Units[p.Season]
		if !ok || p.State != open {
			continue
		}
		if err := j.compare(ctx, o, p, &unit); err != nil {
			return err
		}
		if p.State != open || j.hidden(o, p) {
			continue
		}
		p.View = describe(unit, searches, j.mediaType() == series)
		if unit.State == arr.Pending {
			j.awaitAdd(o, p, kind)
			continue
		}
		p.AddingAt = time.Time{}
		if unit.State == arr.OnDisk {
			if p.OnDiskAt.IsZero() {
				p.OnDiskAt = j.now()
			}
			p.LostAt = time.Time{}
			j.awaitScan(p, kind)
			continue
		}
		if !p.OnDiskAt.IsZero() && unit.Files == 0 {
			if p.LostAt.IsZero() {
				p.LostAt = j.now()
			}
			if j.now().Sub(p.LostAt) >= lostGrace {
				p.State, p.View = partLost, lostView("The file was deleted before it reached the library.")
				continue
			}
			j.at(p.LostAt.Add(lostGrace))
		}
		j.pace(p, unit)
	}
	return nil
}

// awaitAdd waits for the service to finish adding a title. That takes seconds,
// or minutes while it is busy, and it can fail for good.
func (j *job) awaitAdd(o *order, p *part, kind string) {
	if o.Note.EntryID == 0 {
		j.later(soon) // the add is still to be sent
		return
	}
	if p.AddingAt.IsZero() {
		p.AddingAt = j.now()
	}
	switch waited := j.now().Sub(p.AddingAt); {
	case waited >= addPatience:
		p.View = view{Phase: attention, Reason: "This is taking longer than expected. An administrator needs to check it."}
		j.trouble = append(j.trouble, "needs attention: "+kind+" has not finished adding it")
		j.later(whileStuck)
	case waited >= 30*time.Minute:
		j.later(10 * time.Minute)
	case waited >= 5*time.Minute:
		j.later(time.Minute)
	default:
		j.later(soon)
	}
}

// awaitScan waits for a downloaded file to appear in the library.
func (j *job) awaitScan(p *part, kind string) {
	waited := j.now().Sub(p.OnDiskAt)
	switch {
	case waited >= scanPatience:
		p.View = view{Phase: attention, Label: "Not in the library", Reason: "It finished downloading, but Silo has not found it yet. An administrator needs to check it."}
		j.trouble = append(j.trouble, "was downloaded, but Silo has not found it. Check that Silo can access "+kind+"'s folder")
		j.later(whileStuck)
	case waited >= 30*time.Minute:
		j.later(15 * time.Minute)
	default:
		j.later(time.Minute)
	}
}

// pace says when to look at a part again: often while something moves, rarely
// while nothing can.
func (j *job) pace(p *part, unit arr.Unit) {
	if unit.State == arr.Wanted || unit.State == arr.Retrying {
		if p.WantedAt.IsZero() {
			p.WantedAt = j.now()
		}
	} else {
		p.WantedAt = time.Time{}
	}
	switch unit.State {
	case arr.Downloading:
		j.later(whileDownloading)
	case arr.Wanted, arr.Retrying:
		switch waited := j.now().Sub(p.WantedAt); {
		case waited < 10*time.Minute:
			j.later(time.Minute)
		case waited < 24*time.Hour:
			j.later(10 * time.Minute)
		default:
			j.later(time.Hour)
		}
	case arr.Unreleased, arr.Unlisted:
		wait := whileUnreleased
		if until := unit.Next.Sub(j.now()); until > 0 {
			wait = min(wait, max(until, 10*time.Minute))
		}
		j.later(wait)
	case arr.Failed, arr.Unmonitored:
		j.later(whileDownloading * 10)
	default:
		j.later(whileStuck)
	}
}

// block shows that someone has to step in. Nothing is sent, and the order goes
// on by itself once the cause is gone.
func (j *job) block(wanted []*part, reason, detail string) {
	for _, p := range wanted {
		p.View = view{Phase: attention, Reason: clipText(reason)}
	}
	if detail == "" {
		detail = reason
	}
	j.trouble = append(j.trouble, "needs attention: "+detail)
	j.later(whileStuck)
}

// outage waits for a service that does not answer. It says nothing about the
// title, so what the service knows of stays as it was shown.
func (j *job) outage(o *order, wanted []*part, err error) {
	o.Failures++
	j.later(min(time.Minute<<min(o.Failures-1, 5), longestOutage))
	if o.sent() {
		return
	}
	for _, p := range wanted {
		p.View = view{Phase: waiting, Label: "Waiting for server", Detail: "The server is unavailable. Silo keeps trying and sends this request automatically."}
	}
	if unavailable, ok := errors.AsType[*arr.UnavailableError](err); ok && o.Failures >= outagePatience {
		j.trouble = append(j.trouble, "is still waiting to be sent: "+unavailable.Reason)
	}
}

// announce tells people what this look has found. The host sends each key
// once, and it is asked before the save: a crash in between repeats the look.
func (j *job) announce(ctx context.Context) {
	title := quoted(j.record.GetTitle())
	attempt := strconv.Itoa(j.data.Attempt)
	for _, o := range j.data.Orders {
		all := func(states ...partState) bool {
			return !slices.ContainsFunc(o.Parts, func(p *part) bool { return !slices.Contains(states, p.State) })
		}
		switch {
		case j.pending():
		case all(partDone):
			text := title + " is available"
			if o.Version == uhd {
				text += " in 4K"
			}
			j.tell(ctx, "requester", "available", "available:"+o.Version, text+".")
		case all(partGone):
			j.tell(ctx, "requester", "failed", "gone:"+o.Version+":"+attempt, title+" was removed before it arrived.")
		}
	}
	for _, text := range j.trouble {
		// The same trouble is told once per attempt, not once per look.
		j.tell(ctx, "approvers", "failed", "trouble:"+attempt+":"+clip(text, 120), title+" "+text+endOf(text))
	}
}

func endOf(text string) string {
	if last := text[len(text)-1]; last == '.' || last == '!' || last == '?' {
		return ""
	}
	return "."
}

// tell sends a notification. A record must not stay behind because nobody
// could be told, so a failure is only logged.
func (j *job) tell(ctx context.Context, audience, kind, key, text string) {
	key = clip(key, 100)
	if slices.Contains(j.data.Told, key) {
		return
	}
	if err := j.host.Notify(ctx, &pluginv1.NotifyRequestRequest{
		RecordId: j.record.GetId(), Audience: audience, Kind: kind, Text: clipText(text), DedupeKey: key,
	}); err != nil {
		logProblem(ctx, slog.LevelWarn, "a notification was not sent", "request", j.record.GetId(), "kind", kind, "error", err)
		return
	}
	j.data.Told = append(j.data.Told, key)
	if extra := len(j.data.Told) - maxTold; extra > 0 {
		j.data.Told = slices.Delete(j.data.Told, 0, extra) // the host still knows them
	}
}

const maxTold = 50

func (j *job) askApproval(ctx context.Context) {
	j.tell(ctx, "approvers", "submitted", "submitted:"+strconv.Itoa(j.data.Asked),
		quoted(j.record.GetTitle())+" was requested"+j.versionWords()+" and is waiting for approval.")
}

func (j *job) versionWords() string {
	if len(j.data.Orders) > 1 {
		return " in Standard and 4K"
	}
	if j.data.Orders[0].Version == uhd {
		return " in 4K"
	}
	return ""
}

// finishEnded tells the person that their request was declined.
func (j *job) finishEnded(ctx context.Context) error {
	if j.data.End.Kind == endDeclined {
		text := "Your request for " + quoted(j.record.GetTitle()) + " was declined."
		if j.data.End.Reason != "" {
			text += " " + j.data.End.Reason
		}
		j.tell(ctx, "requester", "declined", "declined:"+strconv.Itoa(j.data.Attempt), text)
	}
	if j.record.GetDueAt() == nil {
		return nil
	}
	return j.save(ctx, time.Time{})
}

// save writes the record as data has it. The host has the last word on
// whether the request may go on, and says so with a problem or with the
// approval of the record it returns. When it may not, save takes the intent
// back and writes the request as waiting for approval or ended.
func (j *job) save(ctx context.Context, due time.Time) error {
	for range 4 {
		pending := j.pending()
		if err := j.data.render(j.record, pending); err != nil {
			return err
		}
		if j.record.GetPhase() == ended && j.data.End == nil {
			// Every part left the service before it arrived.
			j.data.End = &ending{Kind: endGone, Reason: j.record.GetReason()}
			if err := j.data.render(j.record, false); err != nil {
				return err
			}
		}
		active := j.data.open() && j.data.End == nil
		switch {
		case active && j.intent != nil:
			// The host takes no working record that waits for approval, so the
			// check and the note are one step.
			j.record.Phase = working
		case active && j.recheck:
			j.record.Phase = waiting
		}
		j.record.DueAt = nil
		if active && !due.IsZero() {
			j.record.DueAt = timestamppb.New(due)
		}
		written, problem, err := j.host.Commit(ctx, update(j.record), "")
		if err != nil {
			return err
		}
		switch problem.GetCode() {
		case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_UNSPECIFIED:
			j.record, j.saved = written[0], true
			if !active || j.pending() == pending {
				return nil
			}
			// It was written as one and is the other by now.
			due = j.now()
			if j.pending() {
				j.sendBack(ctx)
				due = time.Time{}
			}
		case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_STALE:
			return errStale
		case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_PERMISSION:
			j.data.End = &ending{Kind: endAccess, Reason: "The requester no longer has permission to request this."}
			j.dropIntent()
		case pluginv1.RequestCommitProblemCode_REQUEST_COMMIT_PROBLEM_CODE_APPROVAL:
			if !j.data.open() {
				// It is there, but nobody approved it: the host does not take
				// that as delivered.
				j.data.End = &ending{Kind: endAvailable, Reason: "It was added to the library before anyone approved the request."}
				continue
			}
			j.record.Approval = pendingApproval
			j.sendBack(ctx)
			due = time.Time{}
		default:
			return fmt.Errorf("saving request %s: %s", j.record.GetId(), problem.GetCode())
		}
	}
	return fmt.Errorf("saving request %s: the host keeps refusing it", j.record.GetId())
}

// sendBack turns the request into one that waits for approval.
func (j *job) sendBack(ctx context.Context) {
	j.dropIntent()
	j.data.Asked++
	j.askApproval(ctx)
}

// dropIntent takes back a change that will not be sent, so nobody takes it for
// one that is on its way.
func (j *job) dropIntent() {
	if j.intent != nil {
		j.intent.order.Note.Abort()
		j.intent.order.Server = j.intent.server
		j.intent = nil
	}
	j.recheck = false
}

// drawnAs reports whether the record already shows and holds what data says.
func (j *job) drawnAs(record *pluginv1.RequestRecord) bool {
	next := &pluginv1.RequestRecord{Title: record.GetTitle()}
	if err := j.data.render(next, j.pending()); err != nil {
		return false
	}
	return string(next.GetData()) == string(record.GetData()) && next.GetPhase() == record.GetPhase() && next.GetLabel() == record.GetLabel()
}
