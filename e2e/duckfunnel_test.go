package e2e_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	duckfunnelID     = "dfk_test"
	duckfunnelSecret = "a-server-client-secret"
)

// fakeDuckfunnel takes events as duckfunnel does: once each, by their ID.
type fakeDuckfunnel struct {
	url string

	mu sync.Mutex
	// kept are the events it stored, as they were sent, and sent every ID it was sent, again or not.
	kept, sent []string
	ids        map[string]bool
	// answer is what it does with the next requests: take them when nil.
	answer http.HandlerFunc
}

func newDuckfunnel(t *testing.T) *fakeDuckfunnel {
	t.Helper()
	d := &fakeDuckfunnel{ids: map[string]bool{}}
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	d.url = server.URL
	return d
}

func (d *fakeDuckfunnel) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	id, secret, _ := request.BasicAuth()
	if request.URL.Path != "/v1/in" || id != duckfunnelID || secret != duckfunnelSecret {
		http.Error(writer, "no client has this ID and secret", http.StatusUnauthorized)
		return
	}
	d.mu.Lock()
	answer := d.answer
	d.mu.Unlock()
	if answer != nil {
		answer(writer, request)
		return
	}
	d.take(writer, request)
}

func (d *fakeDuckfunnel) take(writer http.ResponseWriter, request *http.Request) {
	var body struct{ Events []json.RawMessage }
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, event := range body.Events {
		var named struct{ ID string }
		_ = json.Unmarshal(event, &named)
		d.sent = append(d.sent, named.ID)
		if !d.ids[named.ID] {
			d.ids[named.ID] = true
			d.kept = append(d.kept, string(event))
		}
	}
	_, _ = writer.Write([]byte(`{"accepted":1,"duplicate":0,"dropped":0}`))
}

func (d *fakeDuckfunnel) answers(answer http.HandlerFunc) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answer = answer
}

type reported struct {
	Name, Account string
	Time          time.Time
	Properties    struct{ Sequence, Step, Variant string }
}

func (d *fakeDuckfunnel) events(t *testing.T) []reported {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	events := make([]reported, len(d.kept))
	for i, event := range d.kept {
		if err := json.Unmarshal([]byte(event), &events[i]); err != nil {
			t.Fatal(err)
		}
	}
	return events
}

func TestDuckfunnelHearsOfEachStartAndEmail(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	s.at(5 * time.Minute)
	// The signup happened before pochta heard of it: the sequence starts when it is taken.
	s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	s.at(time.Hour)
	s.at(2 * time.Hour)
	duckfunnel.mu.Lock()
	defer duckfunnel.mu.Unlock()
	expect(t, "events", len(duckfunnel.kept), 2)
	// Whole events, so that nothing in them can say how someone came: no url, no utm, no address.
	expect(t, "the start", withoutID(t, duckfunnel.kept[0]), `{"account":"usr_1","name":"sequence_started",`+
		`"properties":{"sequence":"welcome","variant":""},"time":"2031-03-03T09:05:00Z"}`)
	expect(t, "the email", withoutID(t, duckfunnel.kept[1]), `{"account":"usr_1","name":"email_sent",`+
		`"properties":{"sequence":"welcome","step":"hello","variant":""},"time":"2031-03-03T10:00:00Z"}`)
}

func withoutID(t *testing.T, event string) string {
	t.Helper()
	var fields object
	if err := json.Unmarshal([]byte(event), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "id")
	rest, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(rest)
}

func TestAnOutageLosesNoEventAndCountsNoneTwice(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	duckfunnel.answers(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "down", http.StatusServiceUnavailable)
	})
	s.send(signup("usr_1", "sam@example.test", "", 0))
	s.at(time.Hour)
	expect(t, "emails during the outage", len(s.ses.sent()), 1)
	expect(t, "events during the outage", len(duckfunnel.events(t)), 0)

	// What waits outlives the process. Then duckfunnel takes an event, and its answer is lost.
	s.restart(func(config string) string { return config })
	duckfunnel.answers(func(writer http.ResponseWriter, request *http.Request) {
		duckfunnel.take(httptest.NewRecorder(), request)
		http.Error(writer, "the proxy lost it", http.StatusBadGateway)
	})
	s.at(2 * time.Hour)
	duckfunnel.answers(nil)
	s.at(3 * time.Hour)
	s.at(4 * time.Hour)
	events := duckfunnel.events(t)
	expect(t, "events after it", len(events), 2)
	expect(t, "the first", events[0].Name, "sequence_started")
	expect(t, "the second", events[1].Name, "email_sent")
	expect(t, "when it was sent, not reported", events[1].Time, start.Add(time.Hour))
	expect(t, "requests: the lost one again, and no other", len(duckfunnel.sent), 3)
	expect(t, "emails after it", len(s.ses.sent()), 1)
}

func TestADuckfunnelThatNeverAnswersHoldsNoEmailBack(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	asked, release := make(chan struct{}, manyEmails), make(chan struct{})
	duckfunnel.answers(func(http.ResponseWriter, *http.Request) {
		asked <- struct{}{}
		<-release
	})
	s.send(signup("usr_1", "sam@example.test", "", 0))
	var moves sync.WaitGroup
	moves.Go(func() { s.doJSON(adminKey, http.MethodPost, "/v1/test/clock", object{"now": start}) })
	within(t, "duckfunnel is asked", asked)
	moves.Go(func() {
		s.doJSON(adminKey, http.MethodPost, "/v1/test/clock", object{"now": start.Add(time.Hour)})
	})
	within(t, "the email goes out while it is", s.ses.took)
	close(release)
	moves.Wait()
}

func within[T any](t *testing.T, what string, happens <-chan T) {
	t.Helper()
	select {
	case <-happens:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: it did not", what)
	}
}

func TestARefusedEventHoldsNoOtherBack(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	duckfunnel.answers(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `{"error":"never"}`, http.StatusBadRequest)
	})
	s.send(signup("usr_1", "sam@example.test", "", 0))
	s.at(time.Minute)
	duckfunnel.answers(nil)
	s.at(time.Hour)
	events := duckfunnel.events(t)
	expect(t, "events after the refused one", len(events), 1)
	expect(t, "the event", events[0].Name, "email_sent")
}

func split() sequence {
	s := welcome()
	s.Variants = []object{
		{"name": "fast", "weight": 1, "steps": object{
			"hello": object{"delay": "15m", "subject": "Quick", "text": "Quick, {{.FirstName}}."},
		}},
		{"name": "hour", "weight": 1},
		{"name": "none", "weight": 1, "holdout": true},
	}
	return s
}

func TestVariantsSplitASequence(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 1000, split())
	const people = 90
	for i := range people {
		id := "usr_" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		s.send(signup(id, id+"@example.test", "Sam", 0))
	}
	s.at(15 * time.Minute)
	fast := s.ses.sent()
	s.at(time.Hour)
	all := s.ses.sent()
	s.at(24 * time.Hour)
	expect(t, "emails a day later", len(s.ses.sent()), len(all))
	const unchanged = "Hi Sam,\n\nThanks for signing up. Which show are you bringing over?\n\nAda from Product"
	for i, each := range all {
		subject, body := "Your Product account", unchanged
		if i < len(fast) {
			subject, body = "Quick", "Quick, Sam."
		}
		expect(t, "subject", each.Header.Get("Subject"), subject)
		expect(t, "body", each.Body, body+"\n")
	}

	started, sent := map[string]string{}, map[string]int{}
	for _, event := range duckfunnel.events(t) {
		variant := event.Properties.Variant
		switch event.Name {
		case "sequence_started":
			started[event.Account] = variant
			sent[variant] += 0
		case "email_sent":
			sent[variant]++
			expect(t, "the variant of "+event.Account+"'s email", variant, started[event.Account])
		}
	}
	expect(t, "people who started", len(started), people)
	expect(t, "emails to the holdout", sent["none"], 0)
	expect(t, "emails to fast", sent["fast"], len(fast))
	expect(t, "emails to hour", sent["hour"], len(all)-len(fast))
	held := people - len(all)
	for name, count := range map[string]int{"fast": len(fast), "hour": len(all) - len(fast), "none": held} {
		if count < people/6 || count > people/2 {
			t.Errorf("%s got %d of %d people, far from a third", name, count, people)
		}
	}
}

func TestAPersonStaysInTheirVariant(t *testing.T) {
	t.Parallel()
	firstly, again := newDuckfunnel(t), newDuckfunnel(t)
	first, second := newReportingServer(t, firstly, 1000, split()), newReportingServer(t, again, 1000, split())
	ids := []string{"usr_1", "usr_2", "usr_3", "usr_4", "usr_5", "usr_6", "usr_7", "usr_8"}
	for i := range ids {
		first.send(signup(ids[i], ids[i]+"@example.test", "", 0))
		// Another installation, and people in another order: the hash alone decides.
		other := ids[len(ids)-1-i]
		second.send(signup(other, other+"@example.test", "", 0))
	}
	first.at(0)
	second.at(0)
	before := variants(t, firstly)
	for person, variant := range variants(t, again) {
		expect(t, person+"'s variant elsewhere", variant, before[person])
	}

	// Nearly everyone new would get hour now. Whoever is in fast already still gets fast's email.
	first.restart(func(config string) string {
		return strings.Replace(config, `"name":"hour","weight":1`, `"name":"hour","weight":1000000`, 1)
	})
	first.at(time.Hour)
	emails := 0
	for _, event := range firstly.events(t) {
		if event.Name == "email_sent" {
			emails++
			expect(t, event.Account+"'s variant when emailed", event.Properties.Variant, before[event.Account])
		}
	}
	quick, wantQuick := 0, 0
	for _, each := range first.ses.sent() {
		if each.Header.Get("Subject") == "Quick" {
			quick++
		}
	}
	for _, variant := range before {
		if variant == "fast" {
			wantQuick++
		}
	}
	if wantQuick == 0 || wantQuick == emails {
		t.Fatalf("the people picked prove nothing: %v", before)
	}
	expect(t, "fast's emails", quick, wantQuick)
}

func variants(t *testing.T, duckfunnel *fakeDuckfunnel) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, event := range duckfunnel.events(t) {
		if event.Name == "sequence_started" {
			found[event.Account] = event.Properties.Variant
		}
	}
	return found
}
