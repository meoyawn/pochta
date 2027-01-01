# pochta

Drip email for one product, sent through Amazon SES.

One static Go binary, one SQLite database. Your backend tells pochta what people did; pochta sends the
emails your config says to send, once each, with one-click unsubscribe, and stops when they
unsubscribe, bounce, complain, or do what the sequence waits for.

## vs. Customer.io and Loops

| | Customer.io, Loops | **pochta** |
| --- | --- | --- |
| **Runs** | Their cloud | 1 static binary on your server |
| **Sends through** | Their mail servers | Your own Amazon SES account and domain |
| **Price** | Per contact, per month | SES's, about $0.10 per 1,000 emails |
| **Sequences** | Built in a web editor | A JSON file, and plain-text templates or a program of yours, in git |
| **Tracking** | Opens, clicks, pixels | None; [what people did next](#measure-what-an-email-did), if you run a duckfunnel |
| **Your data** | Theirs to hold | One SQLite file |

pochta has no contact lists, campaign builder, segments, HTML editor, or open and click tracking. An
email is plain text, as a person would write it, or [what your own program writes](#emails-a-program-writes),
with HTML beside the text.

## How it works

![Someone signs up and your backend tells pochta. pochta waits until the email is due. Your program writes it, in HTML and text, with their name. Amazon SES sends it once and whole, or it waits.](docs/how-it-works.svg)

1. Your backend sends events: `signup.completed` when someone signs up, `subscription.started` when they
   pay. Each event names its person (your ID of them, their email, a first name) and has an ID of its
   own: sending it again changes nothing, so retry freely.
2. A sequence starts on its trigger event and schedules its first step after its delay. Each step after
   that waits its own delay after the step before.
3. A loop in the process sends each step when it is due, unless the person:
   - got an event the sequence exits on (and one before the trigger keeps them out entirely);
   - unsubscribed, or is suppressed by address or by domain;
   - is on SES's account-level suppression list (a bounce or a complaint), asked before every send;
   - would be over the sending domain's daily cap: the step then waits for the next UTC day.
4. A person is in a sequence once, ever, and each step goes out at most once. A step that was sending
   when the process stopped is never sent again.

Every email carries `List-Unsubscribe` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click`
(RFC 8058): Gmail, Apple Mail and Yahoo show their own unsubscribe button, and its one-click POST
unsubscribes. The body is your template, or your program's, and nothing else, so an email reads like one a person typed.
A template that wants a visible link prints `{{.UnsubscribeURL}}`; the link opens a page that asks,
and its button unsubscribes.

## Run it

```bash
go install github.com/meoyawn/pochta/cmd/pochta@latest
export POCHTA_ADMIN_KEY="$(pochta key)" POCHTA_EVENTS_KEY="$(pochta key)"
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
pochta serve --data /var/lib/pochta --config pochta.json --base https://links.example.com
```

`--base` is the public origin its links use. Put it behind a reverse proxy that terminates TLS. Under
systemd it takes a socket-activated socket in place of `--listen`.

### Config

```json
{
  "product": "Product",
  "senders": {
    "ada": { "from": "Ada from Product <hello@product.example>", "reply_to": "hello@product.example" }
  },
  "daily_caps": { "product.example": 25 },
  "sequences": [
    {
      "name": "welcome",
      "trigger": "signup.completed",
      "exit": ["subscription.started"],
      "steps": [
        { "name": "hello", "delay": "1h", "sender": "ada", "subject": "Your Product account", "text_file": "welcome.txt" }
      ]
    }
  ],
  "ses": { "region": "eu-central-1" }
}
```

- `product` names the product on the unsubscribe pages.
- `page_file` is optional: a file beside the config that replaces those pages with your own, an
  [html/template](https://pkg.go.dev/html/template). It is all three: `.Ask` is true when it asks
  (put `<form method="post">` and a button there), `.Done` once they unsubscribed, and neither for a
  link pochta doesn't know. It may print `.Email`, and pochta's own words, `.Title` and `.Text`.
- A step's body is `text`, or `text_file` beside the config: a Go
  [text/template](https://pkg.go.dev/text/template) that may print `.FirstName`, `.Email`, `.Data`
  (the trigger event's data) and `.UnsubscribeURL`. pochta adds no footer: the body is exactly what
  the template prints.
- `command` is a program that writes the whole email, in place of a subject and a text: see
  [below](#emails-a-program-writes).
- `delay` and a sequence's `expire` are Go durations (`1h`, `48h`). A step more than `expire` past its
  time (48h by default) is skipped, not sent late.
- `ses.configuration_set` is optional: name one to have SES publish the emails' events somewhere.

See [examples](examples/).

### Emails a program writes

For HTML, a step names a program of yours in place of `subject` and `text`:

```json
{ "name": "hello", "delay": "1h", "sender": "ada", "command": ["./emails", "hello"], "timeout": "5s" }
```

pochta runs it for each email, with one person on its stdin:

```json
{
  "first_name": "Sam",
  "email": "sam@example.com",
  "unsubscribe_url": "https://links.example.com/u/…",
  "data": { "plan": "yearly" }
}
```

`first_name` is empty when you sent none, and `data` is the trigger event's, `{}` without any. The program answers on
its stdout with one JSON object, and exits with 0:

```json
{ "subject": "Welcome, Sam", "text": "Hi Sam, …", "html": "<!doctype html>…" }
```

Both go out as one email. Leave `html` out for one of text alone. It can be written in anything: a script, a Go binary,
or [React Email](https://react.email) compiled to one executable by [Bun](https://bun.com/blog/bun-v1.5),
which needs no JavaScript runtime on the server and starts at once:

![Time to write one React Email: 16 ms compiled with bun compile, 224 ms with bun run.](docs/compiled.svg)

<sub>Median of 22 runs on an Apple silicon Mac, start to finish.</sub>

- The config alone says what runs: `command` is the program and its arguments, run with no shell, and nothing in an
  event changes them. One with a slash in its name is beside the config; one without is found on `PATH`. If it isn't
  there, pochta doesn't start.
- It runs in the config's folder, as pochta's user. Its environment is `PATH` alone: pochta's keys are not passed on.
- It has 10 seconds, or `timeout`.
- **An email goes out whole or not at all.** Nothing is sent, and nothing is recorded as sent, when the program fails,
  takes too long, or answers with anything else: a part missing or empty, a field pochta doesn't know, a subject of
  two lines, half an object, something after it, over 1 MiB.
- It is then asked again after 1 minute, 2, 4, and so on up to an hour, for as long as `expire` lets the step be late.
  Mend the program within that time and nobody misses the email. The log has each reason, with what the program wrote
  on its stderr.

So have it fail when something it needs is missing: that is how it says "don't send this".

### Measure what an email did

pochta doesn't track opens or clicks. It can tell a [duckfunnel](https://github.com/meoyawn/duckfunnel) who got
what, which then shows what those people did next:

```json
"duckfunnel": { "url": "https://analytics.example.com" }
```

`POCHTA_DUCKFUNNEL_KEY`, in the environment, is a duckfunnel server client's `ID:SECRET`. duckfunnel then gets:

| Event | When | Properties |
| --- | --- | --- |
| `sequence_started` | the trigger is taken, whatever is sent later | `sequence` |
| `email_sent` | SES takes a step's email | `sequence`, `step` |

Each event's `account` is the person's ID, so send both the same ID. An event waits in SQLite until duckfunnel
takes it, and no email waits for that.

To judge a change to a sequence, count from `sequence_started`, not from `email_sent`: an email sent after 15
minutes has had longer to work than one sent after an hour. duckfunnel's `compare` tool does it, for the days
before the change and the days after.

### AWS

pochta needs a verified SES identity for each sender's domain, an account out of the SES sandbox, and
credentials (the AWS SDK's default chain: environment, shared files) allowed to:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["ses:SendEmail", "ses:SendRawEmail", "ses:GetSuppressedDestination"],
      "Resource": "*"
    }
  ]
}
```

Turn on the account-level suppression list for bounces and complaints (`aws sesv2
put-account-suppression-attributes --suppressed-reasons BOUNCE COMPLAINT`): it is how pochta learns of
them.

### Another product

One installation is one product. Run a second pochta, with its own data folder, config and keys.

## Send events

From Go:

```go
import pochta "github.com/meoyawn/pochta/sdk/go"

server, _ := url.Parse("https://links.example.com")
client := pochta.New(server, os.Getenv("POCHTA_EVENTS_KEY"))
_, err := client.Send(ctx, pochta.Event{
	ID: "signup:" + user.ID, Type: "signup.completed",
	Person: pochta.Person{ID: user.ID, Email: user.Email, FirstName: user.FirstName},
})
```

When someone deletes their account, erase them. Nothing goes to them again, and an event of theirs still
on its way changes nothing:

```go
err = client.Forget(ctx, pochta.Person{ID: user.ID, Email: user.Email})
```

With the admin key, `NewAdmin` reads and manages the rest:

```go
admin := pochta.NewAdmin(server, os.Getenv("POCHTA_ADMIN_KEY"))
sends, err := admin.Sends(ctx, "sam@example.com", 0)
err = admin.Suppress(ctx, pochta.Suppression{Scope: pochta.ScopeAddress, Value: "sam@example.com", Reason: "asked"})
```

From anything else, `POST /v1/events` with `Authorization: Bearer $POCHTA_EVENTS_KEY`:

```json
{
  "id": "signup:usr_123",
  "type": "signup.completed",
  "time": "2031-03-03T09:00:00Z",
  "person": { "id": "usr_123", "email": "sam@example.com", "first_name": "Sam" }
}
```

[api/openapi.yaml](api/openapi.yaml) is the whole API.

## Command line

With `POCHTA_URL` and `POCHTA_KEY` (the admin key):

```bash
pochta status                                   # counts, and today's sends against each cap
pochta scheduled                                # what goes out next
pochta sends --recipient sam@example.com        # what went to whom
pochta suppressions --address sam@example.com   # what blocks an address
pochta suppress sam@example.com --reason reply-no
pochta suppress dead-domain.example --reason dns
pochta unsuppress sam@example.com
pochta forget usr_123 --address sam@example.com # erase someone who deleted their account
```

## Moving from another tool

`pochta import KIND FILE.jsonl` takes JSON Lines, one record a line. Every line is checked before any is
kept, and a record pochta holds already is left as it is, so importing twice changes nothing.

| Kind | Fields |
| --- | --- |
| `contacts` | `email`, `name`, `first_name`, `source` |
| `sends` | `recipient`, `sender`, `subject`, `sent_at`, `message_id`, `label`, `outcome` |
| `suppressions` | `address` (or a domain), `scope` (`address` or `domain`), `reason`, `at`, `note` |
| `links` | `path`, `email` |

Imported sends are history: they never count toward a cap or a step. An imported link is the whole path
an old unsubscribe link arrives on, such as `/unsubscribe/abc123`: point the old link's host at pochta,
and the old links ask and unsubscribe like pochta's own.

## Develop

[Moon](https://moonrepo.dev) runs the tasks, and [mise](https://mise.jdx.dev) provisions the tools:

```bash
moon run :check   # lint, generated types, end-to-end tests
```

## License

MIT
