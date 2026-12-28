// Package config reads what one installation sends: its senders, sequences, caps and SES settings.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	html "html/template"
	"io"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/meoyawn/pochta/internal/program"
)

// DefaultExpire is how late a step may still go out when a sequence does not say.
const DefaultExpire = 48 * time.Hour

var (
	namePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	eventPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// Config is the whole file.
type Config struct {
	// Product names the product on pochta's own pages, such as "You won't get emails from Product".
	Product string `json:"product"`
	// PageFile names a template of the pages unsubscribe links open, beside the config. Without it they are pochta's own.
	PageFile string `json:"page_file"`
	// Senders are who emails come from, by the name steps give.
	Senders map[string]*Sender `json:"senders"`
	// DailyCaps are the most emails a sending domain sends in a UTC day. A domain not named has no cap.
	DailyCaps map[string]int `json:"daily_caps"`
	// Sequences are what pochta sends.
	Sequences []*Sequence `json:"sequences"`
	SES       SES         `json:"ses"`
	// Duckfunnel is told who entered each sequence and which emails went to whom, when it is given.
	Duckfunnel *Duckfunnel `json:"duckfunnel"`

	Page *html.Template `json:"-"`
}

// Duckfunnel is the analytics server that keeps what pochta did. Its key is in the environment, not here.
type Duckfunnel struct {
	URL string `json:"url"`

	Origin *url.URL `json:"-"`
}

// Sender is one From address.
type Sender struct {
	// From is the address with its name, such as "Ada from Product <hello@product.example>".
	From    string `json:"from"`
	ReplyTo string `json:"reply_to"`

	Address *mail.Address `json:"-"`
	// Domain is the From address's domain, which daily caps count by.
	Domain string `json:"-"`
}

// Sequence is the steps one event starts.
type Sequence struct {
	Name string `json:"name"`
	// Trigger is the event type that starts it.
	Trigger string `json:"trigger"`
	// Exit are event types that end it: one sent before the trigger keeps a person out.
	Exit []string `json:"exit"`
	// Expire is how long past its time a step may still go out, as a Go duration. 48h when empty.
	Expire string  `json:"expire"`
	Steps  []*Step `json:"steps"`

	ExpireAfter time.Duration `json:"-"`
}

// Step is one email of a sequence.
type Step struct {
	Name string `json:"name"`
	// Delay is how long after the trigger (for the first step) or the step before it, as a Go duration.
	Delay   string `json:"delay"`
	Sender  string `json:"sender"`
	Subject string `json:"subject"`
	// Text is the plain-text body's template; TextFile names a file of it, beside the config.
	Text     string `json:"text"`
	TextFile string `json:"text_file"`
	// Command is a program and its arguments that write the whole email, in place of a subject and a text. One with
	// a slash in its name is beside the config; one without is found on PATH.
	Command []string `json:"command"`
	// Timeout is how long Command may take, as a Go duration. 10s when empty.
	Timeout string `json:"timeout"`

	After time.Duration      `json:"-"`
	From  *Sender            `json:"-"`
	Body  *template.Template `json:"-"`
	Title *template.Template `json:"-"`
	// Program is Command, or nil for a step of templates.
	Program *program.Program `json:"-"`
}

// SES is where and how emails go out.
type SES struct {
	Region string `json:"region"`
	// ConfigurationSet is an SES configuration set every email names, if any.
	ConfigurationSet string `json:"configuration_set"`
	// Endpoint replaces SES's own address: only tests set it.
	Endpoint string `json:"endpoint"`
}

// Load reads and checks the file at path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := config.check(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &config, nil
}

func (c *Config) check(folder string) error {
	if strings.TrimSpace(c.Product) == "" {
		return errors.New("product is empty")
	}
	if c.SES.Region == "" {
		return errors.New("ses needs a region")
	}
	if err := c.checkPage(folder); err != nil {
		return err
	}
	if err := c.checkSenders(); err != nil {
		return err
	}
	if err := c.checkCaps(); err != nil {
		return err
	}
	if err := c.checkDuckfunnel(); err != nil {
		return err
	}
	names := map[string]bool{}
	for _, sequence := range c.Sequences {
		if names[sequence.Name] {
			return fmt.Errorf("two sequences are named %q", sequence.Name)
		}
		names[sequence.Name] = true
		if err := c.checkSequence(folder, sequence); err != nil {
			return fmt.Errorf("sequence %q: %w", sequence.Name, err)
		}
	}
	return nil
}

// Page is what a page's template may print. It asks, says it is done, or, with neither, doesn't know the link.
type Page struct {
	Ask, Done bool
	// Email is whose link it is.
	Email string
	// Title and Text are what pochta's own page says.
	Title, Text string
}

func (c *Config) checkPage(folder string) error {
	if c.PageFile == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(folder, c.PageFile))
	if err != nil {
		return fmt.Errorf("page_file: %w", err)
	}
	if c.Page, err = html.New("page").Parse(string(raw)); err != nil {
		return fmt.Errorf("page_file: %w", err)
	}
	// A template that fails on one of its pages fails here, not when a person opens it.
	for _, page := range []Page{{Ask: true}, {Done: true}, {}} {
		if err := c.Page.Execute(io.Discard, page); err != nil {
			return fmt.Errorf("page_file: %w", err)
		}
	}
	return nil
}

func (c *Config) checkCaps() error {
	for domain, most := range c.DailyCaps {
		if most < 0 || domain != strings.ToLower(domain) {
			return fmt.Errorf("daily_caps: %q must be a lower-case domain with a cap of 0 or more", domain)
		}
	}
	return nil
}

func (c *Config) checkDuckfunnel() error {
	if c.Duckfunnel == nil {
		return nil
	}
	origin, err := url.Parse(c.Duckfunnel.URL)
	if err != nil || origin.Host == "" || (origin.Scheme != "https" && origin.Scheme != "http") {
		return fmt.Errorf("duckfunnel: url %q must be its origin, such as https://analytics.example.com",
			c.Duckfunnel.URL)
	}
	c.Duckfunnel.Origin = origin
	return nil
}

func (c *Config) checkSenders() error {
	for name, sender := range c.Senders {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("sender name %q must match %s", name, namePattern)
		}
		address, err := mail.ParseAddress(sender.From)
		if err != nil {
			return fmt.Errorf("sender %q: from: %w", name, err)
		}
		address.Address = strings.ToLower(address.Address)
		sender.Address = address
		_, sender.Domain, _ = strings.Cut(address.Address, "@")
		if sender.ReplyTo != "" {
			if _, err := mail.ParseAddress(sender.ReplyTo); err != nil {
				return fmt.Errorf("sender %q: reply_to: %w", name, err)
			}
		}
	}
	return nil
}

func (c *Config) checkSequence(folder string, sequence *Sequence) error {
	if !namePattern.MatchString(sequence.Name) {
		return fmt.Errorf("the name must match %s", namePattern)
	}
	if !eventPattern.MatchString(sequence.Trigger) {
		return fmt.Errorf("trigger %q must match %s", sequence.Trigger, eventPattern)
	}
	for _, exit := range sequence.Exit {
		if !eventPattern.MatchString(exit) || exit == sequence.Trigger {
			return fmt.Errorf("exit %q must match %s and differ from the trigger", exit, eventPattern)
		}
	}
	sequence.ExpireAfter = DefaultExpire
	if sequence.Expire != "" {
		expire, err := time.ParseDuration(sequence.Expire)
		if err != nil || expire <= 0 {
			return fmt.Errorf("expire %q is not a positive duration", sequence.Expire)
		}
		sequence.ExpireAfter = expire
	}
	return c.checkSteps(folder, sequence)
}

func (c *Config) checkSteps(folder string, sequence *Sequence) error {
	if len(sequence.Steps) == 0 {
		return errors.New("it has no steps")
	}
	steps := map[string]bool{}
	for _, step := range sequence.Steps {
		if !namePattern.MatchString(step.Name) || steps[step.Name] {
			return fmt.Errorf("step name %q must be unique and match %s", step.Name, namePattern)
		}
		steps[step.Name] = true
		if err := c.checkStep(folder, step); err != nil {
			return fmt.Errorf("step %q: %w", step.Name, err)
		}
	}
	return nil
}

func (c *Config) checkStep(folder string, step *Step) error {
	after, err := time.ParseDuration(step.Delay)
	if err != nil || after < 0 {
		return fmt.Errorf("delay %q is not a duration of 0 or more", step.Delay)
	}
	step.After = after
	step.From = c.Senders[step.Sender]
	if step.From == nil {
		return fmt.Errorf("no sender is named %q", step.Sender)
	}
	if len(step.Command) > 0 {
		return step.checkCommand(folder)
	}
	if step.Timeout != "" {
		return errors.New("timeout is for a command")
	}
	return step.checkTemplates(folder)
}

func (s *Step) checkCommand(folder string) error {
	if s.Subject != "" || s.Text != "" || s.TextFile != "" {
		return errors.New("a command writes the subject and the text: give it, or them")
	}
	run := &program.Program{Args: s.Command[1:], Timeout: program.DefaultTimeout}
	var err error
	if run.Folder, err = filepath.Abs(folder); err != nil {
		return err
	}
	name := s.Command[0]
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		name = filepath.Join(run.Folder, name)
	}
	// A program that isn't there fails here, not when a person is due.
	if run.Path, err = exec.LookPath(name); err != nil {
		return fmt.Errorf("command: %w", err)
	}
	if s.Timeout != "" {
		if run.Timeout, err = time.ParseDuration(s.Timeout); err != nil || run.Timeout <= 0 {
			return fmt.Errorf("timeout %q is not a positive duration", s.Timeout)
		}
	}
	s.Program = run
	return nil
}

func (s *Step) checkTemplates(folder string) (err error) {
	if strings.TrimSpace(s.Subject) == "" {
		return errors.New("the subject is empty")
	}
	if s.Title, err = parse("subject", s.Subject); err != nil {
		return err
	}
	text := s.Text
	if s.TextFile != "" {
		if text != "" {
			return errors.New("give text or text_file, not both")
		}
		raw, err := os.ReadFile(filepath.Join(folder, s.TextFile))
		if err != nil {
			return err
		}
		text = string(raw)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("the text is empty")
	}
	s.Body, err = parse("text", text)
	return err
}

func parse(name, text string) (*template.Template, error) {
	parsed, err := template.New(name).Option("missingkey=zero").Parse(text)
	if err != nil {
		return nil, err
	}
	// A template that fails on what an event may leave out fails here, not when a person is due.
	if err := parsed.Execute(&bytes.Buffer{}, Fields{}); err != nil {
		return nil, err
	}
	return parsed, nil
}

// Fields are what a template may print.
type Fields struct {
	FirstName      string
	Email          string
	UnsubscribeURL string
	// Data is the trigger event's data.
	Data map[string]any
}

// Sequence finds a sequence by its name.
func (c *Config) Sequence(name string) *Sequence {
	for _, sequence := range c.Sequences {
		if sequence.Name == name {
			return sequence
		}
	}
	return nil
}

// Step finds a step by its name, and the one after it.
func (s *Sequence) Step(name string) (step, next *Step) {
	for index, candidate := range s.Steps {
		if candidate.Name != name {
			continue
		}
		if index+1 < len(s.Steps) {
			next = s.Steps[index+1]
		}
		return candidate, next
	}
	return nil, nil
}

// Exits reports whether an event type ends the sequence.
func (s *Sequence) Exits(eventType string) bool {
	return slices.Contains(s.Exit, eventType)
}

// Render writes a step's subject and body. The body is the template's alone: every email unsubscribes in one click
// through its List-Unsubscribe header, and a template prints .UnsubscribeURL only where it wants the link seen.
func (c *Config) Render(step *Step, fields Fields) (subject, body string, err error) {
	var title, text bytes.Buffer
	if err := step.Title.Execute(&title, fields); err != nil {
		return "", "", err
	}
	if err := step.Body.Execute(&text, fields); err != nil {
		return "", "", err
	}
	subject = strings.Join(strings.Fields(title.String()), " ")
	body = strings.TrimRight(text.String(), "\n") + "\n"
	return subject, body, nil
}
