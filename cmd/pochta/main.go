// Command pochta is a single-binary drip email server on Amazon SES, and its command line.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/meoyawn/pochta/internal/config"
	"github.com/meoyawn/pochta/internal/drip"
	"github.com/meoyawn/pochta/internal/openapi"
	"github.com/meoyawn/pochta/internal/report"
	"github.com/meoyawn/pochta/internal/server"
	"github.com/meoyawn/pochta/internal/ses"
	"github.com/meoyawn/pochta/internal/store"
)

const usage = `pochta is a single-binary drip email server on Amazon SES.

On the server, with POCHTA_ADMIN_KEY (and POCHTA_EVENTS_KEY, for a backend that only sends events), AWS credentials
and, when the config names a duckfunnel, POCHTA_DUCKFUNNEL_KEY in the environment:
  pochta serve --data DIR --config FILE --base URL [--listen ADDR]
                                takes the socket systemd passes in place of ADDR (socket activation)
  pochta key                    print a new random key

Anywhere, with POCHTA_URL and POCHTA_KEY (the admin key):
  pochta status
  pochta scheduled [--limit N]
  pochta sends [--recipient ADDRESS] [--limit N]
  pochta suppressions [--address ADDRESS] [--limit N]
  pochta suppress ADDRESS|DOMAIN --reason REASON [--note TEXT]
  pochta unsuppress ADDRESS|DOMAIN
  pochta forget ID [--address ADDRESS]
  pochta import contacts|sends|suppressions|links FILE.jsonl
`

const (
	shutdownTimeout = 20 * time.Second
	readTimeout     = 30 * time.Second
	exitUsage       = 2
	keyBytes        = 32
	shortestKey     = 32
	cliTimeout      = 5 * time.Minute
	// importArgs are an import's kind and file.
	importArgs = 2
	// systemdSocket is the first file descriptor systemd passes a socket-activated service (SD_LISTEN_FDS_START).
	systemdSocket = 3
)

var version = "dev"

var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if errors.Is(err, errUsage) {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pochta:", err)
		os.Exit(1)
	}
}

type flags struct {
	data, config, base, listen       string
	recipient, address, reason, note string
	limit                            int
	rest                             []string
}

func parse(command string, args []string) (*flags, error) {
	given := &flags{}
	set := flag.NewFlagSet(command, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	set.StringVar(&given.data, "data", "", "directory the database is kept in")
	set.StringVar(&given.config, "config", "", "the config file")
	set.StringVar(&given.base, "base", "", "public origin, such as https://links.example.com")
	set.StringVar(&given.listen, "listen", "127.0.0.1:8792", "address to listen on")
	set.StringVar(&given.recipient, "recipient", "", "only emails to this address")
	set.StringVar(&given.address, "address", "", "only what blocks this address, or whom to forget")
	set.StringVar(&given.reason, "reason", "", "why: unsubscribe, reply-no, bounce...")
	set.StringVar(&given.note, "note", "", "what to remember of it")
	set.IntVar(&given.limit, "limit", 0, "how many")
	// Flags may come before, between and after what has no flag's name.
	for len(args) > 0 {
		if err := set.Parse(args); err != nil {
			return nil, errUsage
		}
		if set.NArg() == 0 {
			break
		}
		given.rest = append(given.rest, set.Arg(0))
		args = set.Args()[1:]
	}
	return given, nil
}

func run(ctx context.Context, args []string, output io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	command := args[0]
	given, err := parse(command, args[1:])
	if err != nil {
		return err
	}
	switch command {
	case "version":
		_, err := fmt.Fprintln(output, version)
		return err
	case "key":
		raw := make([]byte, keyBytes)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		_, err := fmt.Fprintln(output, base64.RawURLEncoding.EncodeToString(raw))
		return err
	case "serve":
		return serve(ctx, given)
	}
	remote, err := newRemote()
	if err != nil {
		return err
	}
	return remote.command(ctx, command, given, output)
}

func serve(ctx context.Context, given *flags) error {
	base, keys, err := serveFlags(given)
	if err != nil {
		return err
	}
	loaded, err := config.Load(given.config)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	data, err := store.Open(ctx, given.data)
	if err != nil {
		return err
	}
	defer data.Close()
	reporter, err := newReporter(loaded, data, log)
	if err != nil {
		return err
	}
	mailer, err := ses.New(ctx, loaded.SES.Region, loaded.SES.ConfigurationSet, loaded.SES.Endpoint)
	if err != nil {
		return err
	}
	dripper := &drip.Drip{
		Config: loaded, Store: data, Mailer: mailer, Clock: drip.RealClock{}, Base: base.String(), Log: log,
	}
	manual, err := testClock()
	if err != nil {
		return err
	}
	if manual != nil {
		dripper.Clock = manual
	}
	lost, err := data.Interrupted(ctx, dripper.Clock.Now())
	if err != nil {
		return err
	}
	if lost > 0 {
		log.WarnContext(ctx, "steps were sending when pochta stopped, and are not sent again", "steps", lost)
	}
	listener, err := listen(ctx, given.listen)
	if err != nil {
		return err
	}
	handler := (&server.Server{
		Config: loaded, Store: data, Drip: dripper, Keys: keys, Log: log, Manual: manual, Reporter: reporter,
	}).Handler()
	log.InfoContext(ctx, "listening", "address", listener.Addr().String(), "version", version)
	if manual == nil {
		defer work(ctx, dripper, reporter)()
	}
	return attend(ctx, handler, listener)
}

// work sends what is due and reports it until what it returns is called, which waits for the last pass: one that is
// stopped while a program writes an email puts its step back, and the database must still be open.
func work(ctx context.Context, dripper *drip.Drip, reporter *report.Reporter) func() {
	working, stop := context.WithCancel(ctx)
	var pass sync.WaitGroup
	pass.Go(func() { _ = dripper.Run(working) })
	// On its own, so nothing duckfunnel does holds an email back.
	go reporter.Run(working)
	return func() {
		stop()
		pass.Wait()
	}
}

// newReporter has the store keep reports and makes what sends them, when the config names a duckfunnel.
func newReporter(loaded *config.Config, data *store.Store, log *slog.Logger) (*report.Reporter, error) {
	if loaded.Duckfunnel == nil {
		return nil, nil
	}
	id, secret, _ := strings.Cut(os.Getenv("POCHTA_DUCKFUNNEL_KEY"), ":")
	if id == "" || secret == "" {
		return nil, errors.New("POCHTA_DUCKFUNNEL_KEY must be a duckfunnel server client's ID:SECRET")
	}
	data.Reporting = true
	return report.New(data, loaded.Duckfunnel.Origin, id, secret, log), nil
}

// serveFlags checks what serve was given: its flags, and the keys in its environment.
func serveFlags(given *flags) (*url.URL, server.Keys, error) {
	keys := server.Keys{Events: os.Getenv("POCHTA_EVENTS_KEY"), Admin: os.Getenv("POCHTA_ADMIN_KEY")}
	if given.data == "" || given.config == "" {
		return nil, keys, errUsage
	}
	base, err := url.Parse(given.base)
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.Path != "" {
		return nil, keys, fmt.Errorf("base %q must be an origin, such as https://links.example.com", given.base)
	}
	if len(keys.Admin) < shortestKey || (keys.Events != "" && len(keys.Events) < shortestKey) {
		return nil, keys, errors.New(
			"POCHTA_ADMIN_KEY, and POCHTA_EVENTS_KEY when set, must be at least 32 characters")
	}
	return base, keys, nil
}

// testClock is a clock that stands still until POST /v1/test/clock moves it, when POCHTA_TEST_CLOCK is set: tests
// only.
func testClock() (*drip.ManualClock, error) {
	at := os.Getenv("POCHTA_TEST_CLOCK")
	if at == "" {
		return nil, nil
	}
	started, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return nil, fmt.Errorf("POCHTA_TEST_CLOCK: %w", err)
	}
	return drip.NewManualClock(started), nil
}

// attend serves until ctx ends, then lets requests in flight finish.
func attend(ctx context.Context, handler http.Handler, listener net.Listener) error {
	httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: readTimeout, ReadTimeout: readTimeout}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	return httpServer.Shutdown(stopping)
}

// listen takes the one socket systemd passed this process, when it was started by socket activation. Otherwise it
// listens on the TCP address given.
func listen(ctx context.Context, address string) (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
		if err != nil {
			return nil, fmt.Errorf("listen on %q: %w", address, err)
		}
		return listener, nil
	}
	if given := os.Getenv("LISTEN_FDS"); given != "1" {
		return nil, fmt.Errorf("systemd passed %q sockets, and pochta takes one", given)
	}
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		if err := os.Unsetenv(name); err != nil {
			return nil, err
		}
	}
	file := os.NewFile(systemdSocket, "systemd socket")
	defer file.Close()
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("take the socket systemd passed: %w", err)
	}
	return listener, nil
}

// remote is the command line's way to a server.
type remote struct {
	base *url.URL
	key  string
	http *http.Client
}

func newRemote() (*remote, error) {
	base, err := url.Parse(os.Getenv("POCHTA_URL"))
	if err != nil || base.Host == "" {
		return nil, errors.New("POCHTA_URL must be the server's origin, such as https://links.example.com")
	}
	key := os.Getenv("POCHTA_KEY")
	if key == "" {
		return nil, errors.New("POCHTA_KEY must be the admin key")
	}
	return &remote{base: base, key: key, http: &http.Client{Timeout: cliTimeout}}, nil
}

// reads are the commands that list, with the flags each takes as its query.
var reads = map[string]string{
	"status": "/v1/status", "scheduled": "/v1/scheduled", "sends": "/v1/sends", "suppressions": "/v1/suppressions",
}

func (r *remote) command(ctx context.Context, command string, given *flags, output io.Writer) error {
	query := url.Values{}
	if given.limit > 0 {
		query.Set("limit", strconv.Itoa(given.limit))
	}
	if given.recipient != "" {
		query.Set("recipient", given.recipient)
	}
	if given.address != "" {
		query.Set("address", given.address)
	}
	if path, found := reads[command]; found {
		return r.print(ctx, http.MethodGet, path, query, "", nil, output)
	}
	switch command {
	case "suppress":
		return r.suppress(ctx, given, output)
	case "unsuppress":
		if len(given.rest) != 1 {
			return errUsage
		}
		query = url.Values{"scope": {string(scopeOf(given.rest[0]))}, "value": {given.rest[0]}}
		return r.print(ctx, http.MethodDelete, "/v1/suppressions", query, "", nil, output)
	case "forget":
		return r.forget(ctx, given, output)
	case "import":
		if len(given.rest) != importArgs {
			return errUsage
		}
		body, err := os.ReadFile(given.rest[1])
		if err != nil {
			return err
		}
		return r.print(ctx, http.MethodPost, "/v1/import/"+url.PathEscape(given.rest[0]), nil, "application/jsonl",
			body, output)
	}
	return errUsage
}

func (r *remote) suppress(ctx context.Context, given *flags, output io.Writer) error {
	if len(given.rest) != 1 || given.reason == "" {
		return errUsage
	}
	input := openapi.SuppressionInput{Scope: scopeOf(given.rest[0]), Value: given.rest[0], Reason: given.reason}
	if given.note != "" {
		input.Note = &given.note
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return r.print(ctx, http.MethodPost, "/v1/suppressions", nil, "application/json", body, output)
}

func (r *remote) forget(ctx context.Context, given *flags, output io.Writer) error {
	if len(given.rest) != 1 {
		return errUsage
	}
	input := openapi.Forget{Id: given.rest[0]}
	if given.address != "" {
		input.Email = &given.address
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return r.print(ctx, http.MethodPost, "/v1/forget", nil, "application/json", body, output)
}

func scopeOf(value string) openapi.Scope {
	if strings.Contains(value, "@") {
		return openapi.ScopeAddress
	}
	return openapi.ScopeDomain
}

// print calls the server and prints its JSON answer, indented.
func (r *remote) print(ctx context.Context, method, path string, query url.Values, contentType string, body []byte,
	output io.Writer,
) error {
	address := r.base.JoinPath(path)
	address.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, method, address.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+r.key)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := r.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode >= http.StatusBadRequest {
		var problem openapi.Problem
		if json.Unmarshal(answer, &problem) == nil && problem.Message != "" {
			return fmt.Errorf("%s %s: %s", method, path, problem.Message)
		}
		return fmt.Errorf("%s %s: %s", method, path, response.Status)
	}
	if len(answer) == 0 {
		return nil
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, answer, "", "  "); err != nil {
		_, err := output.Write(answer)
		return err
	}
	_, err = fmt.Fprintln(output, indented.String())
	return err
}
