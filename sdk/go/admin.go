package pochta

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/meoyawn/pochta/sdk/go/internal/openapi"
)

// Admin is a client with the admin key, which may do everything: what a [Client] does, read what was sent and what is
// scheduled, and manage suppressions. A program that only sends events needs no more than a Client.
type Admin struct {
	*Client
}

// NewAdmin makes an admin client of the server at an origin, with the admin key.
func NewAdmin(server *url.URL, key string) *Admin { return &Admin{New(server, key)} }

// Status is what pochta holds.
type Status struct {
	People int
	// Active are people in a sequence that has steps left, and Scheduled those steps.
	Active, Scheduled int
	// Sent are emails pochta sent itself, and ImportedSends another tool's.
	Sent, ImportedSends int
	Suppressions        int
	// Links are unsubscribe links, its own and imported.
	Links int
	// Contacts are imported.
	Contacts int
	// Today is each sending domain's day.
	Today []DomainToday
}

// DomainToday is what a domain sent since midnight UTC, and the most it may send in a day: 0 is no cap.
type DomainToday struct {
	Domain    string
	Sent, Cap int
}

// Status counts what pochta holds, and today's sends against each domain's cap.
func (a *Admin) Status(ctx context.Context) (Status, error) {
	var wire openapi.Status
	if err := a.do(ctx, http.MethodGet, "/v1/status", nil, nil, &wire); err != nil {
		return Status{}, err
	}
	status := Status{
		People: int(wire.People), Active: int(wire.Active), Scheduled: int(wire.Scheduled), Sent: int(wire.Sent),
		ImportedSends: int(wire.ImportedSends), Suppressions: int(wire.Suppressions), Links: int(wire.Links),
		Contacts: int(wire.Contacts), Today: make([]DomainToday, len(wire.Today)),
	}
	for i, each := range wire.Today {
		status.Today[i] = DomainToday{Domain: each.Domain, Sent: int(each.Sent), Cap: int(each.Cap)}
	}
	return status, nil
}

// SentEmail is an email that went out.
type SentEmail struct {
	Recipient, Sender, Subject string
	// Label is "sequence/step" for pochta's own, and the imported label for others.
	Label string
	At    time.Time
	// Origin is "pochta" or "import".
	Origin string
	// Outcome is "sent" for pochta's own, and what the import said for others.
	Outcome string
	// ProviderID is SES's message ID, if it is known.
	ProviderID string
}

// Sends lists emails sent, newest first: to one address, or to everyone when it is empty. A limit is 1 to 1000, or 100
// when zero.
func (a *Admin) Sends(ctx context.Context, recipient string, limit int) ([]SentEmail, error) {
	var wire []openapi.Send
	if err := a.do(ctx, http.MethodGet, "/v1/sends", query("recipient", recipient, limit), nil, &wire); err != nil {
		return nil, err
	}
	sends := make([]SentEmail, len(wire))
	for i, each := range wire {
		at, err := when(each.SentAt)
		if err != nil {
			return nil, err
		}
		sends[i] = SentEmail{
			Recipient: each.Recipient, Sender: each.Sender, Subject: each.Subject, Label: each.Label, At: at,
			Origin: each.Origin, Outcome: each.Outcome, ProviderID: text(each.ProviderId),
		}
	}
	return sends, nil
}

// ScheduledStep is a step waiting to be sent.
type ScheduledStep struct {
	Sequence, Step, Recipient string
	Due                       time.Time
}

// Scheduled lists steps waiting to be sent, soonest first. A limit is 1 to 1000, or 100 when zero.
func (a *Admin) Scheduled(ctx context.Context, limit int) ([]ScheduledStep, error) {
	var wire []openapi.Scheduled
	if err := a.do(ctx, http.MethodGet, "/v1/scheduled", query("", "", limit), nil, &wire); err != nil {
		return nil, err
	}
	steps := make([]ScheduledStep, len(wire))
	for i, each := range wire {
		due, err := when(each.DueAt)
		if err != nil {
			return nil, err
		}
		steps[i] = ScheduledStep{Sequence: each.Sequence, Step: each.Step, Recipient: each.Recipient, Due: due}
	}
	return steps, nil
}

// Scope is how much a suppression blocks.
type Scope string

// A suppression blocks one address, or every address at a domain.
const (
	ScopeAddress = Scope(openapi.ScopeAddress)
	ScopeDomain  = Scope(openapi.ScopeDomain)
)

// Suppression is an address or a domain pochta never sends to.
type Suppression struct {
	Scope Scope
	// Value is the address or the domain.
	Value string
	// Reason is unsubscribe, bounce, complaint, or what an import or a person gave, such as "asked".
	Reason string
	Note   string
	// At is when it began. Suppress leaves it to the server.
	At time.Time
}

// Suppressions lists what pochta never sends to, newest first: only what blocks one address, by itself or by its
// domain, or everything when it is empty. A limit is 1 to 1000, or 100 when zero.
func (a *Admin) Suppressions(ctx context.Context, address string, limit int) ([]Suppression, error) {
	var wire []openapi.Suppression
	if err := a.do(ctx, http.MethodGet, "/v1/suppressions", query("address", address, limit), nil, &wire); err != nil {
		return nil, err
	}
	suppressions := make([]Suppression, len(wire))
	for i, each := range wire {
		at, err := when(each.At)
		if err != nil {
			return nil, err
		}
		suppressions[i] = Suppression{
			Scope: Scope(each.Scope), Value: each.Value, Reason: each.Reason, Note: text(each.Note), At: at,
		}
	}
	return suppressions, nil
}

// Suppress never sends to an address or a domain again, and ends every sequence of the people it blocks. Suppressing
// what is suppressed already keeps the first reason.
func (a *Admin) Suppress(ctx context.Context, suppression Suppression) error {
	wire := openapi.SuppressionInput{
		Scope: openapi.Scope(suppression.Scope), Value: suppression.Value, Reason: suppression.Reason,
	}
	if suppression.Note != "" {
		wire.Note = &suppression.Note
	}
	return a.do(ctx, http.MethodPost, "/v1/suppressions", nil, wire, nil)
}

// Unsuppress lets an address or a domain be sent to again. Ended sequences stay ended: only what starts later sends.
func (a *Admin) Unsuppress(ctx context.Context, scope Scope, value string) error {
	return a.do(ctx, http.MethodDelete, "/v1/suppressions",
		url.Values{"scope": {string(scope)}, "value": {value}}, nil, nil)
}

// query is a list's: what it is filtered by, unless that is empty, and its limit, unless that is zero.
func query(name, value string, limit int) url.Values {
	values := url.Values{}
	if value != "" {
		values.Set(name, value)
	}
	if limit != 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	return values
}

func when(wire string) (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, wire)
	if err != nil {
		return at, fmt.Errorf("pochta: %w", err)
	}
	return at, nil
}

func text(wire *string) string {
	if wire == nil {
		return ""
	}
	return *wire
}
