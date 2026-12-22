// Package report tells a duckfunnel who entered each sequence and which emails went to whom, so that what those people
// did next can be measured. The store keeps each report until duckfunnel takes it, and nothing waits for one to go.
package report

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	duckfunnel "github.com/meoyawn/duckfunnel/sdk/go"
	"github.com/meoyawn/pochta/internal/store"
)

const (
	batch    = 100
	interval = time.Minute
	// patience is how long a pass keeps asking a duckfunnel that is down.
	patience = 30 * time.Second
	timeout  = 10 * time.Second
)

// Reporter sends what the store keeps for duckfunnel, one pass at a time. A nil one has no duckfunnel to tell.
type Reporter struct {
	store  *store.Store
	client *duckfunnel.Client
	log    *slog.Logger
	mu     sync.Mutex
}

// New makes a reporter that sends to the duckfunnel at origin with the ID and secret of a server client.
func New(data *store.Store, origin *url.URL, id, secret string, log *slog.Logger) *Reporter {
	return &Reporter{store: data, log: log, client: duckfunnel.New(origin, id, secret, duckfunnel.Options{
		Client: &http.Client{
			Timeout: timeout,
			// The secret goes to duckfunnel and nowhere it points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	})}
}

// Run passes every interval until ctx ends.
func (r *Reporter) Run(ctx context.Context) {
	if r == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		r.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass sends every report, and leaves what duckfunnel can't take now to the next pass.
func (r *Reporter) Pass(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	patient, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	for {
		reports, err := r.store.Unreported(patient, batch)
		if err == nil {
			err = r.tell(patient, reports)
		}
		if err != nil && ctx.Err() == nil {
			r.log.WarnContext(ctx, "duckfunnel will be told later", "error", err)
		}
		if err != nil || len(reports) < batch {
			return
		}
	}
}

func (r *Reporter) tell(ctx context.Context, reports []store.Report) error {
	events := make([]duckfunnel.Event, len(reports))
	for i, each := range reports {
		properties := map[string]any{"sequence": each.Sequence}
		if each.Step != "" {
			properties["step"] = each.Step
		}
		// Only the person's ID says who it is, and no page says how they came: a report never changes either.
		events[i] = duckfunnel.Event{
			ID: each.ID, Name: each.Name, Time: each.At, Account: each.PersonID, Properties: properties,
		}
	}
	result, err := r.client.Send(ctx, events...)
	if err != nil {
		return err
	}
	// It would refuse them every time.
	for _, each := range result.Refused {
		r.log.ErrorContext(ctx, "duckfunnel refused a report", "id", each.ID, "reason", each.Reason)
	}
	for _, each := range reports {
		if err := r.store.Reported(ctx, each.ID); err != nil {
			return err
		}
	}
	return nil
}
