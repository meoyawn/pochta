// Package drip sends the steps whose time has come.
package drip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meoyawn/pochta/internal/config"
	"github.com/meoyawn/pochta/internal/program"
	"github.com/meoyawn/pochta/internal/ses"
	"github.com/meoyawn/pochta/internal/store"
)

const (
	batch       = 100
	interval    = 15 * time.Second
	mostTries   = 5
	firstRetry  = time.Minute
	latestRetry = time.Hour
)

// Mailer is what drip needs of SES.
type Mailer interface {
	Send(ctx context.Context, email ses.Email) (string, error)
	Suppressed(ctx context.Context, address string) (string, error)
}

// Clock tells the time: the real one, or one a test sets.
type Clock interface {
	Now() time.Time
}

// RealClock is the system's.
type RealClock struct{}

// Now is the time now, in UTC.
func (RealClock) Now() time.Time { return time.Now().UTC() }

// ManualClock is a time a test sets.
type ManualClock struct{ at atomic.Int64 }

// NewManualClock starts at a time.
func NewManualClock(at time.Time) *ManualClock {
	clock := &ManualClock{}
	clock.Set(at)
	return clock
}

// Now is the time last set.
func (c *ManualClock) Now() time.Time { return time.Unix(0, c.at.Load()).UTC() }

// Set moves the clock.
func (c *ManualClock) Set(at time.Time) { c.at.Store(at.UnixNano()) }

// Drip sends due steps, one pass at a time.
type Drip struct {
	Config *config.Config
	Store  *store.Store
	Mailer Mailer
	Clock  Clock
	// Base is the public origin unsubscribe links start with.
	Base string
	Log  *slog.Logger

	// mu lets one pass run at a time.
	mu   sync.Mutex
	wake chan struct{}
}

// Wake asks for a pass soon.
func (d *Drip) Wake() {
	if d.wake == nil {
		return
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run passes every interval, and when woken, until ctx ends.
func (d *Drip) Run(ctx context.Context) error {
	d.wake = make(chan struct{}, 1)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := d.Pass(ctx); err != nil && ctx.Err() == nil {
			d.Log.ErrorContext(ctx, "drip pass", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-d.wake:
		}
	}
}

// Pass sends every step due now.
func (d *Drip) Pass(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for {
		now := d.Clock.Now()
		due, err := d.Store.DueSteps(ctx, now, batch)
		if err != nil {
			return err
		}
		for _, step := range due {
			// Whoever was forgotten since their step was due has none any more.
			if err := d.one(ctx, step, now); err != nil && !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("step %d: %w", step.StepID, err)
			}
		}
		if len(due) < batch {
			return nil
		}
	}
}

func (d *Drip) one(ctx context.Context, due store.Due, now time.Time) error {
	sequence := d.Config.Sequence(due.Sequence)
	if sequence == nil {
		return d.Store.Fail(ctx, due.StepID, "the config no longer has the sequence", now)
	}
	step, next := sequence.Step(due.Step)
	if step == nil {
		return d.Store.Fail(ctx, due.StepID, "the config no longer has the step", now)
	}
	label := sequence.Name + "/" + step.Name
	claimed, err := d.Store.ClaimStep(ctx, store.Claim{
		StepID: due.StepID, Email: due.Email, Label: label,
		Domain: step.From.Domain, Cap: d.Config.DailyCaps[step.From.Domain],
		Late: due.DueAt.Add(sequence.ExpireAfter), Now: now,
	})
	if err != nil {
		return err
	}
	if claimed.Verdict != store.Send {
		d.Log.InfoContext(ctx, "step not sent", "step", label, "verdict", int(claimed.Verdict), "reason", claimed.Reason)
		return nil
	}
	if blocked, err := d.blockedBySES(ctx, due, claimed.Attempts, now); blocked || err != nil {
		return err
	}
	email, err := d.write(ctx, step, due, d.Base+claimed.Path)
	if errors.Is(err, program.ErrFailed) {
		return d.unwritten(ctx, due.StepID, sequence, claimed.Attempts, now, err)
	}
	if err != nil {
		return d.Store.Fail(ctx, due.StepID, err.Error(), now)
	}
	email.Date = now
	id, err := d.Mailer.Send(ctx, email)
	if errors.Is(err, ses.ErrTemporary) {
		return d.retry(ctx, due.StepID, claimed.Attempts, now, err)
	}
	if err != nil {
		d.Log.WarnContext(ctx, "SES refused a step", "step", label, "error", err)
		return d.Store.Fail(ctx, due.StepID, err.Error(), now)
	}
	var after *store.Next
	if next != nil {
		after = &store.Next{Step: next.Name, DueAt: now.Add(next.After)}
	}
	d.Log.InfoContext(ctx, "sent", "step", label, "id", id)
	return d.Store.Sent(ctx, due.StepID, store.Message{
		Recipient: due.Email, Sender: step.From.Address.Address, Subject: email.Subject, Label: label, ProviderID: id,
		SentAt: now,
	}, after)
}

// write makes a step's email, from its templates or by its program.
func (d *Drip) write(ctx context.Context, step *config.Step, due store.Due, unsubscribe string) (ses.Email, error) {
	email := ses.Email{
		From: step.From.Address, ReplyTo: step.From.ReplyTo, To: due.Email, Unsubscribe: unsubscribe,
	}
	fields := config.Fields{FirstName: due.FirstName, Email: due.Email, UnsubscribeURL: unsubscribe}
	if err := json.Unmarshal([]byte(due.EventData), &fields.Data); err != nil {
		return email, fmt.Errorf("event data: %w", err)
	}
	if step.Program == nil {
		var err error
		if email.Subject, email.Text, err = d.Config.Render(step, fields); err != nil {
			return email, fmt.Errorf("render: %w", err)
		}
		return email, nil
	}
	person := program.Person{
		FirstName: due.FirstName, Email: due.Email, UnsubscribeURL: unsubscribe, Data: []byte(due.EventData),
	}
	if fields.Data == nil {
		person.Data = []byte("{}")
	}
	written, err := step.Program.Write(ctx, person)
	email.Subject, email.Text, email.HTML = written.Subject, written.Text, written.HTML
	return email, err
}

// unwritten puts back a step whose program wrote no email. Nothing of it went out, so it is tried again for as long
// as the step may still go out: a program mended by then loses nobody their email. When it is pochta that stopped the
// program, the step is due again at once.
func (d *Drip) unwritten(ctx context.Context, stepID int64, sequence *config.Sequence, attempts int, now time.Time,
	cause error,
) error {
	if ctx.Err() != nil {
		err := d.Store.Retry(context.WithoutCancel(ctx), stepID, now, now, "interrupted while it was written")
		return errors.Join(ctx.Err(), err)
	}
	var waited time.Duration
	for attempt := range attempts {
		waited += wait(attempt + 1)
	}
	if waited > sequence.ExpireAfter {
		d.Log.ErrorContext(ctx, "step given up", "step", stepID, "attempts", attempts, "error", cause)
		return d.Store.Fail(ctx, stepID, cause.Error(), now)
	}
	d.Log.ErrorContext(ctx, "step will be tried again", "step", stepID, "attempts", attempts, "error", cause)
	return d.Store.Retry(ctx, stepID, now.Add(wait(attempts)), now, cause.Error())
}

// blockedBySES reports whether SES's account-level suppression list holds the address, which SES would drop the
// email for: pochta then suppresses it too, and ends the step. A step SES could not be asked about waits.
func (d *Drip) blockedBySES(ctx context.Context, due store.Due, attempts int, now time.Time) (bool, error) {
	reason, err := d.Mailer.Suppressed(ctx, due.Email)
	if err != nil {
		return true, d.retry(ctx, due.StepID, attempts, now, err)
	}
	if reason == "" {
		return false, nil
	}
	if err := d.Store.Suppress(ctx, store.Suppression{
		Scope: "address", Value: due.Email, Reason: reason, Note: "SES account suppression list", At: now,
	}); err != nil {
		return true, err
	}
	return true, d.Store.Skip(ctx, due.StepID, "suppressed by SES: "+reason, now)
}

// retry puts a step back for later, waiting longer each time, or fails it after its last try.
func (d *Drip) retry(ctx context.Context, stepID int64, attempts int, now time.Time, cause error) error {
	d.Log.WarnContext(ctx, "step will be tried again", "step", stepID, "attempts", attempts, "error", cause)
	if attempts >= mostTries {
		return d.Store.Fail(ctx, stepID, cause.Error(), now)
	}
	return d.Store.Retry(ctx, stepID, now.Add(wait(attempts)), now, cause.Error())
}

// wait is how long a step waits after so many attempts: twice as long each time, up to latestRetry.
func wait(attempts int) time.Duration {
	wait := firstRetry
	for range attempts - 1 {
		wait = min(wait+wait, latestRetry)
	}
	return wait
}
