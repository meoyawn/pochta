// Package e2e drives the real binary over HTTP, with SES answered by a fake that keeps what it was sent.
package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pochta "github.com/meoyawn/pochta/sdk/go"
)

const (
	startTimeout = 20 * time.Second
	adminKey     = "admin-key-of-at-least-thirty-two-characters"
	eventsKey    = "events-key-of-at-least-thirty-two-characters"
	manyEmails   = 1000
	base         = "http://links.product.test"
)

// start is when every test's clock starts: a Monday, 09:00 UTC.
var start = time.Date(2031, 3, 3, 9, 0, 0, 0, time.UTC)

var binary string

func TestMain(m *testing.M) {
	os.Exit(buildAndRun(m))
}

func buildAndRun(m *testing.M) int {
	directory, err := os.MkdirTemp("", "pochta-e2e-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(directory)
	binary = filepath.Join(directory, "pochta")
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, "../cmd/pochta")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		panic(fmt.Errorf("build pochta: %w", err))
	}
	return m.Run()
}

type object = map[string]any

// fakeSES answers SendEmail and GetSuppressedDestination, and keeps every email.
type fakeSES struct {
	mu sync.Mutex
	// took says whom each email went to, as SES takes it.
	took       chan string
	emails     []email
	suppressed map[string]string
}

// email is one email SES took.
type email struct {
	To     string
	Header mail.Header
	Body   string
	// HTML is the second part of an email that has two.
	HTML string
}

// parts reads an email's body, and its HTML when it has any.
func parts(message *mail.Message) (body, html string, err error) {
	kind, params, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil {
		return "", "", err
	}
	unix := func(raw []byte) string { return strings.ReplaceAll(string(raw), "\r\n", "\n") }
	if kind != "multipart/alternative" {
		raw, err := io.ReadAll(quotedprintable.NewReader(message.Body))
		return unix(raw), "", err
	}
	// The reader undoes quoted-printable itself.
	both := multipart.NewReader(message.Body, params["boundary"])
	var read []string
	for _, want := range []string{"text/plain; charset=utf-8", "text/html; charset=utf-8"} {
		part, err := both.NextPart()
		if err != nil {
			return "", "", err
		}
		if got := part.Header.Get("Content-Type"); got != want {
			return "", "", fmt.Errorf("a part is %q, want %q", got, want)
		}
		raw, err := io.ReadAll(part)
		if err != nil {
			return "", "", err
		}
		read = append(read, unix(raw))
	}
	if _, err := both.NextPart(); !errors.Is(err, io.EOF) {
		return "", "", fmt.Errorf("after the HTML came %w, not the end", err)
	}
	return read[0], read[1], nil
}

func (f *fakeSES) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/v2/email/outbound-emails":
		var input struct {
			FromEmailAddress string
			Destination      struct{ ToAddresses []string }
			Content          struct{ Raw struct{ Data []byte } }
		}
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		message, err := mail.ReadMessage(bytes.NewReader(input.Content.Raw.Data))
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		// SES writes FromEmailAddress over the raw message's From header.
		if input.FromEmailAddress != "" {
			message.Header["From"] = []string{input.FromEmailAddress}
		}
		body, html, err := parts(message)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		f.emails = append(f.emails, email{
			To:     strings.Join(input.Destination.ToAddresses, ","),
			Header: message.Header, Body: body, HTML: html,
		})
		f.took <- f.emails[len(f.emails)-1].To
		writer.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(writer, `{"MessageId":"ses-%d"}`, len(f.emails))
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/v2/email/suppression/addresses/"):
		address, _ := url.PathUnescape(strings.TrimPrefix(request.URL.Path, "/v2/email/suppression/addresses/"))
		reason, found := f.suppressed[address]
		writer.Header().Set("Content-Type", "application/json")
		if !found {
			writer.Header().Set("X-Amzn-Errortype", "NotFoundException")
			writer.WriteHeader(http.StatusNotFound)
			_, _ = writer.Write([]byte(`{"message":"not on the suppression list"}`))
			return
		}
		_, _ = fmt.Fprintf(writer, `{"SuppressedDestination":{"EmailAddress":%q,"Reason":%q,"LastUpdateTime":1}}`,
			address, reason)
	default:
		http.Error(writer, "not SES", http.StatusNotFound)
	}
}

func (f *fakeSES) sent() []email {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]email(nil), f.emails...)
}

// server is one running pochta with its own data, config, SES and clock.
type server struct {
	t       *testing.T
	address string
	ses     *fakeSES
	client  *http.Client
	events  *pochta.Client
	// data and config are what it runs on, so a test can run it again on them.
	data, config string
	process      *exec.Cmd
}

// sequence is one sequence of a test's config.
type sequence struct {
	Name    string   `json:"name"`
	Trigger string   `json:"trigger"`
	Exit    []string `json:"exit,omitempty"`
	Expire  string   `json:"expire,omitempty"`
	Steps   []step   `json:"steps"`
}

type step struct {
	Name    string `json:"name"`
	Delay   string `json:"delay"`
	Sender  string `json:"sender"`
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text,omitempty"`
	// Command writes the email in place of Subject and Text.
	Command []string `json:"command,omitempty"`
	Timeout string   `json:"timeout,omitempty"`
}

const welcomeText = "{{if .FirstName}}Hi {{.FirstName}},{{else}}Hi,{{end}}\n\nThanks for signing up. Which show " +
	"are you bringing over?\n\nAda from Product"

func welcome() sequence {
	return sequence{
		Name: "welcome", Trigger: "signup.completed", Exit: []string{"subscription.started"},
		Steps: []step{{
			Name: "hello", Delay: "1h", Sender: "ada", Subject: "Your Product account", Text: welcomeText,
		}},
	}
}

func newServer(t *testing.T, dailyCap int, sequences ...sequence) *server {
	t.Helper()
	return newReportingServer(t, nil, dailyCap, sequences...)
}

// newReportingServer is a server that tells a duckfunnel what it does, when there is one.
func newReportingServer(t *testing.T, duckfunnel *fakeDuckfunnel, dailyCap int, sequences ...sequence) *server {
	t.Helper()
	s := &server{
		t: t, ses: &fakeSES{suppressed: map[string]string{}, took: make(chan string, manyEmails)},
		client: &http.Client{}, data: t.TempDir(), config: filepath.Join(t.TempDir(), "pochta.json"),
	}
	ses := httptest.NewServer(s.ses)
	t.Cleanup(ses.Close)
	configuration := object{
		"product": "Product",
		"senders": object{"ada": object{
			"from": "Ada from Product <hello@product.test>", "reply_to": "hello@product.test",
		}},
		"daily_caps": object{"product.test": dailyCap},
		"sequences":  sequences,
		"ses":        object{"region": "eu-central-1", "endpoint": ses.URL},
	}
	if duckfunnel != nil {
		configuration["duckfunnel"] = object{"url": duckfunnel.url}
	}
	raw, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stop)
	s.run()
	return s
}

// setPage gives its config a page_file, which its next run reads.
func (s *server) setPage(page string) {
	s.t.Helper()
	raw, err := os.ReadFile(s.config)
	if err != nil {
		s.t.Fatal(err)
	}
	var configuration object
	if err := json.Unmarshal(raw, &configuration); err != nil {
		s.t.Fatal(err)
	}
	configuration["page_file"] = "page.html"
	if raw, err = json.Marshal(configuration); err != nil {
		s.t.Fatal(err)
	}
	for file, content := range map[string][]byte{
		s.config: raw, filepath.Join(filepath.Dir(s.config), "page.html"): []byte(page),
	} {
		if err := os.WriteFile(file, content, 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
}

// run starts the server's process on its data and config.
func (s *server) run() {
	t := s.t
	t.Helper()
	s.process = exec.CommandContext(context.Background(), binary, "serve", "--data", s.data, "--config", s.config,
		"--base", base, "--listen", "127.0.0.1:0")
	s.process.Env = []string{
		"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "POCHTA_ADMIN_KEY=" + adminKey, "POCHTA_EVENTS_KEY=" + eventsKey,
		"POCHTA_DUCKFUNNEL_KEY=" + duckfunnelID + ":" + duckfunnelSecret,
		"POCHTA_TEST_CLOCK=" + start.Format(time.RFC3339),
		"AWS_ACCESS_KEY_ID=test", "AWS_SECRET_ACCESS_KEY=test", "AWS_EC2_METADATA_DISABLED=true",
	}
	s.address = s.start(s.process)
	origin, err := url.Parse(s.url())
	if err != nil {
		t.Fatal(err)
	}
	s.events = pochta.New(origin, eventsKey)
}

func (s *server) stop() {
	_ = s.process.Process.Signal(syscall.SIGTERM)
	var exit *exec.ExitError
	if err := s.process.Wait(); err != nil && !errors.As(err, &exit) {
		s.t.Error(err)
	}
}

// start runs the server's process and waits for it to say where it listens.
func (s *server) start(process *exec.Cmd) string {
	t := s.t
	t.Helper()
	logs, err := process.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	lines, found := bufio.NewScanner(logs), make(chan string, 1)
	go func() {
		for lines.Scan() {
			var line struct{ Address, Level string }
			if err := json.Unmarshal(lines.Bytes(), &line); err != nil || line.Level != "INFO" {
				fmt.Fprintln(os.Stderr, lines.Text())
			}
			if line.Address != "" {
				found <- line.Address
			}
		}
	}()
	select {
	case address := <-found:
		return address
	case <-time.After(startTimeout):
		t.Fatal("the server did not start")
		return ""
	}
}

func (s *server) url() string { return "http://" + s.address }

type answer struct {
	status int
	header http.Header
	body   []byte
}

// do calls the server with a key, or none.
func (s *server) do(key, method, path string, contentType string, body []byte) answer {
	s.t.Helper()
	request, err := http.NewRequestWithContext(s.t.Context(), method, s.url()+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := s.client.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return answer{response.StatusCode, response.Header, raw}
}

func (s *server) doJSON(key, method, path string, value any) answer {
	s.t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.do(key, method, path, "application/json", raw)
}

// read gets a path as admin and decodes the answer.
func read[T any](s *server, path string) T {
	s.t.Helper()
	got := s.do(adminKey, http.MethodGet, path, "", nil)
	if got.status != http.StatusOK {
		s.t.Fatalf("GET %s: %d %s", path, got.status, got.body)
	}
	var into T
	if err := json.Unmarshal(got.body, &into); err != nil {
		s.t.Fatalf("GET %s: %v in %s", path, err, got.body)
	}
	return into
}

// at moves the clock to a time after the start, and sends what is due by then before it returns.
func (s *server) at(after time.Duration) {
	s.t.Helper()
	got := s.doJSON(adminKey, http.MethodPost, "/v1/test/clock", object{"now": start.Add(after)})
	if got.status != http.StatusNoContent {
		s.t.Fatalf("move the clock: %d %s", got.status, got.body)
	}
}

// atUntil moves the clock and hangs up once something happens: a duckfunnel that is down is asked again and again.
func (s *server) atUntil(after time.Duration, what string, happens <-chan struct{}) {
	s.t.Helper()
	ctx, hangUp := context.WithCancel(s.t.Context())
	defer hangUp()
	raw, err := json.Marshal(object{"now": start.Add(after)})
	if err != nil {
		s.t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url()+"/v1/test/clock", bytes.NewReader(raw))
	if err != nil {
		s.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+adminKey)
	var asking sync.WaitGroup
	asking.Go(func() {
		if response, err := s.client.Do(request); err == nil {
			_ = response.Body.Close()
			s.t.Errorf("the clock's move ended by itself: %s", response.Status)
		}
	})
	within(s.t, what, happens)
	hangUp()
	asking.Wait()
}

// send sends an event with the SDK.
func (s *server) send(event pochta.Event) pochta.Result {
	s.t.Helper()
	result, err := s.events.Send(s.t.Context(), event)
	if err != nil {
		s.t.Fatalf("send %s: %v", event.ID, err)
	}
	return result
}

func signup(id, address, firstName string, after time.Duration) pochta.Event {
	return pochta.Event{
		ID: "signup:" + id, Type: "signup.completed", Time: start.Add(after),
		Person: pochta.Person{ID: id, Email: address, FirstName: firstName},
	}
}

func expect[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}
