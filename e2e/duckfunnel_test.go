package e2e_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite" // The driver.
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
	Properties    struct{ Sequence, Step string }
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
		`"properties":{"sequence":"welcome"},"time":"2031-03-03T09:05:00Z"}`)
	expect(t, "the email", withoutID(t, duckfunnel.kept[1]), `{"account":"usr_1","name":"email_sent",`+
		`"properties":{"sequence":"welcome","step":"hello"},"time":"2031-03-03T10:00:00Z"}`)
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
	asked := make(chan struct{}, manyEmails)
	duckfunnel.answers(func(writer http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		http.Error(writer, "down", http.StatusServiceUnavailable)
	})
	s.send(signup("usr_1", "sam@example.test", "", 0))
	s.atUntil(time.Hour, "duckfunnel is asked while it is down", asked)
	expect(t, "emails during the outage", len(s.ses.sent()), 1)
	expect(t, "events during the outage", len(duckfunnel.events(t)), 0)

	// What waits outlives the process. Then duckfunnel takes the events, and its answer is lost.
	s.stop()
	s.run()
	taken := make(chan struct{}, manyEmails)
	duckfunnel.answers(func(writer http.ResponseWriter, request *http.Request) {
		duckfunnel.take(httptest.NewRecorder(), request)
		taken <- struct{}{}
		http.Error(writer, "the proxy lost it", http.StatusBadGateway)
	})
	s.atUntil(2*time.Hour, "duckfunnel takes the events", taken)
	duckfunnel.answers(nil)
	s.at(3 * time.Hour)
	s.at(4 * time.Hour)
	events := duckfunnel.events(t)
	expect(t, "events after it", len(events), 2)
	expect(t, "the first", events[0].Name, "sequence_started")
	expect(t, "the second", events[1].Name, "email_sent")
	expect(t, "when it was sent, not reported", events[1].Time, start.Add(time.Hour))
	const twice = 2
	expect(t, "events sent: each again, and then no more", len(duckfunnel.sent), twice*len(events))
	expect(t, "emails after it", len(s.ses.sent()), 1)
}

func TestADuckfunnelThatNeverAnswersHoldsNoEmailBack(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	asked, release := make(chan struct{}, manyEmails), make(chan struct{})
	duckfunnel.answers(func(writer http.ResponseWriter, request *http.Request) {
		asked <- struct{}{}
		<-release
		duckfunnel.take(writer, request)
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

func TestTheSecretGoesNowhereDuckfunnelPoints(t *testing.T) {
	t.Parallel()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("pochta followed a redirect")
	}))
	t.Cleanup(elsewhere.Close)
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	duckfunnel.answers(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere.URL, http.StatusTemporaryRedirect)
	})
	s.send(signup("usr_1", "sam@example.test", "", 0))
	s.at(time.Minute)
	duckfunnel.answers(nil)
	s.at(2 * time.Minute)
	expect(t, "events once it points nowhere", len(duckfunnel.events(t)), 1)
}

// v0.3.0 gave two tables a column that nothing fills any more.
func TestWhatV030LeftGoesOnWithoutItsColumns(t *testing.T) {
	t.Parallel()
	duckfunnel := newDuckfunnel(t)
	s := newReportingServer(t, duckfunnel, 25, welcome())
	s.send(signup("usr_1", "sam@example.test", "", 0))
	s.stop()
	db, err := sql.Open("sqlite", filepath.Join(s.data, "pochta.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE enrollments ADD COLUMN variant TEXT NOT NULL DEFAULT '';
		ALTER TABLE reports RENAME TO old;
		CREATE TABLE reports (id TEXT PRIMARY KEY, name TEXT NOT NULL, person_id TEXT NOT NULL,
			sequence TEXT NOT NULL, step TEXT NOT NULL, variant TEXT NOT NULL, at INTEGER NOT NULL) STRICT;
		INSERT INTO reports SELECT id, name, person_id, sequence, step, '', at FROM old;
		DROP TABLE old`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s.run()
	s.at(time.Hour)
	expect(t, "emails", len(s.ses.sent()), 1)
	events := duckfunnel.events(t)
	expect(t, "events", len(events), 2)
	expect(t, "what waited", events[0].Name, "sequence_started")
	expect(t, "what came after", events[1].Name, "email_sent")
}
