// Package pochta calls a pochta server (its openapi.yaml): a [Client] sends a product's events and forgets people, and
// an [Admin] reads what was sent and manages suppressions. Import it by name, since formatters guess a package's name
// from its path's last element:
//
//	import pochta "github.com/meoyawn/pochta/sdk/go"
//
//	server, _ := url.Parse("https://links.example.com")
//	client := pochta.New(server, os.Getenv("POCHTA_EVENTS_KEY"))
//	_, err := client.Send(ctx, pochta.Event{
//		ID: "signup:" + user.ID, Type: "signup.completed",
//		Person: pochta.Person{ID: user.ID, Email: user.Email, FirstName: user.FirstName},
//	})
//
// An event is kept once by its ID, so a caller retries an error by sending the same event again, except an *Error:
// the server refused that event, and it will refuse it again.
package pochta

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/meoyawn/pochta/sdk/go/internal/openapi"
)

const (
	timeout = 30 * time.Second
	// answerLimit has room for the longest list, of 1000 emails.
	answerLimit = 8 << 20
)

// Person is who did it, as the product knows them.
type Person struct {
	// ID is the product's own ID of the person, which never changes.
	ID    string
	Email string
	// FirstName is what a greeting calls them. Empty keeps the name an earlier event gave.
	FirstName string
}

// Event is something a person did.
type Event struct {
	// ID is the event's own: sending it again changes nothing.
	ID string
	// Type is what happened, as the server's sequences name it, such as "signup.completed".
	Type   string
	Person Person
	// Time is when it happened. The zero time is when the server takes it.
	Time time.Time
	// Data is anything else a template may print, as .Data.
	Data map[string]any
}

// Result is what the event did.
type Result struct {
	// Duplicate means the server took an event of this ID before, or forgot its person, and nothing changed.
	Duplicate bool
	// Started and Exited are the sequences the person entered and left.
	Started, Exited []string
}

// Error is the server's refusal: a bad key, or something it cannot take. Asking again changes nothing.
type Error struct {
	// Status is the HTTP status, such as 400 or 401.
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("pochta: %d %s", e.Status, http.StatusText(e.Status))
	}
	return fmt.Sprintf("pochta: %d %s: %s", e.Status, http.StatusText(e.Status), e.Message)
}

// Client sends events with a key.
type Client struct {
	server *url.URL
	key    string
	http   *http.Client
}

// New makes a client of the server at an origin, with the events key or the admin key.
func New(server *url.URL, key string) *Client {
	return &Client{server: server, key: key, http: &http.Client{Timeout: timeout}}
}

// Send sends one event.
func (c *Client) Send(ctx context.Context, event Event) (Result, error) {
	var result openapi.EventResult
	if err := c.do(ctx, http.MethodPost, "/v1/events", nil, toWire(event), &result); err != nil {
		return Result{}, err
	}
	return Result{Duplicate: result.Duplicate, Started: result.Started, Exited: result.Exited}, nil
}

// Forget erases everything about a person who deleted their account: events, sequences, emails, links, suppressions of
// their addresses, and anything imported about Email, which may be empty. Nothing is sent to them again, and an event
// of theirs that arrives later changes nothing. It succeeds when the server knows nothing of them, so a caller retries
// an error by asking again.
func (c *Client) Forget(ctx context.Context, person Person) error {
	wire := openapi.Forget{Id: person.ID}
	if person.Email != "" {
		wire.Email = &person.Email
	}
	return c.do(ctx, http.MethodPost, "/v1/forget", nil, wire, nil)
}

// Health is nil when the server answers and its database opens. It needs no key.
func (c *Client) Health(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/healthz", nil, nil, nil)
}

// do asks once, with a body unless it is nil, and reads the answer.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, into any) error {
	var sent io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		sent = bytes.NewReader(encoded)
	}
	target := c.server.JoinPath(path)
	target.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, method, target.String(), sent)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return read(response, into)
}

// read reads an answer into a value unless it is nil.
func read(response *http.Response, into any) error {
	answer, err := io.ReadAll(io.LimitReader(response.Body, answerLimit))
	if err != nil {
		return err
	}
	if response.StatusCode >= http.StatusBadRequest && response.StatusCode < http.StatusInternalServerError &&
		response.StatusCode != http.StatusTooManyRequests {
		var problem openapi.Problem
		_ = json.Unmarshal(answer, &problem)
		return &Error{Status: response.StatusCode, Message: problem.Message}
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("pochta: %s", response.Status)
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(answer, into); err != nil {
		return fmt.Errorf("pochta: %w", err)
	}
	return nil
}

func toWire(event Event) openapi.Event {
	wire := openapi.Event{
		Id: event.ID, Type: event.Type,
		Person: openapi.Person{Id: event.Person.ID, Email: event.Person.Email},
	}
	if event.Person.FirstName != "" {
		wire.Person.FirstName = &event.Person.FirstName
	}
	if !event.Time.IsZero() {
		at := event.Time.UTC().Format(time.RFC3339Nano)
		wire.Time = &at
	}
	if event.Data != nil {
		wire.Data = &event.Data
	}
	return wire
}
