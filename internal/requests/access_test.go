package requests

import (
	"net/http"
	"slices"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

const off = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_OFF

// changes counts what reached the services.
func (w *world) changes() int {
	return len(w.radarr.Writes()) + len(w.radarr4.Writes()) + len(w.sonarr.Writes()) + len(w.sonarr4.Writes())
}

// Every kind of change in Radarr or Sonarr, up to the moment before it is
// sent. A permission that changes at that moment has to stop it.
var outsideWrites = map[string]struct {
	permission string
	// prepare returns the request. Its next look sends the change.
	prepare func(w *world) string
	// placed reports whether the order was placed exactly once.
	placed func(w *world) bool
}{
	"adding a movie": {"request", func(w *world) string { return w.request(alice, dune, nil) },
		func(w *world) bool { return w.radarr.Count(addMovie) == 1 && len(w.radarr.Commands()) == 1 }},
	"adding a movie again after a retry": {"request", func(w *world) string {
		id := w.request(alice, dune, nil)
		w.deliver()
		w.radarr.Delete(438631)
		w.pass(time.Hour)
		w.do(boss, kindRetry, id)
		return id
	}, func(w *world) bool { return w.radarr.Count(addMovie) == 2 }},
	"adding the second version": {"request.4k", func(w *world) string {
		w.radarr4.Intercept = down
		id := w.request(alice, dune, []string{standard, uhd})
		w.deliver() // Standard is ordered, and the record is working
		w.radarr4.Intercept = nil
		return id
	}, func(w *world) bool { return w.radarr.Count(addMovie) == 1 && w.radarr4.Count(addMovie) == 1 }},
	"turning a movie's monitoring back on": {"request", func(w *world) string {
		w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD})
		return w.request(alice, dune, nil)
	}, func(w *world) bool { return w.radarr.Count(editMovie) == 1 && len(w.radarr.Commands()) == 1 }},
	"turning an unreleased movie's monitoring back on": {"request", func(w *world) string {
		w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Release: start.AddDate(1, 0, 0)})
		return w.request(alice, dune, nil)
	}, func(w *world) bool { return w.radarr.Count(editMovie) == 1 && len(w.radarr.Commands()) == 0 }},
	"searching for a released movie": {"request", func(w *world) string {
		w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD, Monitored: true, Release: start.Add(time.Hour)})
		id := w.request(alice, dune, nil)
		w.deliver()
		w.shows(id, waiting, "Not released yet")
		return id
	}, func(w *world) bool { return len(w.radarr.Commands()) == 1 }},
	"adding a series": {"request", func(w *world) string { return w.request(alice, arcane, nil, 1) },
		func(w *world) bool { return w.sonarr.Count(addSeries) == 1 && len(w.sonarr.Commands()) == 1 }},
	"adding a season that has not aired": {"request", func(w *world) string {
		existing := arcaneIn()
		existing.Profile, existing.Monitored = arrtest.ProfileHD, true
		w.sonarr.Put(existing)
		return w.request(alice, arcane, nil, 3)
	}, func(w *world) bool { return w.sonarr.Count("PUT /api/v3/series/201") == 1 }},
	"adding a season Sonarr lists later": {"request", func(w *world) string {
		all := arcaneIn()
		existing := all
		existing.Profile, existing.Monitored = arrtest.ProfileHD, true
		existing.Episodes = slices.Clone(all.Episodes[:6])
		w.sonarr.Put(existing)
		id := w.request(alice, arcane, nil, 3)
		w.pass(time.Hour)
		w.shows(id, waiting, "Not released yet")
		w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes = all.Episodes })
		return id
	}, func(w *world) bool { return w.sonarr.Count("PUT /api/v3/series/201") == 1 }},
	"adding a season beside one that is searched": {"request", func(w *world) string {
		all := arcaneIn()
		existing := all
		existing.Profile, existing.Monitored = arrtest.ProfileHD, true
		existing.Episodes = slices.Clone(all.Episodes[:6])
		w.sonarr.Put(existing)
		id := w.request(alice, arcane, nil, 2, 3)
		w.deliver()
		w.shows(id, working, "Searching")
		w.sonarr.Change(arcTVDB, func(s *arrtest.Series) { s.Episodes = all.Episodes })
		return id
	}, func(w *world) bool { return w.sonarr.Count("PUT /api/v3/series/201") == 2 }},
}

func TestNothingIsSentOnceApprovalIsNeeded(t *testing.T) {
	for name, test := range outsideWrites {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := test.prepare(w)
			before := w.changes()
			w.host.grants[alice][test.permission] = needsAsking
			w.pass(30 * time.Hour)
			if got := w.changes(); got != before {
				t.Fatalf("%d changes were sent for a request nobody approved", got-before)
			}
			w.shows(id, waiting, "Waiting for approval")
			w.offers(id, actApprove, actDecline, actCancel)
			if data, err := decodeData(w.record(id).RequestRecord); err != nil || slices.ContainsFunc(data.Orders, func(o *order) bool { return o.Note.Sent != "" }) {
				t.Errorf("the request looks as if a change were on its way (%v)", err)
			}
			if told := slices.IndexFunc(w.host.told, func(s string) bool { return s[:len("approvers submitted")] == "approvers submitted" }); told < 0 {
				t.Errorf("nobody was asked to approve it: %q", w.host.told)
			}

			if resp := w.do(boss, kindApprove, id); resp.GetDone() == nil {
				t.Fatalf("approve: %v", resp)
			}
			w.pass(time.Hour)
			if !test.placed(w) {
				t.Errorf("after the approval the services got %v %v %v, searches %v %v", w.radarr.Writes(), w.radarr4.Writes(), w.sonarr.Writes(), w.radarr.Commands(), w.sonarr.Commands())
			}
		})
	}
}

func TestNothingIsSentOnceThePermissionIsOff(t *testing.T) {
	for name, test := range outsideWrites {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := test.prepare(w)
			before := w.changes()
			w.host.grants[alice][test.permission] = off
			w.pass(30 * time.Hour)
			if got := w.changes(); got != before {
				t.Fatalf("%d changes were sent for someone who may not request", got-before)
			}
			w.shows(id, ended, "Stopped")
			w.offers(id, actRetry)
			// Allowed again, a retry places the order.
			w.host.grants[alice][test.permission] = allowed
			w.do(boss, kindRetry, id)
			w.pass(time.Hour)
			if !test.placed(w) {
				t.Errorf("after a retry the services got %v %v %v, searches %v %v", w.radarr.Writes(), w.radarr4.Writes(), w.sonarr.Writes(), w.radarr.Commands(), w.sonarr.Commands())
			}
		})
	}
}

// The permission changes after a first change was sent and before the next.
func TestPermissionChangesBetweenTwoChanges(t *testing.T) {
	for name, level := range map[string]pluginv1.RequestPermissionLevel{"needs approval": needsAsking, "off": off} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD})
			w.radarr.Applied = func(write string) bool {
				if write == editMovie {
					w.host.mu.Lock()
					defer w.host.mu.Unlock()
					w.host.grants[alice]["request"] = level
				}
				return true
			}
			id := w.request(alice, dune, nil)
			w.pass(time.Hour)
			if got := w.radarr.Commands(); len(got) != 0 {
				t.Fatalf("searched after the permission changed: %v", got)
			}
			w.host.grants[alice]["request"] = allowed
			if level == needsAsking {
				w.do(boss, kindApprove, id)
			} else {
				w.do(boss, kindRetry, id)
			}
			w.pass(time.Hour)
			w.shows(id, working, "Searching")
			if a, b := w.radarr.Count(editMovie), len(w.radarr.Commands()); a != 1 || b != 1 {
				t.Errorf("%d edits and %d searches, want one each", a, b)
			}
		})
	}
}

// Silo and the plugin can disagree for a moment about who needs approval.
func TestApprovalNoLongerNeededWhenItWasWritten(t *testing.T) {
	w := newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	id := w.request(alice, dune, nil)
	w.shows(id, waiting, "Waiting for approval")
	w.deliver()
	w.deliver()
	if got := w.radarr.Writes(); len(got) != 0 {
		t.Fatalf("sent %v without approval", got)
	}

	w = newWorld(t)
	w.host.grants[alice]["request"] = needsAsking
	viewer := w.viewer(alice)
	w.host.grants[alice]["request"] = allowed // between the call and the commit
	w.host.call = &hostCall{token: "token", person: alice, kind: kindCreate, title: dune}
	resp, err := w.plugin.Act(t.Context(), &pluginv1.RequestActionRequest{Kind: kindCreate, Title: dune, Viewer: viewer, ActToken: "token"})
	if err != nil || resp.GetDone().GetMessage() != "Requested." {
		t.Fatalf("Act: %v, %v", resp, err)
	}
	w.pass(time.Minute)
	w.shows(resp.GetDone().GetRecordIds()[0], working, "Searching")
}

// A crash between asking the host and sending leaves a note. The look after it
// must not take the note for permission.
func TestCrashAfterTheIntentThenPermissionOff(t *testing.T) {
	w := newWorld(t)
	id := w.request(alice, dune, nil)
	w.radarr.Intercept = func(rw http.ResponseWriter, r *http.Request) bool { return r.Method == http.MethodPost && down(rw, r) }
	w.deliver()
	w.radarr.Intercept = nil
	w.restart()
	w.host.grants[alice]["request"] = needsAsking
	w.pass(time.Hour)
	w.shows(id, waiting, "Waiting for approval")
	if got := w.radarr.Count(addMovie); got != 0 {
		t.Errorf("%d adds without approval", got)
	}
}
