package e2e_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func jsonl(t *testing.T, records ...object) []byte {
	t.Helper()
	lines := make([]string, 0, len(records))
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(raw))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func TestImportingTwiceChangesNothingAndOldLinksUnsubscribe(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, welcome())
	files := map[string][]byte{
		"contacts": jsonl(t,
			object{"email": "old@example.test", "name": "Old Friend", "first_name": "Old", "source": "crm"},
			object{"email": "kim@example.test"}),
		"sends": jsonl(t,
			object{
				"recipient": "old@example.test", "sender": "Ada <ada@cold.test>", "subject": "Hello",
				"sent_at": "2030-12-11T10:00:00Z", "message_id": "ses-old-1", "label": "win-back", "outcome": "sent",
			},
			object{
				"recipient": "kim@example.test", "sender": "ada@cold.test", "subject": "A note",
				"sent_at": "2030-12-12T10:00:00Z",
			}),
		"suppressions": jsonl(t,
			object{"address": "dead.test", "scope": "domain", "reason": "dns", "at": "2030-12-01T00:00:00Z"},
			object{"address": "no@example.test", "scope": "address", "reason": "reply-no", "at": "2030-12-02T00:00:00Z"}),
		"links": jsonl(t, object{"path": "/unsubscribe/opaque0123", "email": "old@example.test"}),
	}
	for round := range 2 {
		for _, kind := range []string{"contacts", "sends", "suppressions", "links"} {
			got := s.do(adminKey, http.MethodPost, "/v1/import/"+kind, "application/jsonl", files[kind])
			if got.status != http.StatusOK {
				t.Fatalf("import %s: %d %s", kind, got.status, got.body)
			}
			var result struct{ Read, Added int }
			if err := json.Unmarshal(got.body, &result); err != nil {
				t.Fatal(err)
			}
			want := result.Read
			if round == 1 {
				want = 0
			}
			expect(t, kind+" added in round "+string(rune('1'+round)), result.Added, want)
		}
	}
	counts := read[status](s, "/v1/status")
	expect(t, "contacts", counts.Contacts, 2)
	expect(t, "imported sends", counts.ImportedSends, 2)
	expect(t, "suppressions", counts.Suppressions, 2)
	expect(t, "links", counts.Links, 1)

	bad := s.do(adminKey, http.MethodPost, "/v1/import/links", "application/jsonl",
		jsonl(t, object{"path": "/unsubscribe/fine", "email": "a@example.test"}, object{"path": "/u/x", "email": "b@x.test"}))
	expect(t, "a file with one bad line", bad.status, http.StatusBadRequest)
	expect(t, "links after the bad file", read[status](s, "/v1/status").Links, 1)

	expect(t, "old link asks", s.do("", http.MethodGet, "/unsubscribe/opaque0123", "", nil).status, http.StatusOK)
	done := s.do("", http.MethodPost, "/unsubscribe/opaque0123", "application/x-www-form-urlencoded",
		[]byte("List-Unsubscribe=One-Click"))
	expect(t, "old link one-click", done.status, http.StatusOK)
	blocked := read[[]suppression](s, "/v1/suppressions?address=old@example.test")
	if len(blocked) != 1 || blocked[0].Reason != "unsubscribe" {
		t.Fatalf("suppressions of the old address: %+v", blocked)
	}
	expect(t, "an old link never issued", s.do("", http.MethodPost, "/unsubscribe/forged", "", nil).status,
		http.StatusNotFound)

	// Imported suppressions hold for sequences: a whole dead domain, and a "no".
	s.send(signup("usr_dead", "someone@dead.test", "", 0))
	s.send(signup("usr_no", "no@example.test", "", 0))
	s.at(2 * time.Hour)
	expect(t, "emails to suppressed people", len(s.ses.sent()), 0)
}
