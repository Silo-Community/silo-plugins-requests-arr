package arr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// An order is one version of one title wanted from one Radarr or Sonarr. The
// caller keeps an OrderNote and repeats this until Plan names no write:
//
//  1. Plan reads the service and names at most one write that is still needed.
//  2. The caller saves the note with Begin(write), so a crash leaves a trace.
//  3. The caller runs the write and, if it succeeded, notes that with Finish.
//
// A write whose outcome is unknown stays in the note. The next Plan looks up
// what became of it before it asks for the same write again, so a caller must
// wait until the write can no longer be on its way.

// Names of the writes Plan can ask for.
const (
	WriteAdd     = "add"
	WriteMonitor = "monitor"
	WriteSearch  = "search"
)

// Order is one version of one title. Sonarr looks up a missing TVDB ID by TMDB ID.
type Order struct {
	TMDBID int
	TVDBID int
	// No season numbers means a whole series. Zero selects specials.
	Seasons       []int
	SeasonDetails []SeasonDetail
	// Anime overrides the provider's classification when Silo supplied one.
	Anime *bool
	// UHD orders a 4K copy. The quality profile has to allow 4K, and for any
	// other order it must not.
	UHD bool
}

// OrderNote is what the caller keeps of an order between two calls of Plan.
type OrderNote struct {
	EntryID int `json:"entry,omitempty"` // the title's ID in the service, once seen
	TVDBID  int `json:"tvdb,omitempty"`
	// Sent is the write whose outcome is not known yet, and SentAt when its
	// intent was saved.
	Sent   string    `json:"sent,omitempty"`
	SentAt time.Time `json:"sent_at,omitzero"`
	// Placed: the service monitors what was ordered. Searched: a search for it
	// was sent, or none is wanted.
	Placed     bool      `json:"placed,omitempty"`
	Searched   bool      `json:"searched,omitempty"`
	SearchedAt time.Time `json:"searched_at,omitzero"`
	// Seasons are the requested seasons Sonarr listed so far.
	Seasons map[int]*SeasonNote `json:"seasons,omitempty"`
}

// SeasonNote is where a requested season is in Sonarr, which can number
// seasons differently.
type SeasonNote struct {
	In []int `json:"in"` // Sonarr seasons
	// Episodes are episode IDs when the season is only a part of In.
	Episodes []int `json:"episodes,omitempty"`
	// Short: Sonarr does not list all of its episodes yet, and those that are
	// missing have to be placed once it does.
	Short    bool `json:"short,omitempty"`
	Placed   bool `json:"placed,omitempty"`
	Searched bool `json:"searched,omitempty"`
	// PutBack: it was found switched off after it was placed, and turned on once
	// more. HadFiles: Sonarr had a file of it.
	PutBack  bool `json:"put_back,omitempty"`
	HadFiles bool `json:"had_files,omitempty"`
}

// Unplaced reports whether something of a requested season still has to be
// monitored in Sonarr.
func (n *OrderNote) Unplaced(season int) bool {
	s := n.Seasons[season]
	return s == nil || !s.Placed || s.Short
}

// Begin notes a write that is about to be sent.
func (n *OrderNote) Begin(w *Write, now time.Time) { n.Sent, n.SentAt = w.Name, now }

// Finish notes a write that succeeded. An add stays noted until Plan has found
// the entry.
func (n *OrderNote) Finish(w *Write) {
	if w.Name != WriteAdd {
		n.Sent, n.SentAt = "", time.Time{}
	}
	if w.finish != nil {
		w.finish(n)
	}
}

// Abort notes a write the service refused, which left nothing behind.
func (n *OrderNote) Abort() { n.Sent, n.SentAt = "", time.Time{} }

// Write is the next change the service needs.
type Write struct {
	Name   string
	do     func(context.Context) error
	finish func(*OrderNote)
}

// Do sends the write. See Refused for what an error says about its outcome.
func (w *Write) Do(ctx context.Context) error { return w.do(ctx) }

// WholeTitle is the key in Report.Units of a movie or of a whole series.
const WholeTitle = -1

// Report is what the service says about an order.
type Report struct {
	// Gone: the service had the title and does not have it any more. Only a
	// complete answer says so, never an error.
	Gone bool
	// Units has one entry per requested season, or WholeTitle.
	Units map[int]Unit
}

// State is how far the service is with a movie, a season or a series.
type State int

const (
	// Pending: the service does not have the title yet, or is still adding it.
	Pending State = iota
	// Unlisted: Sonarr has the series but does not list the season yet.
	Unlisted
	// Unreleased: nothing can be downloaded yet. See Unit.Next.
	Unreleased
	// Wanted: monitored and missing, with nothing in the queue.
	Wanted
	// Parked: the settings add titles without monitoring them.
	Parked
	// Unmonitored: someone turned monitoring off in the service.
	Unmonitored
	// Downloading: see Unit.Progress.
	Downloading
	// Retrying: a download failed and the service looks for another release.
	Retrying
	// Failed: a download failed and nothing looks for another release.
	Failed
	// OnDisk: the service has every released file.
	OnDisk
)

// Unit is the state of a movie, a season or a whole series in the service.
type Unit struct {
	State    State
	Progress *Progress
	// Next is the release date, or when the next episode airs, if known.
	Next time.Time
	// Aired counts the episodes that can be had by now, and Files those the
	// service has. A movie counts as one.
	Aired, Files int
	// UHD: the movie file the service has is 4K.
	UHD bool
	// OtherVersion: the service has a file, but not in the version ordered.
	OtherVersion bool
}

// UnavailableError reports a service that cannot be asked right now. It says
// nothing about the titles in it.
type UnavailableError struct {
	Reason string // one sentence without addresses or keys
	Err    error
}

func (e *UnavailableError) Error() string { return e.Reason + " " + e.Err.Error() }
func (e *UnavailableError) Unwrap() error { return e.Err }

// BlockedError reports an order that cannot be placed until someone changes a
// setting or the service. Nothing was sent.
type BlockedError struct {
	Reason string // for the person who asked: no paths, addresses or profile names
	Detail string // for an administrator; empty when Reason says it all
}

func (e *BlockedError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return e.Reason
}

// OrderClient places and follows orders at one service.
type OrderClient struct {
	kind   string
	in     Instance
	client *httpclient.Client
	now    func() time.Time
}

// orderHTTP follows no redirect: one would carry the API key to another
// address, and turn a POST into a GET that looks like success.
var orderHTTP = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// readTimeout bounds one read, so a service that hangs costs little.
const readTimeout = 20 * time.Second

// NewServiceClient returns a client for a service's API that follows no redirect.
func NewServiceClient(baseURL, apiKey string) *httpclient.Client {
	return httpclient.New(baseURL, apiKey, orderHTTP)
}

// NewOrderClient places orders using one server's settings.
func NewOrderClient(kind string, in Instance, now func() time.Time) *OrderClient {
	return &OrderClient{kind: kind, in: in, client: NewServiceClient(in.URL, in.APIKey), now: now}
}

func (c *OrderClient) name() string { return KindLabel(c.kind) }

// Plan reads what the service has of an order and names the next write it
// needs, or nil. It updates note with what it learned and never writes to the
// service itself.
//
// The error is a *UnavailableError or a *BlockedError.
func (c *OrderClient) Plan(ctx context.Context, o Order, note *OrderNote) (Report, *Write, error) {
	if c.kind == "sonarr" {
		return c.planSeries(ctx, o, note)
	}
	return c.planMovie(ctx, o, note)
}

// get reads JSON. An empty body or null is not an answer: taken for an empty
// list, it would look like every title was deleted.
func get[T any](ctx context.Context, c *OrderClient, path string) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var body *T
	if err := c.client.GetJSON(ctx, path, &body); err != nil {
		var none T
		return none, c.unavailable(err)
	}
	if body == nil {
		var none T
		return none, c.unavailable(errors.New("the answer is empty"))
	}
	return *body, nil
}

func (c *OrderClient) unavailable(err error) error {
	return &UnavailableError{Reason: UnavailableReason(c.name(), err), Err: err}
}

// UnavailableReason says in one sentence why a service could not be used,
// without its address.
func UnavailableReason(name string, err error) string {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	switch {
	case ok && (status.StatusCode == http.StatusUnauthorized || status.StatusCode == http.StatusForbidden):
		return name + " does not accept the API key."
	case ok && status.StatusCode >= 300 && status.StatusCode < 400:
		return "The address of " + name + " redirects to another one."
	case ok && status.StatusCode == http.StatusNotFound:
		return "The address in the settings is not " + name + "'s."
	}
	return name + " is not answering."
}

// Refused reports whether the service turned a write down and changed nothing,
// and what it said, without folders and addresses. After any other error the
// write may still have happened.
// exists reports that the title is already there.
func Refused(err error) (message string, exists, refused bool) {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || status.StatusCode < 300 || status.StatusCode >= 500 {
		return "", false, false
	}
	switch status.StatusCode {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return "", false, false
	}
	var failures []struct {
		ErrorMessage string `json:"errorMessage"`
		ErrorCode    string `json:"errorCode"`
	}
	if json.Unmarshal([]byte(status.Body), &failures) == nil && len(failures) > 0 {
		var messages []string
		for _, failure := range failures {
			// The code does not depend on the service's language.
			exists = exists || failure.ErrorCode == "MovieExistsValidator" || failure.ErrorCode == "SeriesExistsValidator"
			messages = append(messages, failure.ErrorMessage)
		}
		return RedactText(strings.Join(messages, " ")), exists, true
	}
	return RedactText(status.Message), false, true
}

// settingsReason is what a requester reads about settings they cannot change.
const settingsReason = "An administrator needs to update the server settings before this request can continue."

// checkProfile refuses to order with a quality profile that does not fit the
// version. A profile that lets a person without 4K access fetch 4K would get
// around what Silo's administrator allowed.
func (c *OrderClient) checkProfile(ctx context.Context, id int, uhd, existing bool) error {
	profiles, err := get[[]QualityProfileResource](ctx, c, "/api/v3/qualityprofile")
	if err != nil {
		return err
	}
	i := slices.IndexFunc(profiles, func(p QualityProfileResource) bool { return p.ID == id })
	if i < 0 {
		return &BlockedError{
			Reason: settingsReason,
			Detail: c.name() + " no longer has the chosen quality profile.",
		}
	}
	problem := profiles[i].Misfit(uhd)
	if problem == "" {
		return nil
	}
	blocked := &BlockedError{
		Reason: settingsReason,
		Detail: fmt.Sprintf("%s: the quality profile “%s” %s.", c.name(), profiles[i].Name, problem),
	}
	if existing {
		blocked.Detail = fmt.Sprintf("%s already has this title with the quality profile “%s”, which %s.", c.name(), profiles[i].Name, problem)
	}
	return blocked
}

// WantsSearch reports whether the service searches for new orders.
func (c *OrderClient) WantsSearch() bool {
	return c.in.SearchOnAdd && (c.kind == "sonarr" || c.in.MonitorMovies)
}

// instanceFor applies anime overrides to a copy of the server settings.
func (c *OrderClient) instanceFor(anime bool) Instance {
	in := c.in
	if anime && in.AnimeEnabled {
		if in.AnimeRootFolder != "" {
			in.RootFolder = in.AnimeRootFolder
		}
		if in.AnimeQualityProfileID > 0 {
			in.QualityProfileID = in.AnimeQualityProfileID
		}
		if len(in.AnimeTags) > 0 {
			in.Tags = in.AnimeTags
		}
		if c.kind == "sonarr" && !in.FixedSeriesType {
			in.SeriesType = "anime"
		}
	}
	return in
}

func (c *OrderClient) checkSettings(in Instance) error {
	if in.QualityProfileID <= 0 || in.RootFolder == "" {
		return &BlockedError{
			Reason: settingsReason,
			Detail: "Choose a quality profile and a root folder for " + c.name() + " in the plugin's settings.",
		}
	}
	return nil
}

// queueState reads what the queue says about a unit that misses files. ok is
// false when the queue has nothing to say.
func (c *OrderClient) queueState(ctx context.Context, note *OrderNote, queue []QueueResource) (Unit, bool) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	// An old failure says nothing while another download is running.
	alive := slices.DeleteFunc(slices.Clone(queue), QueueResource.failed)
	switch {
	case len(alive) > 0:
		return Unit{State: Downloading, Progress: EvaluateProgress(alive)}, true
	case len(queue) == 0:
		return Unit{}, false
	case redownloadsFailed(ctx, c.client):
		return Unit{State: Retrying}, true
	case c.now().Sub(note.SearchedAt) < 10*time.Minute:
		return Unit{State: Wanted}, true // a new search has not found anything yet
	}
	return Unit{State: Failed}, true
}

// serviceCommand is one entry of GET /api/v3/command. A finished command stays
// listed for about five minutes.
type serviceCommand struct {
	Name   string    `json:"name"`
	Status string    `json:"status"`
	Queued time.Time `json:"queued"`
	Body   struct {
		MovieIDs     []int `json:"movieIds"`
		SeriesID     int   `json:"seriesId"`
		SeasonNumber *int  `json:"seasonNumber"`
		EpisodeIDs   []int `json:"episodeIds"`
	} `json:"body"`
}

// recentCommands returns the commands that wait or run, and those sent since
// the note's unconfirmed search.
func (c *OrderClient) recentCommands(ctx context.Context, note *OrderNote) ([]serviceCommand, error) {
	commands, err := get[[]serviceCommand](ctx, c, "/api/v3/command")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(commands, func(cmd serviceCommand) bool {
		if strings.EqualFold(cmd.Status, "queued") || strings.EqualFold(cmd.Status, "started") {
			return false
		}
		// The service's clock can be a little behind.
		return note.Sent != WriteSearch || cmd.Queued.Before(note.SentAt.Add(-time.Minute))
	}), nil
}

// Misfit says why the profile does not suit a version, or "". Radarr and
// Sonarr go by a group's own switch and ignore those of the qualities in it.
func (p QualityProfileResource) Misfit(uhd bool) string {
	known, has4K := false, false
	var walk func(items []qualityItem, allowed bool)
	walk = func(items []qualityItem, allowed bool) {
		for _, item := range items {
			if !item.Allowed && !allowed {
				continue
			}
			if len(item.Items) > 0 {
				walk(item.Items, true)
				continue
			}
			known = known || item.Quality.Resolution > 0
			has4K = has4K || item.Quality.Resolution >= 2160
		}
	}
	walk(p.Items, false)
	switch {
	case uhd && known && !has4K:
		return "does not allow 4K"
	case !uhd && has4K:
		return "allows 4K"
	}
	return ""
}
