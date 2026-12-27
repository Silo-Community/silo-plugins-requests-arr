package requests

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

func create(title *pluginv1.RequestTitle, seasons ...int32) *pluginv1.RequestActionRequest {
	return &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Seasons: seasons, Interactive: true}
}

func options(form *pluginv1.RequestForm, id string) []string {
	for _, field := range form.GetFields() {
		if field.GetId() == id {
			var out []string
			for _, option := range field.GetOptions() {
				text := option.GetLabel()
				if option.GetDisabledReason() != "" {
					text += " (" + option.GetDisabledReason() + ")"
				}
				out = append(out, text)
			}
			return out
		}
	}
	return nil
}

func TestTheFormAsksForVersionAndSeasons(t *testing.T) {
	w := newWorld(t)
	form := w.act(alice, create(arcane)).GetForm()
	if form == nil || len(form.GetFields()) != 2 {
		t.Fatalf("form = %v", form)
	}
	if got := options(form, fieldVersions); !slices.Equal(got, []string{"Standard", "4K"}) {
		t.Errorf("versions = %v", got)
	}
	version := form.GetFields()[0]
	if got := version.GetOptions()[1].GetPermission(); got != requestsystem.Permission4K {
		t.Errorf("4K needs %q", got)
	}
	if got := stringsOf(version.GetDefaultValue()); !slices.Equal(got, []string{standard}) {
		t.Errorf("default = %v, want Standard", got)
	}

	// What there is no choice in is not asked for.
	w.configure(func(s settings) { delete(s, "radarr_4k") })
	if resp := w.act(alice, create(dune)); resp.GetDone() == nil {
		t.Errorf("a movie in one version was not requested at once: %v", resp)
	}
}

func Test4KIsOnlyOfferedToThoseWhoMayHaveIt(t *testing.T) {
	w := newWorld(t)
	delete(w.host.grants[alice], requestsystem.Permission4K)
	form := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Preview: true}).GetForm()
	if len(form.GetFields()) != 1 || form.GetFields()[0].GetId() != fieldSeasons {
		t.Errorf("a series in one version asks for %v, want only the seasons", form)
	}
	resp := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Interactive: true, Values: values(fieldSeasons, anys("1"))})
	if resp.GetDone() == nil {
		t.Errorf("that form was answered with %v", resp)
	}
	resp = w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Values: values(fieldVersions, anys(uhd))})
	if got := resp.GetRefused().GetMessage(); got != "You do not have permission to request 4K." {
		t.Errorf("answer = %v", resp)
	}
	if resp := w.act(alice, create(dune)); resp.GetDone() == nil {
		t.Errorf("a movie in one version was not requested at once: %v", resp)
	}
	w.configure(func(s settings) { delete(s, "radarr_4k") })
	resp = w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Values: values(fieldVersions, anys(uhd))})
	if got := resp.GetInvalid().GetFieldErrors()[fieldVersions]; got != "4K cannot be requested." {
		t.Errorf("answer without a 4K server = %v", resp)
	}
}

func TestPreviewWritesNothing(t *testing.T) {
	w := newWorld(t)
	w.configure(func(s settings) { delete(s, "radarr_4k") })
	req := create(dune)
	req.Preview = true
	if resp := w.act(alice, req); resp.GetForm() == nil {
		t.Errorf("answer = %v, want a form", resp)
	}
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, arcane, nil)
	for _, kind := range []pluginv1.RequestActionKind{kindApprove, kindDecline, kindCancel} {
		if resp := w.act(boss, &pluginv1.RequestActionRequest{Kind: kind, RecordId: id, Preview: true}); resp.GetForm() == nil {
			t.Errorf("preview of %v = %v, want a form", kind, resp)
		}
	}
}

func TestSeasonsFromTheForm(t *testing.T) {
	for text, want := range map[string][]int32{
		"1, 3-5": {1, 3, 4, 5}, "2 – 3": {2, 3}, "0": {0}, " 2,2 ;1": {1, 2}, "": nil,
	} {
		w := newWorld(t)
		resp := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Interactive: true,
			Values: values(fieldVersions, anys(standard), fieldSeasons, text)})
		if resp.GetDone() == nil {
			t.Errorf("%q: %v", text, resp)
			continue
		}
		if got := w.record(resp.GetDone().GetRecordIds()[0]).Seasons; !slices.Equal(got, want) {
			t.Errorf("%q became seasons %v, want %v", text, got, want)
		}
	}
	for _, text := range []string{"all", "3-1", "1-2000000", "1-", "-3", "1-40"} {
		w := newWorld(t)
		resp := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Interactive: true,
			Values: values(fieldVersions, anys(standard), fieldSeasons, text)})
		if resp.GetInvalid().GetFieldErrors()[fieldSeasons] == "" {
			t.Errorf("%q was taken: %v", text, resp)
		}
	}
}

func TestATitleIsRequestedOnce(t *testing.T) {
	refusal := func(w *world, p person, title *pluginv1.RequestTitle, versions []string, seasons ...int32) string {
		req := &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Seasons: seasons}
		if versions != nil {
			req.Values = values(fieldVersions, anys(versions...))
		}
		return w.act(p, req).GetRefused().GetMessage()
	}
	w := newWorld(t)
	w.request(alice, dune, nil)
	if got := refusal(w, bob, dune, nil); got != "“Dune” (2021) is already requested." {
		t.Errorf("same version: %q", got)
	}
	if got := options(w.act(bob, create(dune)).GetForm(), fieldVersions); !slices.Equal(got, []string{"Standard (Already requested)", "4K"}) {
		t.Errorf("the form offers %v", got)
	}
	w.request(bob, dune, []string{uhd})
	if got := refusal(w, boss, dune, []string{uhd}); got != "“Dune” (2021) is already requested in 4K." {
		t.Errorf("same version: %q", got)
	}
	if got := w.act(boss, create(dune)).GetRefused().GetMessage(); got != "“Dune” (2021) is already requested." {
		t.Errorf("nothing left to ask for: %q", got)
	}

	w.request(alice, arcane, nil, 1)
	w.request(bob, arcane, nil, 2)
	if got := refusal(w, boss, arcane, nil, 2, 3); got != "Season 2 of “Arcane” (2021) is already requested. Request the other seasons instead." {
		t.Errorf("overlapping seasons: %q", got)
	}
	if got := refusal(w, boss, arcane, nil); !strings.HasPrefix(got, "Seasons 1 and 2 of “Arcane” (2021) are already requested.") {
		t.Errorf("whole series over seasons: %q", got)
	}
	w.request(boss, arcane, []string{uhd})
	if got := refusal(w, alice, arcane, []string{uhd}, 3); got != "The whole series “Arcane” (2021) is already requested in 4K." {
		t.Errorf("a season of a requested series: %q", got)
	}
}

func TestRetryRespectsOverlappingSeriesRequests(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second []int32
	}{
		{"retry season", []int32{1}, nil},
		{"retry whole series", nil, []int32{1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorld(t)
			id := w.request(bob, arcane, nil, test.first...)
			w.deliver()
			w.sonarr.Delete(arcTVDB)
			w.pass(3 * time.Hour)
			w.offers(id, actRetry)
			other := w.request(alice, arcane, nil, test.second...)
			if got := w.do(boss, kindRetry, id); got.GetRefused().GetCode() != requestsystem.RefusedRequested {
				t.Fatalf("retry while covered by another request: %v", got)
			}
			w.shows(id, ended, "Removed before arrival")
			w.do(alice, kindCancel, other)
			if got := w.do(boss, kindRetry, id); got.GetDone() == nil {
				t.Errorf("retry after cancellation: %v", got)
			}
		})
	}
}

// Two people can ask at the same moment. Neither sees the other's request, and
// the host's unique keys decide.
func TestTwoPeopleAtOnce(t *testing.T) {
	w := newWorld(t)
	w.host.before = func() error {
		w.host.before = nil
		call := w.host.call
		w.request(bob, dune, nil)
		w.host.call = call
		return nil
	}
	w.host.call = &hostCall{token: "token", person: alice, kind: kindCreate, title: dune}
	resp, err := w.plugin.Act(t.Context(), &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Viewer: w.viewer(alice), ActToken: "token"})
	if err != nil || resp.GetRefused().GetMessage() != "“Dune” (2021) is already requested." {
		t.Errorf("answer = %v, %v", resp, err)
	}
}

func TestWhatIsThereIsNotRequested(t *testing.T) {
	w := newWorld(t)
	w.inLibrary(dune, movieFacts(1080))
	w.inLibrary(arcane, seriesFacts(season(1, 1080)))
	if got := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune}).GetRefused().GetMessage(); got != "“Dune” (2021) is already in your library." {
		t.Errorf("movie: %q", got)
	}
	if got := options(w.act(alice, create(dune)).GetForm(), fieldVersions); !slices.Equal(got, []string{"Standard (Already in your library)", "4K"}) {
		t.Errorf("the form offers %v", got)
	}
	if got := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane, Seasons: []int32{1}}).GetRefused().GetMessage(); got != "Season 1 of “Arcane” (2021) is already in your library." {
		t.Errorf("season: %q", got)
	}
	w.request(alice, arcane, nil, 1, 2)
	// What someone cannot open is not theirs, and the answer does not tell.
	w.host.hidden[bob] = true
	w.request(bob, dune, nil)
}

func TestApproval(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request.4k"] = needsAsking
	resp := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Values: values(fieldVersions, anys(standard, uhd))})
	if got := resp.GetDone().GetMessage(); got != "Sent for approval." {
		t.Errorf("message = %q", got)
	}
	id := resp.GetDone().GetRecordIds()[0]
	w.deliver()
	w.shows(id, waiting, "Waiting for approval")
	w.offers(id, actApprove, actDecline, actCancel)
	w.told("approvers submitted: “Dune” (2021) was requested in Standard and 4K and is waiting for approval.")
	if got := w.changes(); got != 0 {
		t.Fatalf("%d changes before the approval", got)
	}
	if resp := w.do(boss, kindApprove, id); resp.GetDone() == nil {
		t.Fatalf("approve: %v", resp)
	}
	w.deliver()
	w.shows(id, working, "Searching")
	w.offers(id, actCancel)
	w.told("requester approved: Your request for “Dune” (2021) was approved.")
	// The button is still on someone's screen.
	if resp := w.do(boss, kindApprove, id); resp.GetStale().GetRecordId() != id {
		t.Errorf("approved twice: %v", resp)
	}
}

func TestDecline(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, dune, nil)
	form := w.act(boss, &pluginv1.RequestActionRequest{Kind: kindDecline, RecordId: id, Interactive: true, Preview: true}).GetForm()
	if len(form.GetFields()) != 1 || form.GetFields()[0].GetId() != fieldReason {
		t.Fatalf("form = %v", form)
	}
	if resp := w.do(boss, kindDecline, id, fieldReason, "Too long.\u0007 Ask again\nin summer."); resp.GetDone() == nil {
		t.Fatalf("decline: %v", resp)
	}
	w.shows(id, ended, "Declined")
	w.offers(id)
	if got := w.record(id).Reason; got != "Too long. Ask again in summer." {
		t.Errorf("reason = %q", got)
	}
	w.deliver()
	w.told("requester declined: Your request for “Dune” (2021) was declined. Too long. Ask again in summer.")
	if w.record(id).DueAt != nil || w.changes() != 0 {
		t.Error("a declined request is still worked on")
	}
	w.request(bob, dune, nil)
}

func TestCancel(t *testing.T) {
	w := newWorld(t)
	early := w.request(alice, dune, nil)
	w.do(alice, kindCancel, early)
	w.shows(early, ended, "Cancelled")
	w.deliver()
	if got := w.changes(); got != 0 {
		t.Fatalf("%d changes for a cancelled request", got)
	}
	late := w.request(alice, dune, nil)
	w.deliver()
	w.do(alice, kindCancel, late)
	if got := w.record(late).Detail; got != "It was already sent and may still download." {
		t.Errorf("detail = %q", got)
	}
	if w.radarr.Movie(438631) == nil {
		t.Error("cancelling removed the title from Radarr")
	}
}

// Someone presses a button while the plugin saves its own work.
func TestActionMeetsThePluginsOwnWrite(t *testing.T) {
	for _, kind := range []pluginv1.RequestActionKind{kindApprove, kindDecline, kindCancel} {
		w := newWorld(t)
		w.host.grants[alice]["request"] = needsAsking
		id := w.request(alice, dune, nil)
		w.host.before = func() error {
			w.host.before = nil
			_, _, err := w.host.Commit(t.Context(), update(w.record(id).RequestRecord), "")
			return err
		}
		if resp := w.do(boss, kind, id); resp.GetDone() == nil {
			t.Errorf("%v: %v", kind, resp)
		}
	}
}

// What did not arrive ends with the request, and what did stays available.
// Apps have their own words for the usual states and buttons, in the language
// of whoever looks.
func TestUsualWordsAreLeftToTheApps(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, dune, nil)
	check := func(phase pluginv1.RequestPhase) {
		t.Helper()
		r := w.record(id)
		if r.Phase != phase || r.Label != "" {
			t.Errorf("the request shows %v %q, want %v and no word", r.Phase, r.Label, phase)
		}
		for _, action := range r.Actions {
			if action.Label != "" {
				t.Errorf("the button for %v says %q", action.Kind, action.Label)
			}
		}
	}
	check(waiting)
	w.do(boss, kindApprove, id)
	w.inLibrary(dune, movieFacts(1080))
	w.pass(time.Minute)
	check(done)
	w.inLibrary(dune, movieFacts())
	w.pass(time.Minute)
	check(removed)
}

func TestPartsEndWithTheRequest(t *testing.T) {
	both := []string{standard, uhd}
	for name, test := range map[string]struct {
		end  func(w *world) string
		want []string
	}{
		"declined": {func(w *world) string {
			w.host.grants[alice]["request"] = needsAsking
			id := w.request(alice, dune, both)
			w.do(boss, kindDecline, id, fieldReason, "Too long.")
			return id
		}, []string{"Standard: ENDED  0/0", "4K: ENDED  0/0"}},
		"withdrawn while it waits": {func(w *world) string {
			w.host.grants[alice]["request"] = needsAsking
			id := w.request(alice, dune, nil)
			w.do(alice, kindCancel, id)
			return id
		}, []string{"Standard: ENDED Cancelled 0/0"}},
		"cancelled with one version there and one on its way": {func(w *world) string {
			id := w.request(alice, dune, both)
			w.deliver()
			w.radarr4.SetQueue(arrtest.Download{ID: "a", EntryID: 101, Status: "downloading", State: "downloading", Size: 1000, Left: 400})
			w.pass(time.Minute)
			w.inLibrary(dune, movieFacts(1080))
			if part := w.record(id).Parts[1]; part.Phase != working || part.Done != 600 {
				t.Fatalf("the 4K part = %v, want a download", part)
			}
			w.do(alice, kindCancel, id)
			return id
		}, []string{"Standard: DONE  0/0", "4K: ENDED Cancelled 0/0"}},
	} {
		w := newWorld(t)
		id := test.end(w)
		for _, when := range []string{"at once", "later"} {
			var got []string
			for _, p := range w.record(id).Parts {
				phase := strings.TrimPrefix(p.Phase.String(), "REQUEST_PHASE_")
				got = append(got, fmt.Sprintf("%s: %s %s %d/%d", p.Label, phase, p.Detail, p.Done, p.Total))
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("%s, %s: parts = %q, want %q", name, when, got, test.want)
			}
			w.pass(time.Hour)
		}
	}
}

func TestLimit(t *testing.T) {
	w := newWorld(t)
	w.host.limits[alice] = map[string]int{"request.4k": 0}
	resp := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Values: values(fieldVersions, anys(standard, uhd))})
	if got := resp.GetRefused().GetMessage(); got != "You have no 4K requests left for now." {
		t.Errorf("answer = %v", resp)
	}
	w.request(alice, dune, nil)
}

func TestDescribe(t *testing.T) {
	w := newWorld(t)
	describe := func() *pluginv1.DescribeRequestSystemResponse {
		resp, err := w.plugin.Describe(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := requestsystem.ValidateDescription(resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if got := describe(); !got.GetReady() || len(got.GetPermissions()) != 1 || !slices.Equal(got.GetPermissions()[0].GetMediaTypes(), []string{movie, series}) {
		t.Errorf("description = %v", got)
	}
	w.configure(func(s settings) { delete(s, "radarr_4k"); delete(s, "sonarr") }) // a 4K Sonarr alone offers nothing
	if got := describe(); !slices.Equal(got.GetMediaTypes(), []string{movie}) || len(got.GetPermissions()) != 0 {
		t.Errorf("description = %v", got)
	}
	if got := w.act(alice, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: arcane}).GetRefused().GetCode(); got != "not_set_up" {
		t.Errorf("a series was answered with %q", got)
	}
	w.configure(func(s settings) { delete(s, "radarr") })
	if got := describe(); got.GetReady() || got.GetProblem() == "" {
		t.Errorf("description without a service = %v", got)
	}
}

// Older apps show none of the plugin's words and go by these two codes.
func TestRefusalCodesOlderAppsKnow(t *testing.T) {
	w := newWorld(t)
	w.inLibrary(dune, movieFacts(1080, 2160))
	w.request(alice, arcane, nil)
	code := func(title *pluginv1.RequestTitle, preview bool) string {
		return w.act(bob, &pluginv1.RequestActionRequest{Kind: kindCreate, Title: title, Preview: preview, Interactive: preview}).GetRefused().GetCode()
	}
	for _, preview := range []bool{false, true} {
		if got := code(dune, preview); got != "already_available" {
			t.Errorf("preview %v of a title that is there: %q", preview, got)
		}
	}
	if got := code(arcane, false); got != "already_requested" {
		t.Errorf("a requested title: %q", got)
	}
	// Neither person saw the other's request, and the host refused the second.
	if got := refuseProblem(&pluginv1.RequestCommitProblem{Code: problemDuplicate}, arcane).GetRefused().GetCode(); got != "already_requested" {
		t.Errorf("a duplicate: %q", got)
	}
}
