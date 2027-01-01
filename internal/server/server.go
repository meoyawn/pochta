// Package server answers pochta's HTTP API and its unsubscribe pages.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/meoyawn/pochta/internal/config"
	"github.com/meoyawn/pochta/internal/drip"
	"github.com/meoyawn/pochta/internal/openapi"
	"github.com/meoyawn/pochta/internal/report"
	"github.com/meoyawn/pochta/internal/store"
)

const (
	eventLimit   = 64 << 10
	importLimit  = 64 << 20
	pageLimit    = 4 << 10
	defaultLimit = 100
	mostLimit    = 1000
)

// Keys are the two secrets: Events may send events and forget people, Admin may do everything.
type Keys struct {
	Events, Admin string
}

// Server is the HTTP side of one installation.
type Server struct {
	Config *config.Config
	Store  *store.Store
	Drip   *drip.Drip
	Keys   Keys
	Log    *slog.Logger
	// Manual is set only in tests: POST /v1/test/clock moves it and sends what is due.
	Manual *drip.ManualClock
	// Reporter tells duckfunnel what happened, when the config names one. Only a test's clock calls it from here.
	Reporter *report.Reporter
}

// Handler routes every request.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /v1/events", s.events)
	mux.HandleFunc("POST /v1/forget", s.forget)
	mux.HandleFunc("GET /v1/status", s.admin(s.status))
	mux.HandleFunc("GET /v1/sends", s.admin(s.sends))
	mux.HandleFunc("GET /v1/scheduled", s.admin(s.scheduled))
	mux.HandleFunc("GET /v1/suppressions", s.admin(s.suppressions))
	mux.HandleFunc("POST /v1/suppressions", s.admin(s.suppress))
	mux.HandleFunc("DELETE /v1/suppressions", s.admin(s.unsuppress))
	mux.HandleFunc("POST /v1/import/{kind}", s.admin(s.importRecords))
	if s.Manual != nil {
		mux.HandleFunc("POST /v1/test/clock", s.admin(s.clock))
	}
	mux.HandleFunc("/", s.link)
	return mux
}

func (s *Server) health(writer http.ResponseWriter, request *http.Request) {
	if err := s.Store.Ping(request.Context()); err != nil {
		http.Error(writer, "database", http.StatusServiceUnavailable)
		return
	}
	writer.WriteHeader(http.StatusOK)
}

func refuse(writer http.ResponseWriter, status int, message string) {
	writeJSON(writer, status, openapi.Problem{Message: message})
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

func (s *Server) fail(writer http.ResponseWriter, request *http.Request, err error) {
	s.Log.ErrorContext(request.Context(), "request failed", "path", request.URL.Path, "error", err)
	refuse(writer, http.StatusInternalServerError, "pochta could not do that")
}

// key is the bearer key a request carries, and whether it is admin's.
func (s *Server) key(request *http.Request) (valid, admin bool) {
	given, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !found || given == "" {
		return false, false
	}
	if equal(given, s.Keys.Admin) {
		return true, true
	}
	return s.Keys.Events != "" && equal(given, s.Keys.Events), false
}

func equal(given, key string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(key)) == 1
}

func (s *Server) admin(handler http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		valid, admin := s.key(request)
		switch {
		case !valid:
			refuse(writer, http.StatusUnauthorized, "a key is needed")
		case !admin:
			refuse(writer, http.StatusForbidden, "only the admin key may")
		default:
			handler(writer, request)
		}
	}
}

func (s *Server) events(writer http.ResponseWriter, request *http.Request) {
	if valid, _ := s.key(request); !valid {
		refuse(writer, http.StatusUnauthorized, "a key is needed")
		return
	}
	var given openapi.Event
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, eventLimit)).Decode(&given); err != nil {
		refuse(writer, http.StatusBadRequest, "the body is not an event: "+err.Error())
		return
	}
	now := s.Drip.Clock.Now()
	event, err := checkEvent(given, now)
	if err != nil {
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	recorded, err := s.Store.Record(request.Context(), event, s.plans())
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	if len(recorded.Started) > 0 {
		s.Drip.Wake()
	}
	writeJSON(writer, http.StatusOK, openapi.EventResult{
		Duplicate: recorded.Duplicate, Started: recorded.Started, Exited: recorded.Exited,
	})
}

func (s *Server) forget(writer http.ResponseWriter, request *http.Request) {
	if valid, _ := s.key(request); !valid {
		refuse(writer, http.StatusUnauthorized, "a key is needed")
		return
	}
	var given openapi.Forget
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, eventLimit)).Decode(&given); err != nil {
		refuse(writer, http.StatusBadRequest, "the body does not say whom to forget: "+err.Error())
		return
	}
	email, err := checkForget(given)
	if err != nil {
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.Forget(request.Context(), given.Id, email); err != nil {
		s.fail(writer, request, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) plans() []store.Plan {
	plans := make([]store.Plan, 0, len(s.Config.Sequences))
	for _, sequence := range s.Config.Sequences {
		plans = append(plans, store.Plan{
			Name: sequence.Name, Trigger: sequence.Trigger, Exit: sequence.Exit,
			FirstStep: sequence.Steps[0].Name, FirstDelay: sequence.Steps[0].After,
		})
	}
	return plans
}

func limit(request *http.Request) int {
	given, err := strconv.Atoi(request.URL.Query().Get("limit"))
	if err != nil || given < 1 {
		return defaultLimit
	}
	return min(given, mostLimit)
}

// count32 is a count as the wire carries it.
func count32(count int) int32 { return int32(min(count, math.MaxInt32)) } //nolint:gosec // Capped above.

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

func (s *Server) status(writer http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	counts, err := s.Store.Count(ctx)
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	today, err := s.today(ctx)
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, openapi.Status{
		People: count32(counts.People), Active: count32(counts.Active), Scheduled: count32(counts.Scheduled),
		Sent: count32(counts.Sent), ImportedSends: count32(counts.ImportedSends),
		Suppressions: count32(counts.Suppressions), Links: count32(counts.Links), Contacts: count32(counts.Contacts),
		Today: today,
	})
}

// today counts each sending domain's emails since midnight UTC.
func (s *Server) today(ctx context.Context) ([]openapi.DomainToday, error) {
	since := store.DayStart(s.Drip.Clock.Now())
	seen := map[string]bool{}
	today := []openapi.DomainToday{}
	for _, sequence := range s.Config.Sequences {
		for _, step := range sequence.Steps {
			domain := step.From.Domain
			if seen[domain] {
				continue
			}
			seen[domain] = true
			sent, err := s.Store.SentSince(ctx, domain, since)
			if err != nil {
				return nil, err
			}
			today = append(today, openapi.DomainToday{
				Domain: domain, Sent: count32(sent), Cap: count32(s.Config.DailyCaps[domain]),
			})
		}
	}
	return today, nil
}

func (s *Server) sends(writer http.ResponseWriter, request *http.Request) {
	recipient := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("recipient")))
	sends, err := s.Store.Sends(request.Context(), recipient, limit(request))
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	listed := make([]openapi.Send, 0, len(sends))
	for _, send := range sends {
		item := openapi.Send{
			Recipient: send.Recipient, Sender: send.Sender, Subject: send.Subject, Label: send.Label,
			SentAt: stamp(send.SentAt), Origin: send.Origin, Outcome: send.Outcome,
		}
		if send.ProviderID != "" {
			item.ProviderId = &send.ProviderID
		}
		listed = append(listed, item)
	}
	writeJSON(writer, http.StatusOK, listed)
}

func (s *Server) scheduled(writer http.ResponseWriter, request *http.Request) {
	upcoming, err := s.Store.Scheduled(request.Context(), limit(request))
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	listed := make([]openapi.Scheduled, 0, len(upcoming))
	for _, step := range upcoming {
		listed = append(listed, openapi.Scheduled{
			Sequence: step.Sequence, Step: step.Step, Recipient: step.Recipient, DueAt: stamp(step.DueAt),
		})
	}
	writeJSON(writer, http.StatusOK, listed)
}

func (s *Server) suppressions(writer http.ResponseWriter, request *http.Request) {
	address := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("address")))
	found, err := s.Store.Suppressions(request.Context(), address, limit(request))
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	listed := make([]openapi.Suppression, 0, len(found))
	for _, suppression := range found {
		item := openapi.Suppression{
			Scope: openapi.Scope(suppression.Scope), Value: suppression.Value, Reason: suppression.Reason,
			At: stamp(suppression.At),
		}
		if suppression.Note != "" {
			item.Note = &suppression.Note
		}
		listed = append(listed, item)
	}
	writeJSON(writer, http.StatusOK, listed)
}

func (s *Server) suppress(writer http.ResponseWriter, request *http.Request) {
	var given openapi.SuppressionInput
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, eventLimit)).Decode(&given); err != nil {
		refuse(writer, http.StatusBadRequest, "the body is not a suppression: "+err.Error())
		return
	}
	note := ""
	if given.Note != nil {
		note = *given.Note
	}
	suppression, err := checkSuppression(string(given.Scope), given.Value, given.Reason, note, s.Drip.Clock.Now())
	if err != nil {
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.Suppress(request.Context(), suppression); err != nil {
		s.fail(writer, request, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) unsuppress(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	suppression, err := checkSuppression(query.Get("scope"), query.Get("value"), "unsuppress", "", time.Time{})
	if err != nil {
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.Unsuppress(request.Context(), suppression.Scope, suppression.Value); err != nil {
		s.fail(writer, request, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) importRecords(writer http.ResponseWriter, request *http.Request) {
	parsed, err := readImport(request.PathValue("kind"), http.MaxBytesReader(writer, request.Body, importLimit))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		refuse(writer, http.StatusRequestEntityTooLarge, "the body is over 64 MiB: import it in parts")
		return
	case err != nil:
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	added, err := s.Store.Import(request.Context(), parsed.contacts, parsed.sends, parsed.suppressions, parsed.links,
		s.Drip.Clock.Now())
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	writeJSON(writer, http.StatusOK, openapi.ImportResult{Read: count32(parsed.read), Added: count32(added)})
}

// clock moves a test's clock and sends what is then due, before it answers.
func (s *Server) clock(writer http.ResponseWriter, request *http.Request) {
	var given struct {
		Now time.Time `json:"now"`
	}
	if err := json.NewDecoder(request.Body).Decode(&given); err != nil {
		refuse(writer, http.StatusBadRequest, err.Error())
		return
	}
	s.Manual.Set(given.Now)
	if err := s.Drip.Pass(request.Context()); err != nil {
		s.fail(writer, request, err)
		return
	}
	s.Reporter.Pass(request.Context())
	writer.WriteHeader(http.StatusNoContent)
}

// ownPage is the page of a config that names no page_file.
var ownPage = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{.Title}}</title>
<style>
body { font: 17px/1.5 system-ui, sans-serif; max-width: 30rem; margin: 15vh auto; padding: 0 1.25rem; color: #222; }
button { font: inherit; padding: 0.5rem 1.25rem; cursor: pointer; }
</style>
<h1>{{.Title}}</h1>
<p>{{.Text}}</p>
{{if .Ask}}<form method="post"><button type="submit">Unsubscribe</button></form>{{end}}
`))

func (s *Server) show(writer http.ResponseWriter, status int, data config.Page) {
	page := s.Config.Page
	if page == nil {
		page = ownPage
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.WriteHeader(status)
	_ = page.Execute(writer, data)
}

// link answers unsubscribe links, pochta's own and imported: GET asks, POST unsubscribes (RFC 8058 one-click too).
func (s *Server) link(writer http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	path := request.URL.Path
	if request.Method != http.MethodGet && request.Method != http.MethodPost && request.Method != http.MethodHead {
		writer.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(writer, "", http.StatusMethodNotAllowed)
		return
	}
	email, err := s.Store.Link(ctx, path)
	if errors.Is(err, store.ErrNotFound) || path == "/" {
		s.show(writer, http.StatusNotFound, config.Page{
			Title: "This link is no longer valid", Text: "Reply to any email we sent you, and we'll stop.",
		})
		return
	}
	if err != nil {
		s.fail(writer, request, err)
		return
	}
	if request.Method != http.MethodPost {
		s.show(writer, http.StatusOK, config.Page{
			Ask: true, Email: email,
			Title: "Unsubscribe", Text: "Stop emails from " + s.Config.Product + " to " + email + "?",
		})
		return
	}
	_ = http.MaxBytesReader(writer, request.Body, pageLimit)
	if _, err := s.Store.Unsubscribe(ctx, path, s.Drip.Clock.Now()); err != nil {
		s.fail(writer, request, err)
		return
	}
	s.Log.InfoContext(ctx, "unsubscribed", "path_prefix", prefix(path))
	s.show(writer, http.StatusOK, config.Page{
		Done: true, Email: email,
		Title: "You're unsubscribed", Text: s.Config.Product + " won't email " + email + " again.",
	})
}

// prefix is a path without its token, safe to log.
func prefix(path string) string {
	if cut := strings.LastIndex(path, "/"); cut > 0 {
		return path[:cut+1]
	}
	return "/"
}
