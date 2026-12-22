// Package report tells a duckfunnel who entered each sequence and which emails went to whom, so that what those people
// did next can be measured. The store keeps each report until duckfunnel takes it, and nothing waits for one to go.
package report

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/meoyawn/pochta/internal/store"
)

const (
	batch    = 100
	interval = time.Minute
	timeout  = 10 * time.Second
	readBack = 1 << 10
)

// Reporter sends what the store keeps for duckfunnel, one pass at a time. A nil one has no duckfunnel to tell.
type Reporter struct {
	store      *store.Store
	log        *slog.Logger
	endpoint   string
	id, secret string
	http       *http.Client
	mu         sync.Mutex
}

// New makes a reporter that sends to endpoint with the ID and secret of a duckfunnel server client.
func New(data *store.Store, endpoint, id, secret string, log *slog.Logger) *Reporter {
	return &Reporter{store: data, log: log, endpoint: endpoint, id: id, secret: secret, http: &http.Client{
		Timeout: timeout,
		// The secret goes to duckfunnel and nowhere it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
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
	for {
		reports, err := r.store.Unreported(ctx, batch)
		for _, each := range reports {
			if err = r.one(ctx, each); err != nil {
				break
			}
		}
		if err != nil && ctx.Err() == nil {
			r.log.WarnContext(ctx, "duckfunnel will be told later", "error", err)
		}
		if err != nil || len(reports) < batch {
			return
		}
	}
}

func (r *Reporter) one(ctx context.Context, report store.Report) error {
	status, answer, err := r.post(ctx, report)
	switch {
	case err != nil:
		return err
	case status == http.StatusBadRequest:
		// It would be refused every time, and hold back the rest.
		r.log.ErrorContext(ctx, "duckfunnel refused a report", "id", report.ID, "answer", answer)
	case status != http.StatusOK:
		return fmt.Errorf("duckfunnel answered %d: %s", status, answer)
	}
	return r.store.Reported(ctx, report.ID)
}

func (r *Reporter) post(ctx context.Context, report store.Report) (int, string, error) {
	properties := map[string]string{"sequence": report.Sequence, "variant": report.Variant}
	if report.Step != "" {
		properties["step"] = report.Step
	}
	// Only the person's ID says who it is, and no page says how they came: a report never changes either.
	body, err := json.Marshal(map[string]any{"events": []map[string]any{{
		"id": report.ID, "name": report.Name, "time": report.At.Format(time.RFC3339Nano), "account": report.PersonID,
		"properties": properties,
	}}})
	if err != nil {
		return 0, "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	request.SetBasicAuth(r.id, r.secret)
	request.Header.Set("Content-Type", "application/json")
	response, err := r.http.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, readBack))
	return response.StatusCode, strings.TrimSpace(string(answer)), err
}
