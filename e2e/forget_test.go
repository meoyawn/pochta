package e2e_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	pochta "github.com/meoyawn/pochta/sdk/go"
)

func (s *server) forget(id, address string) {
	s.t.Helper()
	if err := s.events.Forget(s.t.Context(), pochta.Person{ID: id, Email: address}); err != nil {
		s.t.Fatalf("forget %s: %v", id, err)
	}
}

// unsubscribePath is where the List-Unsubscribe of the last email to an address leads.
func (s *server) unsubscribePath(address string) string {
	s.t.Helper()
	for _, email := range slices.Backward(s.ses.sent()) {
		if email.To != address {
			continue
		}
		link, err := url.Parse(strings.Trim(email.Header.Get("List-Unsubscribe"), "<>"))
		if err != nil {
			s.t.Fatal(err)
		}
		return link.Path
	}
	s.t.Fatalf("no email to %s", address)
	return ""
}

// Someone who deletes their account leaves nothing behind, whatever arrives late, and nobody else loses anything.
func TestForgettingErasesAPersonAndNobodyElse(t *testing.T) {
	t.Parallel()
	twoSteps := welcome()
	twoSteps.Steps = append(twoSteps.Steps, step{
		Name: "nudge", Delay: "24h", Sender: "ada", Subject: "Still there?", Text: "Hi again.",
	})
	s := newServer(t, 25, twoSteps)
	s.send(signup("usr_sam", "sam@example.test", "Sam", 0))
	s.send(signup("usr_lee", "lee@example.test", "Lee", 0))
	s.at(time.Hour)
	samLink, leeLink := s.unsubscribePath("sam@example.test"), s.unsubscribePath("lee@example.test")
	expect(t, "Sam unsubscribes", s.do("", http.MethodPost, samLink, "", nil).status, http.StatusOK)

	s.forget("usr_sam", "")
	expect(t, "sends to Sam", len(read[[]object](s, "/v1/sends?recipient=sam@example.test")), 0)
	expect(t, "suppressions of Sam", len(read[[]suppression](s, "/v1/suppressions?address=sam@example.test")), 0)
	expect(t, "Sam's link", s.do("", http.MethodGet, samLink, "", nil).status, http.StatusNotFound)
	expect(t, "people left", read[status](s, "/v1/status").People, 1)

	// An event that was on its way brings nobody back, and starts nothing.
	late := s.send(pochta.Event{
		ID: "signup:usr_sam:late", Type: "signup.completed", Time: start.Add(time.Hour),
		Person: pochta.Person{ID: "usr_sam", Email: "sam@example.test"},
	})
	expect(t, "the late event changes nothing", late.Duplicate && len(late.Started) == 0, true)
	expect(t, "people after it", read[status](s, "/v1/status").People, 1)

	// Whoever signs up again is someone new, and forgetting who they were takes nothing from them.
	s.send(signup("usr_sam_again", "sam@example.test", "Sam", time.Hour))
	s.at(2 * time.Hour)
	again := s.unsubscribePath("sam@example.test")
	s.forget("usr_sam", "sam@example.test")
	expect(t, "sends to Sam's new account", len(read[[]object](s, "/v1/sends?recipient=sam@example.test")), 1)
	expect(t, "its link", s.do("", http.MethodGet, again, "", nil).status, http.StatusOK)

	// Lee's sequence goes on.
	expect(t, "Lee's link", s.do("", http.MethodGet, leeLink, "", nil).status, http.StatusOK)
	s.at(25 * time.Hour)
	expect(t, "sends to Lee", len(read[[]object](s, "/v1/sends?recipient=lee@example.test")), 2)
}

// What another tool left about an address goes too, though no event ever named the person. A domain's suppression is
// about everyone there, and stays.
func TestForgettingErasesWhatWasImported(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	for kind, record := range map[string]object{
		"contacts": {"email": "kim@old.test", "name": "Kim Park"},
		"sends": {
			"recipient": "kim@old.test", "sender": "hello@product.test", "subject": "Hello", "sent_at": "2030-01-01T00:00:00Z",
		},
		"links": {"path": "/unsubscribe/kim", "email": "kim@old.test"},
		"suppressions": {
			"address": "old.test", "scope": "domain", "reason": "dns", "at": "2030-01-01T00:00:00Z",
		},
	} {
		got := s.do(adminKey, http.MethodPost, "/v1/import/"+kind, "application/jsonl", jsonl(t, record))
		expect(t, "import "+kind, got.status, http.StatusOK)
	}
	s.forget("usr_kim", "Kim@old.test")
	left := read[struct {
		Contacts, Links, Suppressions int
		ImportedSends                 int `json:"imported_sends"`
	}](s, "/v1/status")
	expect(t, "contacts, links and sends left", [3]int{left.Contacts, left.Links, left.ImportedSends}, [3]int{})
	expect(t, "the domain's suppression", left.Suppressions, 1)

	forget := func(key string, body object) int { return s.doJSON(key, http.MethodPost, "/v1/forget", body).status }
	expect(t, "without a key", forget("", object{"id": "usr_kim"}), http.StatusUnauthorized)
	expect(t, "without an ID", forget(adminKey, object{"email": "kim@old.test"}), http.StatusBadRequest)
	expect(t, "with a bad address", forget(adminKey, object{"id": "usr_kim", "email": "kim"}), http.StatusBadRequest)
}

// duckfunnel never hears of someone forgotten before their report went, which would make it know them again.
func TestForgettingDropsWhatDuckfunnelHasYetToHear(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	s.send(signup("usr_sam", "sam@example.test", "Sam", 0))
	s.send(signup("usr_lee", "lee@example.test", "Lee", 0))
	s.forget("usr_sam", "")
	s.at(time.Minute)
	heard := duckfunnel.events(t)
	if len(heard) != 1 || heard[0].Account != "usr_lee" {
		t.Fatalf("duckfunnel heard %+v, want only Lee's start", heard)
	}
}
