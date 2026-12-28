package requests

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/proto"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

const (
	// parallel is how many records are worked on at once.
	parallel = 4
	// spare is what must be left of a call to start on another record. What
	// is not started comes back.
	spare = 10 * time.Second
	// maxTries bounds how often a record that keeps changing is read again.
	maxTries = 5
)

// Handle works on the records the events are about. It looks at the current
// record, library and service each time, so an event that repeats or arrives
// late does no harm. An event is acknowledged once all its records were seen
// to.
func (s *Server) Handle(ctx context.Context, req *pluginv1.HandleRequestEventsRequest) (*pluginv1.HandleRequestEventsResponse, error) {
	host, err := s.connected()
	if err != nil {
		return nil, err
	}
	w := &worker{host: host, now: s.now, settings: s.current(), down: map[string]error{}}

	// Several events can be about one record.
	var ids []string
	isDue := map[string]bool{}
	about := map[string][]string{} // event ID to record IDs
	failed := map[string]bool{}    // event IDs
	for _, event := range req.GetEvents() {
		found, err := w.records(ctx, event)
		if err != nil {
			logProblem(ctx, slog.LevelError, "reading the requests of an event failed", "event", event.GetId(), "error", err)
			failed[event.GetId()] = true
			continue
		}
		about[event.GetId()] = found
		if due := event.GetRecordDue(); due != nil {
			isDue[due.GetId()] = true
		}
		for _, id := range found {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}

	var mu sync.Mutex
	settled := map[string]bool{}
	var group sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i, id := range ids {
		slots <- struct{}{}
		if deadline, ok := ctx.Deadline(); ctx.Err() != nil || i >= parallel && ok && time.Until(deadline) < spare {
			break
		}
		group.Go(func() {
			defer func() { <-slots }()
			seenTo, err := w.look(ctx, id, isDue[id])
			if err != nil {
				logProblem(ctx, slog.LevelError, "working on a request failed", "request", id, "error", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			settled[id] = seenTo
		})
	}
	group.Wait()

	out := &pluginv1.HandleRequestEventsResponse{}
	for _, event := range req.GetEvents() {
		if !failed[event.GetId()] && !slices.ContainsFunc(about[event.GetId()], func(id string) bool { return !settled[id] }) {
			out.HandledIds = append(out.HandledIds, event.GetId())
		}
	}
	return out, nil
}

// worker handles one batch of events with the settings it started with.
type worker struct {
	host     Host
	now      func() time.Time
	settings settings

	mu   sync.Mutex
	down map[string]error // services that did not answer in this batch
}

// records returns the records an event is about.
func (w *worker) records(ctx context.Context, event *pluginv1.RequestEvent) ([]string, error) {
	switch e := event.GetEvent().(type) {
	case *pluginv1.RequestEvent_RecordDue:
		return []string{e.RecordDue.GetId()}, nil
	case *pluginv1.RequestEvent_LibraryChanged:
		records, err := w.host.FindRecordsByTitle(ctx, e.LibraryChanged, false)
		if err != nil {
			return nil, err
		}
		var ids []string
		for _, record := range records {
			if record.GetPhase() != ended {
				ids = append(ids, record.GetId())
			}
		}
		return ids, nil
	case *pluginv1.RequestEvent_WatchlistRemoved:
		return nil, w.withdraw(ctx, e.WatchlistRemoved)
	case *pluginv1.RequestEvent_PersonRemoved:
		// Their records are gone, and with them everything that is still to
		// be done for them. Work under way stops at its next save.
		return nil, nil
	}
	return nil, nil // an event of a later version
}

// withdraw cancels what a person's watchlist asked for and nobody ordered yet.
func (w *worker) withdraw(ctx context.Context, event *pluginv1.RequestWatchlistRemoved) error {
	records, err := w.host.FindRecordsByTitle(ctx, event.GetTitle(), true)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.GetAccountId() != event.GetAccountId() || record.GetProfileId() != event.GetProfileId() {
			continue
		}
		err := w.retryStale(ctx, record.GetId(), func(record *pluginv1.RequestRecord, data *recordData) error {
			// An order that may be on its way is not called back.
			if data.Origin != "watchlist" || data.End != nil || data.sent() || !data.open() {
				return nil
			}
			data.End = &ending{Kind: endCancelled, Reason: "Removed from watchlist."}
			return w.save(ctx, record, data, time.Time{})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// retryStale runs do on the current record, and again when another change got
// in between. A record that is gone needs nothing.
func (w *worker) retryStale(ctx context.Context, id string, do func(*pluginv1.RequestRecord, *recordData) error) error {
	for range maxTries {
		records, err := w.host.GetRecords(ctx, []string{id})
		if err != nil || len(records) == 0 {
			return err
		}
		record := proto.CloneOf(records[0])
		data, err := decodeData(record)
		if err != nil {
			return err
		}
		if err := do(record, data); !errors.Is(err, errStale) {
			return err
		}
	}
	return errStale
}

// look works on one record. seenTo reports whether an event about it may be
// acknowledged. Silo then clears a due time that is still the old one, so a
// due record must have been saved with another or have none left; otherwise it
// has to come back, or nobody would look at it again.
func (w *worker) look(ctx context.Context, id string, due bool) (seenTo bool, err error) {
	seenTo = true
	err = w.retryStale(ctx, id, func(record *pluginv1.RequestRecord, data *recordData) error {
		j := &job{worker: w, record: record, data: data}
		if err := j.run(ctx); err != nil {
			return err
		}
		seenTo = !due || j.saved || j.record.GetDueAt() == nil
		return nil
	})
	return seenTo, err
}

// save writes what data says. due is when to look again; zero is never. The
// host drops an old due time when an event is acknowledged, so every save
// states it. record becomes the saved one.
func (w *worker) save(ctx context.Context, record *pluginv1.RequestRecord, data *recordData, due time.Time) error {
	j := &job{worker: w, record: record, data: data}
	return j.save(ctx, due)
}

// client returns the client for a service, or the error it already gave in
// this batch: a service that hangs should not cost every record a timeout.
func (w *worker) client(in slot, found *service) (*arr.OrderClient, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.down[in.key]; err != nil {
		return nil, err
	}
	return arr.NewOrderClient(in.kind, found.Instance, w.now), nil
}

// markDown remembers a service that cannot be used. An answer about one title,
// even an error, does not count.
func (w *worker) markDown(in slot, err error) {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok && status.StatusCode != http.StatusUnauthorized && status.StatusCode != http.StatusForbidden {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.down[in.key] = err
}
