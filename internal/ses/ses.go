// Package ses sends email through Amazon SES v2, as raw MIME, and asks SES what it knows of an address.
package ses

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
)

// Client sends through one region, and a configuration set when the config names one.
type Client struct {
	api              *sesv2.Client
	configurationSet string
}

// New makes a client with the default AWS credentials: the environment's, then the shared files'.
func New(ctx context.Context, region, configurationSet, endpoint string) (*Client, error) {
	loaded, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, err
	}
	api := sesv2.NewFromConfig(loaded, func(options *sesv2.Options) {
		if endpoint != "" {
			options.BaseEndpoint = aws.String(endpoint)
		}
		// pochta decides itself when to try again: a retry inside the SDK could send twice.
		options.RetryMaxAttempts = 1
	})
	return &Client{api: api, configurationSet: configurationSet}, nil
}

// Email is one plain-text email.
type Email struct {
	From    *mail.Address
	ReplyTo string
	To      string
	Subject string
	Text    string
	// Unsubscribe is the one-click unsubscribe URL (RFC 8058).
	Unsubscribe string
	Date        time.Time
}

// ErrTemporary wraps an error after which the same email may be sent again later.
var ErrTemporary = errors.New("temporary")

// Send hands an email to SES and returns SES's ID of it.
func (c *Client) Send(ctx context.Context, email Email) (string, error) {
	raw, err := Compose(email)
	if err != nil {
		return "", err
	}
	input := &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(email.From.String()),
		Destination:      &types.Destination{ToAddresses: []string{email.To}},
		Content:          &types.EmailContent{Raw: &types.RawMessage{Data: raw}},
	}
	if c.configurationSet != "" {
		input.ConfigurationSetName = aws.String(c.configurationSet)
	}
	output, err := c.api.SendEmail(ctx, input)
	if err != nil {
		return "", classify(err)
	}
	return aws.ToString(output.MessageId), nil
}

// classify marks the errors after which trying later may work: throttling, a paused account, the network.
func classify(err error) error {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return fmt.Errorf("%w: %w", ErrTemporary, err)
	}
	switch api.ErrorCode() {
	case "TooManyRequestsException", "LimitExceededException", "SendingPausedException",
		"InternalServiceErrorException", "ServiceUnavailable", "Throttling", "ThrottlingException":
		return fmt.Errorf("%w: %w", ErrTemporary, err)
	}
	return err
}

// Suppressed reports the reason SES's account-level suppression list holds an address for, or "" when it does
// not hold it.
func (c *Client) Suppressed(ctx context.Context, address string) (string, error) {
	output, err := c.api.GetSuppressedDestination(ctx, &sesv2.GetSuppressedDestinationInput{
		EmailAddress: aws.String(address),
	})
	if _, missing := errors.AsType[*types.NotFoundException](err); missing {
		return "", nil
	}
	if err != nil {
		return "", classify(err)
	}
	if output.SuppressedDestination == nil {
		return "", nil
	}
	return strings.ToLower(string(output.SuppressedDestination.Reason)), nil
}

// Compose writes an email as MIME: plain text in UTF-8, quoted-printable, with RFC 8058 one-click unsubscribe
// headers.
func Compose(email Email) ([]byte, error) {
	to, err := mail.ParseAddress(email.To)
	if err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	var message bytes.Buffer
	header := func(name, value string) {
		message.WriteString(name + ": " + value + "\r\n")
	}
	header("From", email.From.String())
	if email.ReplyTo != "" {
		header("Reply-To", email.ReplyTo)
	}
	header("To", to.String())
	header("Subject", mime.QEncoding.Encode("utf-8", email.Subject))
	header("Date", email.Date.Format(time.RFC1123Z))
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=utf-8")
	header("Content-Transfer-Encoding", "quoted-printable")
	if email.Unsubscribe != "" {
		header("List-Unsubscribe", "<"+email.Unsubscribe+">")
		header("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	}
	message.WriteString("\r\n")
	body := quotedprintable.NewWriter(&message)
	if _, err := body.Write([]byte(strings.ReplaceAll(email.Text, "\n", "\r\n"))); err != nil {
		return nil, err
	}
	if err := body.Close(); err != nil {
		return nil, err
	}
	return message.Bytes(), nil
}
