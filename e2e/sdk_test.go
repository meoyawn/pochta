package e2e_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	pochta "github.com/meoyawn/pochta/sdk/go"
)

// The Go SDK reads and manages everything the admin key may, and the events key may none of it.
func TestAdminSDK(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	origin, err := url.Parse(s.url())
	if err != nil {
		t.Fatal(err)
	}
	ctx, admin := t.Context(), pochta.NewAdmin(origin, adminKey)
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must("health", admin.Health(ctx))
	s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	s.at(time.Hour)
	// The admin key may send events too.
	if _, err := admin.Send(ctx, signup("usr_2", "lee@example.test", "Lee", time.Hour)); err != nil {
		t.Fatal(err)
	}

	sends, err := admin.Sends(ctx, "sam@example.test", 1)
	must("sends", err)
	expect(t, "sends to Sam", len(sends), 1)
	expect(t, "the send", sends[0], pochta.SentEmail{
		Recipient: "sam@example.test", Sender: "hello@product.test", Subject: "Your Product account",
		Label: "welcome/hello", At: start.Add(time.Hour), Origin: "pochta", Outcome: "sent", ProviderID: "ses-1",
	})
	sends, err = admin.Sends(ctx, "lee@example.test", 0)
	must("sends to Lee", err)
	expect(t, "sends to Lee", len(sends), 0)
	scheduled, err := admin.Scheduled(ctx, 0)
	must("scheduled", err)
	expect(t, "steps scheduled", len(scheduled), 1)
	expect(t, "the step", scheduled[0], pochta.ScheduledStep{
		Sequence: "welcome", Step: "hello", Recipient: "lee@example.test", Due: start.Add(2 * time.Hour),
	})

	blocked := pochta.Suppression{Scope: pochta.ScopeDomain, Value: "example.test", Reason: "asked", Note: "By phone."}
	must("suppress", admin.Suppress(ctx, blocked))
	suppressions, err := admin.Suppressions(ctx, "lee@example.test", 0)
	must("suppressions", err)
	expect(t, "suppressions of Lee", len(suppressions), 1)
	blocked.At = start.Add(time.Hour)
	expect(t, "the suppression", suppressions[0], blocked)
	suppressions, err = admin.Suppressions(ctx, "kim@elsewhere.test", 0)
	must("suppressions of Kim", err)
	expect(t, "suppressions of someone elsewhere", len(suppressions), 0)
	status, err := admin.Status(ctx)
	must("status", err)
	expect(t, "today", len(status.Today), 1)
	expect(t, "today's sends", status.Today[0], pochta.DomainToday{Domain: "product.test", Sent: 1, Cap: 25})
	status.Today = nil
	expect(t, "people, sent, scheduled, suppressions", [4]int{
		status.People, status.Sent, status.Scheduled, status.Suppressions,
	}, [4]int{2, 1, 0, 1})
	must("unsuppress", admin.Unsuppress(ctx, pochta.ScopeDomain, "example.test"))
	suppressions, err = admin.Suppressions(ctx, "", 0)
	must("suppressions", err)
	expect(t, "suppressions left", len(suppressions), 0)

	refused := func(what string, err error, status int) {
		t.Helper()
		refusal, ok := errors.AsType[*pochta.Error](err)
		if !ok || refusal.Status != status || refusal.Message == "" {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err = pochta.NewAdmin(origin, eventsKey).Status(ctx)
	refused("the events key reads nothing", err, http.StatusForbidden)
	refused("a suppression of nothing", admin.Suppress(ctx, pochta.Suppression{Scope: "planet"}), http.StatusBadRequest)
	over, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := admin.Status(over); !errors.Is(err, context.Canceled) {
		t.Errorf("a canceled context: %v", err)
	}
}
