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
	mu         sync.Mutex
	emails     []email
	suppressed map[string]string
}

// email is one email SES took.
type email struct {
	To     string
	Header mail.Header
	Body   string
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
		body, err := io.ReadAll(quotedprintable.NewReader(message.Body))
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		f.emails = append(f.emails, email{
			To:     strings.Join(input.Destination.ToAddresses, ","),
			Header: message.Header, Body: strings.ReplaceAll(string(body), "\r\n", "\n"),
		})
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
}

// sequence is one sequence of a test's config.
type sequence struct {
	Name    string   `json:"name"`
	Trigger string   `json:"trigger"`
	Exit    []string `json:"exit,omitempty"`
	Steps   []step   `json:"steps"`
}

type step struct {
	Name    string `json:"name"`
	Delay   string `json:"delay"`
	Sender  string `json:"sender"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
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
	s := &server{t: t, ses: &fakeSES{suppressed: map[string]string{}}, client: &http.Client{}}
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
	raw, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pochta.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	process := exec.CommandContext(context.Background(), binary, "serve", "--data", t.TempDir(), "--config", path,
		"--base", base, "--listen", "127.0.0.1:0")
	process.Env = []string{
		"HOME=" + t.TempDir(), "POCHTA_ADMIN_KEY=" + adminKey, "POCHTA_EVENTS_KEY=" + eventsKey,
		"POCHTA_TEST_CLOCK=" + start.Format(time.RFC3339),
		"AWS_ACCESS_KEY_ID=test", "AWS_SECRET_ACCESS_KEY=test", "AWS_EC2_METADATA_DISABLED=true",
	}
	s.address = s.start(process)
	origin, err := url.Parse(s.url())
	if err != nil {
		t.Fatal(err)
	}
	s.events = pochta.New(origin, eventsKey)
	return s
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
	t.Cleanup(func() {
		_ = process.Process.Signal(syscall.SIGTERM)
		var exit *exec.ExitError
		if err := process.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	})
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
