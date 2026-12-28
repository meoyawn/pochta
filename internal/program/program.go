// Package program has a program of the product's write a step's email: it reads one person as JSON on its stdin and
// answers with the whole email as JSON on its stdout.
package program

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultTimeout is how long a program may take when its step does not say.
	DefaultTimeout = 10 * time.Second
	// longestAnswer is more than any mail app shows whole.
	longestAnswer = 1 << 20
	// longestComplaint is how much of its stderr is kept.
	longestComplaint = 500
	// hangUp is how long what a stopped program left running may hold its output open.
	hangUp = time.Second
)

// ErrFailed wraps every way a program can fail to write an email. Nothing went out, so it may be asked again.
var ErrFailed = errors.New("the program wrote no email")

// Program is what the config says to run: nothing in an event chooses it or its arguments.
type Program struct {
	// Path is its file, and Args what follows it.
	Path string
	Args []string
	// Folder is where it runs: the config's.
	Folder  string
	Timeout time.Duration
}

// Person is what a program is told.
type Person struct {
	FirstName      string `json:"first_name"`
	Email          string `json:"email"`
	UnsubscribeURL string `json:"unsubscribe_url"`
	// Data is the trigger event's data.
	Data jsontext.Value `json:"data"`
}

// Email is a program's answer, whole.
type Email struct {
	Subject string
	Text    string
	// HTML is empty when the program writes plain text alone.
	HTML string
}

// Write runs the program for one person.
func (p *Program) Write(ctx context.Context, person Person) (Email, error) {
	input, err := json.Marshal(person)
	if err != nil {
		return Email{}, err
	}
	limited, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	command := exec.CommandContext(limited, p.Path, p.Args...) //nolint:gosec // The config names it.
	command.Dir = p.Folder
	// pochta's keys are in its environment, and are none of the program's business.
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	command.WaitDelay = hangUp
	command.Stdin = bytes.NewReader(input)
	answer, complaint := &kept{most: longestAnswer}, &kept{most: longestComplaint}
	command.Stdout, command.Stderr = answer, complaint
	err = command.Run()
	switch {
	case errors.Is(limited.Err(), context.DeadlineExceeded):
		err = fmt.Errorf("no answer in %s", p.Timeout)
	case err != nil && len(complaint.bytes) > 0:
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(complaint.bytes))
	case err == nil && answer.over:
		err = fmt.Errorf("its answer is over %d bytes", answer.most)
	}
	if err != nil {
		return Email{}, fmt.Errorf("%w: %w", ErrFailed, err)
	}
	email, err := read(answer.bytes)
	if err != nil {
		return Email{}, fmt.Errorf("%w: its answer: %w", ErrFailed, err)
	}
	return email, nil
}

// read takes an answer only when it is one whole email: one JSON object in valid UTF-8 with nothing else in it or
// after it, a subject of one line, and no part empty.
func read(answer []byte) (Email, error) {
	var given struct {
		Subject string  `json:"subject"`
		Text    string  `json:"text"`
		HTML    *string `json:"html"`
	}
	if err := json.Unmarshal(answer, &given, json.RejectUnknownMembers(true)); err != nil {
		return Email{}, err
	}
	email := Email{Subject: strings.TrimSpace(given.Subject), Text: lines(given.Text)}
	switch {
	case email.Subject == "" || strings.ContainsFunc(email.Subject, unicode.IsControl):
		return Email{}, errors.New("the subject must be one line, and not empty")
	case strings.TrimSpace(email.Text) == "":
		return Email{}, errors.New("the text is empty")
	case given.HTML == nil:
		return email, nil
	case strings.TrimSpace(*given.HTML) == "":
		return Email{}, errors.New("the html is empty: leave it out for an email of text alone")
	}
	email.HTML = lines(*given.HTML)
	return email, nil
}

// lines ends every line, the last too, with one "\n".
func lines(text string) string {
	return strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n") + "\n"
}

// kept is what a program wrote, up to most bytes, and whether it wrote more. A program is always read to its end.
type kept struct {
	bytes []byte
	most  int
	over  bool
}

func (k *kept) Write(written []byte) (int, error) {
	left := k.most - len(k.bytes)
	k.over = k.over || len(written) > left
	k.bytes = append(k.bytes, written[:min(left, len(written))]...)
	return len(written), nil
}
