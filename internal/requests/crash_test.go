package requests

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr/arrtest"
)

// fuse ends the plugin's process at one point of its work. Every save in Silo
// and every change in a service counts twice: the process can end just before
// it happens, or after it happened and before the plugin knows.
type fuse struct {
	left int // points to pass; negative never ends it
	dead func(bool)
}

func (f *fuse) burn() error {
	if f.left == 0 {
		f.dead(true)
		return errDead
	}
	f.left--
	return nil
}

// arm connects the fuse to the host and to the services.
func (w *world) arm(points int) *fuse {
	f := &fuse{left: points, dead: func(dead bool) {
		w.host.mu.Lock()
		defer w.host.mu.Unlock()
		w.host.dead = dead
	}}
	isDead := func() bool {
		w.host.mu.Lock()
		defer w.host.mu.Unlock()
		return w.host.dead
	}
	step := func() error {
		if isDead() {
			return errDead
		}
		return f.burn()
	}
	w.host.before, w.host.after = step, step
	for _, s := range w.services() {
		s.Intercept(func(rw http.ResponseWriter, r *http.Request) bool {
			if isDead() || r.Method != http.MethodGet && step() != nil {
				return down(rw, r)
			}
			return false
		})
		s.Applied(func(string) bool { return step() == nil })
	}
	return f
}

func TestCrashAtEveryPoint(t *testing.T) {
	existing := func(w *world) {
		series := arcaneIn()
		series.Profile = arrtest.ProfileHD
		series.Seasons = map[int]bool{1: true}
		for _, e := range series.Episodes {
			e.Monitored, e.HasFile = e.Season == 1, e.Season == 1
		}
		w.sonarr.Put(series)
	}
	for name, test := range map[string]struct {
		prepare func(w *world)
		request func(w *world) string
	}{
		"new movie": {func(*world) {}, func(w *world) string { return w.request(alice, dune, nil) }},
		"both versions": {func(*world) {}, func(w *world) string {
			return w.request(alice, dune, []string{standard, uhd})
		}},
		"movie whose file was deleted": {func(w *world) {
			w.radarr.Put(arrtest.Movie{TMDBID: 438631, Title: "Dune", Profile: arrtest.ProfileHD})
		}, func(w *world) string { return w.request(alice, dune, nil) }},
		"new series":              {func(*world) {}, func(w *world) string { return w.request(alice, arcane, nil) }},
		"seasons of a new series": {func(*world) {}, func(w *world) string { return w.request(alice, arcane, nil, 1, 2) }},
		"seasons of a new series matched by air date": {func(*world) {}, func(w *world) string {
			return w.pick(alice, false, []string{standard}, "1", "2").GetDone().GetRecordIds()[0]
		}},
		"seasons of a series that is there": {existing, func(w *world) string {
			return w.request(alice, arcane, nil, 1, 2, 3)
		}},
		"whole series that is there": {existing, func(w *world) string { return w.request(alice, arcane, nil) }},
		"movie a rule sends elsewhere": {func(w *world) { w.addRadarr("kids", standard) }, func(w *world) string {
			return w.requestBy(alice, dune, []string{standard, uhd}, toServer(standard, "more_radarr/kids"))
		}},
		"seasons a rule sends elsewhere": {func(w *world) { w.addSonarr("anime", standard) }, func(w *world) string {
			return w.requestBy(alice, arcane, []string{standard}, toServer(standard, "more_sonarr/anime"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(points int) (writes, searches []string, label string, crashed bool) {
				w := newWorld(t)
				test.prepare(w)
				id := test.request(w)
				f := w.arm(points)
				w.deliver()
				crashed = w.host.dead
				f.left = -1
				f.dead(false)
				w.restart()
				w.pass(time.Hour)
				for _, s := range w.services() {
					writes, searches = append(writes, s.Writes()...), append(searches, s.Commands()...)
				}
				return writes, searches, fmt.Sprint(w.record(id).Label, w.parts(id)), crashed
			}
			// What arrives without a crash is what has to arrive with one,
			// once and nothing else.
			writes, searches, label, _ := run(-1)
			points := 0
			for ; ; points++ {
				gotWrites, gotSearches, gotLabel, crashed := run(points)
				if !crashed {
					break
				}
				if !slices.Equal(gotWrites, writes) {
					t.Errorf("crash at point %d: changes = %v, want %v", points, gotWrites, writes)
				}
				if !slices.Equal(gotSearches, searches) {
					t.Errorf("crash at point %d: searches = %v, want %v", points, gotSearches, searches)
				}
				if gotLabel != label {
					t.Errorf("crash at point %d: shows %s, want %s", points, gotLabel, label)
				}
			}
			if points < 6 {
				t.Errorf("only %d points were tried", points)
			}
		})
	}
}

// Two processes of the plugin can get the same record at once.
func TestTwoProcessesOnOneRecord(t *testing.T) {
	for range 20 {
		w := newWorld(t)
		id := w.request(alice, dune, []string{standard, uhd})
		other := New(func() Host { return w.host })
		other.now = w.clock.now
		other.settings.Store(&w.config)
		done := make(chan struct{})
		event := func() *pluginv1.HandleRequestEventsRequest {
			return &pluginv1.HandleRequestEventsRequest{Events: []*pluginv1.RequestEvent{w.event(&pluginv1.RequestRecordRef{Id: id, Revision: 1})}}
		}
		first, second := event(), event()
		go func() {
			defer close(done)
			_, _ = other.Handle(t.Context(), first)
		}()
		_, _ = w.plugin.Handle(t.Context(), second)
		<-done
		w.pass(time.Hour)
		w.shows(id, working, "Searching")
		for name, r := range map[string]*arrtest.Radarr{"Radarr": w.radarr, "4K Radarr": w.radarr4} {
			if a, b := r.Count(addMovie), len(r.Commands()); a != 1 || b != 1 {
				t.Fatalf("%s got %d adds and %d searches, want one each", name, a, b)
			}
		}
	}
}
