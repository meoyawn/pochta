package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/meoyawn/pochta/internal/openapi"
	"github.com/meoyawn/pochta/internal/store"
)

const (
	idLength      = 200
	nameLength    = 100
	addressLength = 254
	noteLength    = 2000
	dataLength    = 16 << 10
	lineLength    = 1 << 20
	lineStart     = 64 << 10
	textLength    = 1000
	aheadAllowed  = time.Hour
)

var (
	typePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	reasonPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)
	domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)
	pathPattern   = regexp.MustCompile(`^/[A-Za-z0-9._~%!$&'()*+,;=:@/-]{1,500}$`)
)

func printable(text string, most int) bool {
	if len(text) > most {
		return false
	}
	for _, r := range text {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// address reads a bare email address, in lower case.
func address(given string) (string, error) {
	given = strings.TrimSpace(given)
	parsed, err := mail.ParseAddress(given)
	if err != nil || parsed.Name != "" || len(parsed.Address) > addressLength {
		return "", fmt.Errorf("%q is not an email address", given)
	}
	email := strings.ToLower(parsed.Address)
	if !domainPattern.MatchString(store.Domain(email)) {
		return "", fmt.Errorf("%q is not an email address", given)
	}
	return email, nil
}

func checkEvent(given openapi.Event, now time.Time) (store.Event, error) {
	event := store.Event{ID: given.Id, Type: given.Type, PersonID: given.Person.Id, ReceivedAt: now, HappenedAt: now}
	if given.Id == "" || !printable(given.Id, idLength) {
		return event, errors.New("id must be 1 to 200 printable characters")
	}
	if !typePattern.MatchString(given.Type) {
		return event, fmt.Errorf("type must match %s", typePattern)
	}
	if err := checkPerson(given.Person, &event); err != nil {
		return event, err
	}
	if given.Time != nil {
		at, err := time.Parse(time.RFC3339Nano, *given.Time)
		if err != nil {
			return event, errors.New("time must be RFC 3339")
		}
		if at.After(now.Add(aheadAllowed)) {
			return event, errors.New("time is more than an hour ahead")
		}
		event.HappenedAt = at.UTC()
	}
	event.Data = "{}"
	if given.Data != nil {
		raw, err := json.Marshal(*given.Data)
		if err != nil || len(raw) > dataLength {
			return event, errors.New("data must be an object of at most 16 KiB")
		}
		event.Data = string(raw)
	}
	return event, nil
}

func checkPerson(person openapi.Person, event *store.Event) error {
	if person.Id == "" || !printable(person.Id, idLength) {
		return errors.New("person.id must be 1 to 200 printable characters")
	}
	email, err := address(person.Email)
	if err != nil {
		return fmt.Errorf("person.email: %w", err)
	}
	event.Email = email
	if person.FirstName != nil {
		event.FirstName = strings.TrimSpace(*person.FirstName)
		if !printable(event.FirstName, nameLength) {
			return errors.New("person.first_name must be at most 100 printable characters")
		}
	}
	return nil
}

// checkForget reads the address of whom to forget, which may be empty.
func checkForget(given openapi.Forget) (string, error) {
	if given.Id == "" || !printable(given.Id, idLength) {
		return "", errors.New("id must be 1 to 200 printable characters")
	}
	if given.Email == nil {
		return "", nil
	}
	return address(*given.Email)
}

func checkSuppression(scope, value, reason, note string, at time.Time) (store.Suppression, error) {
	suppression := store.Suppression{Scope: scope, Reason: reason, Note: note, At: at}
	switch scope {
	case "address":
		email, err := address(value)
		if err != nil {
			return suppression, err
		}
		suppression.Value = email
	case "domain":
		domain := strings.ToLower(strings.TrimSpace(value))
		if !domainPattern.MatchString(domain) || len(domain) > addressLength {
			return suppression, fmt.Errorf("%q is not a domain", value)
		}
		suppression.Value = domain
	default:
		return suppression, errors.New(`scope must be "address" or "domain"`)
	}
	if !reasonPattern.MatchString(reason) {
		return suppression, fmt.Errorf("reason must match %s", reasonPattern)
	}
	if !printable(note, noteLength) {
		return suppression, errors.New("note must be at most 2000 printable characters")
	}
	return suppression, nil
}

type imported struct {
	read         int
	contacts     []store.Contact
	sends        []store.ImportedSend
	suppressions []store.Suppression
	links        []store.Link
}

// readImport reads and checks every line before any is kept.
func readImport(kind string, body io.Reader) (imported, error) {
	var result imported
	lines := bufio.NewScanner(body)
	lines.Buffer(make([]byte, 0, lineStart), lineLength)
	for number := 1; lines.Scan(); number++ {
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 {
			continue
		}
		result.read++
		if err := result.add(kind, line); err != nil {
			return result, fmt.Errorf("line %d: %w", number, err)
		}
	}
	if err := lines.Err(); err != nil {
		return result, err
	}
	return result, nil
}

func optional(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func (i *imported) add(kind string, line []byte) error {
	switch kind {
	case "contacts":
		return i.addContact(line)
	case "sends":
		return i.addSend(line)
	case "suppressions":
		return i.addSuppression(line)
	case "links":
		return i.addLink(line)
	}
	return fmt.Errorf("kind %q is not contacts, sends, suppressions or links", kind)
}

func (i *imported) addContact(line []byte) error {
	var contact openapi.ImportedContact
	if err := json.Unmarshal(line, &contact); err != nil {
		return err
	}
	email, err := address(contact.Email)
	if err != nil {
		return err
	}
	i.contacts = append(i.contacts, store.Contact{
		Email: email, Name: optional(contact.Name), FirstName: optional(contact.FirstName),
		Source: optional(contact.Source),
	})
	return nil
}

func (i *imported) addSuppression(line []byte) error {
	var suppression openapi.ImportedSuppression
	if err := json.Unmarshal(line, &suppression); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, suppression.At)
	if err != nil {
		return errors.New("at must be RFC 3339")
	}
	checked, err := checkSuppression(string(suppression.Scope), suppression.Address, suppression.Reason,
		optional(suppression.Note), at.UTC())
	if err != nil {
		return err
	}
	i.suppressions = append(i.suppressions, checked)
	return nil
}

func (i *imported) addLink(line []byte) error {
	var link openapi.ImportedLink
	if err := json.Unmarshal(line, &link); err != nil {
		return err
	}
	email, err := address(link.Email)
	if err != nil {
		return err
	}
	if !pathPattern.MatchString(link.Path) || strings.HasPrefix(link.Path, store.OwnPrefix) ||
		strings.HasPrefix(link.Path, "/v1/") || link.Path == "/healthz" {
		return fmt.Errorf("path %q must start with / and not be one of pochta's own", link.Path)
	}
	i.links = append(i.links, store.Link{Path: link.Path, Email: email})
	return nil
}

func (i *imported) addSend(line []byte) error {
	var send openapi.ImportedSend
	if err := json.Unmarshal(line, &send); err != nil {
		return err
	}
	recipient, err := address(send.Recipient)
	if err != nil {
		return err
	}
	sender, err := mail.ParseAddress(send.Sender)
	if err != nil {
		return fmt.Errorf("sender %q: %w", send.Sender, err)
	}
	at, err := time.Parse(time.RFC3339Nano, send.SentAt)
	if err != nil {
		return errors.New("sent_at must be RFC 3339")
	}
	if !printable(send.Subject, textLength) {
		return errors.New("subject must be at most 1000 printable characters")
	}
	outcome := optional(send.Outcome)
	if outcome == "" {
		outcome = "sent"
	}
	i.sends = append(i.sends, store.ImportedSend{
		Recipient: recipient, Sender: strings.ToLower(sender.Address), Subject: send.Subject,
		MessageID: optional(send.MessageId), Label: optional(send.Label), Outcome: outcome, SentAt: at.UTC(),
	})
	return nil
}
