package e2e_test

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	pochta "github.com/meoyawn/pochta/sdk/go"
)

type suppression struct {
	Scope, Value, Reason string
}

type status struct {
	People, Scheduled, Sent, Suppressions, Links, Contacts int
	ImportedSends                                          int `json:"imported_sends"`
	Today                                                  []struct {
		Domain    string
		Sent, Cap int
	}
}

func TestAStepGoesOutOnceWhenItsDelayHasPassed(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	started := s.send(signup("usr_1", "Sam@Example.test", "Sam", 0))
	if len(started.Started) != 1 || started.Started[0] != "welcome" {
		t.Fatalf("the signup started %v, want welcome", started.Started)
	}
	s.at(59 * time.Minute)
	expect(t, "emails before the hour", len(s.ses.sent()), 0)
	s.at(time.Hour)
	sent := s.ses.sent()
	expect(t, "emails at the hour", len(sent), 1)
	got := sent[0]
	expect(t, "recipient", got.To, "sam@example.test")
	expect(t, "From", got.Header.Get("From"), `"Ada from Product" <hello@product.test>`)
	expect(t, "Reply-To", got.Header.Get("Reply-To"), "hello@product.test")
	expect(t, "Subject", got.Header.Get("Subject"), "Your Product account")
	expect(t, "Content-Type", got.Header.Get("Content-Type"), "text/plain; charset=utf-8")
	expect(t, "List-Unsubscribe-Post", got.Header.Get("List-Unsubscribe-Post"), "List-Unsubscribe=One-Click")
	link := strings.Trim(got.Header.Get("List-Unsubscribe"), "<>")
	if !strings.HasPrefix(link, base+"/u/") {
		t.Fatalf("List-Unsubscribe %q is not pochta's own link", link)
	}
	// The body is the template, and nothing else: no unsubscribe text it doesn't print.
	expect(t, "body", got.Body,
		"Hi Sam,\n\nThanks for signing up. Which show are you bringing over?\n\nAda from Product\n")

	// Neither the same event again, nor a later one of the same kind, sends twice.
	again := s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	expect(t, "the same event again is a duplicate", again.Duplicate, true)
	later := s.send(pochta.Event{
		ID: "signup:usr_1:again", Type: "signup.completed",
		Person: pochta.Person{ID: "usr_1", Email: "sam@example.test"},
	})
	expect(t, "sequences a second signup starts", len(later.Started), 0)
	s.at(72 * time.Hour)
	expect(t, "emails after three days", len(s.ses.sent()), 1)
	sends := read[[]struct{ Recipient, Label, Origin string }](s, "/v1/sends?recipient=sam@example.test")
	if len(sends) != 1 || sends[0].Label != "welcome/hello" || sends[0].Origin != "pochta" {
		t.Fatalf("sends to Sam: %+v", sends)
	}
}

func TestPayingEndsTheSequenceAndKeepsAPayerOut(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	s.send(signup("usr_payer", "payer@example.test", "", 0))
	paid := s.send(pochta.Event{
		ID: "paid:usr_payer", Type: "subscription.started", Time: start.Add(10 * time.Minute),
		Person: pochta.Person{ID: "usr_payer", Email: "payer@example.test"},
	})
	if len(paid.Exited) != 1 || paid.Exited[0] != "welcome" {
		t.Fatalf("paying exited %v, want welcome", paid.Exited)
	}
	// Someone who paid before the trigger never enters.
	s.send(pochta.Event{
		ID: "paid:usr_early", Type: "subscription.started",
		Person: pochta.Person{ID: "usr_early", Email: "early@example.test"},
	})
	early := s.send(signup("usr_early", "early@example.test", "", 0))
	expect(t, "sequences a payer's signup starts", len(early.Started), 0)
	s.at(24 * time.Hour)
	expect(t, "emails to payers", len(s.ses.sent()), 0)
	expect(t, "scheduled", read[status](s, "/v1/status").Scheduled, 0)
}

func TestUnsubscribingStopsTheStepsLeft(t *testing.T) {
	t.Parallel()
	twoSteps := welcome()
	twoSteps.Steps[0].Text = "Hi.\n\nStop these: {{.UnsubscribeURL}}"
	twoSteps.Steps = append(twoSteps.Steps, step{
		Name: "nudge", Delay: "24h", Sender: "ada", Subject: "Still there?", Text: "Hi again.",
	})
	s := newServer(t, 25, twoSteps)
	s.send(signup("usr_2", "lee@example.test", "Lee", 0))
	s.at(time.Hour)
	sent := s.ses.sent()
	expect(t, "first step", len(sent), 1)
	header := strings.Trim(sent[0].Header.Get("List-Unsubscribe"), "<>")
	// A template that prints the link prints the header's.
	expect(t, "body", sent[0].Body, "Hi.\n\nStop these: "+header+"\n")
	link, err := url.Parse(header)
	if err != nil {
		t.Fatal(err)
	}
	asked := s.do("", http.MethodGet, link.Path, "", nil)
	expect(t, "unsubscribe page", asked.status, http.StatusOK)
	if !strings.Contains(string(asked.body), "lee@example.test") || !strings.Contains(string(asked.body), "<form") {
		t.Fatalf("the unsubscribe page does not ask: %s", asked.body)
	}
	expect(t, "asking unsubscribes nobody", len(read[[]suppression](s, "/v1/suppressions")), 0)
	// RFC 8058: the mailbox provider POSTs this body to the List-Unsubscribe URL.
	done := s.do("", http.MethodPost, link.Path, "application/x-www-form-urlencoded",
		[]byte("List-Unsubscribe=One-Click"))
	expect(t, "one-click unsubscribe", done.status, http.StatusOK)
	s.at(72 * time.Hour)
	expect(t, "emails after unsubscribing", len(s.ses.sent()), 1)
	blocked := read[[]suppression](s, "/v1/suppressions?address=lee@example.test")
	if len(blocked) != 1 || blocked[0].Reason != "unsubscribe" {
		t.Fatalf("suppressions of Lee: %+v", blocked)
	}
	expect(t, "an unknown link", s.do("", http.MethodGet, "/u/no-such-token", "", nil).status, http.StatusNotFound)
}

func TestAProductsOwnPageAsksAndSaysItIsDone(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	s.send(signup("usr_3", "o'hara@example.test", "", 0))
	s.at(time.Hour)
	link, err := url.Parse(strings.Trim(s.ses.sent()[0].Header.Get("List-Unsubscribe"), "<>"))
	if err != nil {
		t.Fatal(err)
	}
	s.stop()
	s.setPage("{{if .Ask}}Leave, {{.Email}}? {{.Title}}.{{else if .Done}}Bye, {{.Email}}. {{.Title}}.{{else}}Who?{{end}}")
	s.run()
	page := func(method, path string) string { return string(s.do("", method, path, "", nil).body) }
	expect(t, "the page that asks", page(http.MethodGet, link.Path), "Leave, o&#39;hara@example.test? Unsubscribe.")
	expect(t, "the page after", page(http.MethodPost, link.Path), "Bye, o&#39;hara@example.test. You&#39;re unsubscribed.")
	expect(t, "an unknown link's page", page(http.MethodGet, "/u/no-such-token"), "Who?")
}

func TestADomainSendsNoMoreThanItsDailyCap(t *testing.T) {
	t.Parallel()
	s := newServer(t, 2, welcome())
	for _, id := range []string{"usr_a", "usr_b", "usr_c"} {
		s.send(signup(id, id+"@example.test", "", 0))
	}
	s.at(2 * time.Hour)
	expect(t, "emails on the first day", len(s.ses.sent()), 2)
	today := read[status](s, "/v1/status").Today
	if len(today) != 1 || today[0].Sent != 2 || today[0].Cap != 2 {
		t.Fatalf("today: %+v", today)
	}
	s.at(15 * time.Hour) // 00:00 UTC the next day
	sent := s.ses.sent()
	expect(t, "emails by the next day", len(sent), 3)
	expect(t, "the one the cap held back", sent[2].To, "usr_c@example.test")
}

func TestSESSuppressionListStopsASend(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	s.ses.mu.Lock()
	s.ses.suppressed["gone@example.test"] = "BOUNCE"
	s.ses.mu.Unlock()
	s.send(signup("usr_gone", "gone@example.test", "", 0))
	s.at(time.Hour)
	expect(t, "emails to a bounced address", len(s.ses.sent()), 0)
	blocked := read[[]suppression](s, "/v1/suppressions?address=gone@example.test")
	if len(blocked) != 1 || blocked[0].Reason != "bounce" {
		t.Fatalf("suppressions of the bounced address: %+v", blocked)
	}
}

func TestKeysAndEventsAreChecked(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	expect(t, "no key", s.do("", http.MethodGet, "/v1/status", "", nil).status, http.StatusUnauthorized)
	expect(t, "events key reads", s.do(eventsKey, http.MethodGet, "/v1/status", "", nil).status, http.StatusForbidden)
	for name, event := range map[string]object{
		"no person":     {"id": "e1", "type": "signup.completed"},
		"named address": {"id": "e2", "type": "signup.completed", "person": object{"id": "p", "email": "A <a@b.test>"}},
		"bad type":      {"id": "e3", "type": "Signup!", "person": object{"id": "p", "email": "a@b.test"}},
		"far ahead": {
			"id": "e4", "type": "signup.completed", "time": start.Add(48 * time.Hour),
			"person": object{"id": "p", "email": "a@b.test"},
		},
	} {
		got := s.doJSON(eventsKey, http.MethodPost, "/v1/events", event)
		if got.status != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, got.status, got.body)
		}
	}
	// The SDK says a refusal is final, so a caller stops sending that event.
	_, err := s.events.Send(t.Context(), signup("p", "a@b.test", "", 48*time.Hour))
	refused, ok := errors.AsType[*pochta.Error](err)
	if !ok || refused.Status != http.StatusBadRequest {
		t.Fatalf("SDK error for a refused event: %#v", err)
	}
	expect(t, "people after refused events", read[status](s, "/v1/status").People, 0)
}
