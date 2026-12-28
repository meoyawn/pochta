# pochta

- `api/openapi.yaml` (OpenAPI 3.2) is the contract. Change it first, then `moon run :codegen`: oasmith
  writes the server's and the Go SDK's wire types from it. Both are committed; never edit them by hand.
- Keep it small: one Go binary, one SQLite file, Amazon SES through its API. No queue, no webhooks,
  no other AWS service, no dashboard. A loop in the process sends what is due.
- The one exception to "no webhooks" is a duckfunnel, when the config names one (`internal/report`): it hears of
  every `sequence_started` and `email_sent`. SQLite keeps each until duckfunnel takes it, and no email
  ever waits for that. They name the person by ID and carry no URL, so they never change how someone came.
- One installation is one product. Everything about the product (senders, sequences, caps, pages'
  wording) comes from the config; nothing in the code names one.
- HTML comes from a program of the product's (`internal/program`), never from a template here: pochta runs what the
  config names, tells it one person as JSON, and takes back one whole email or nothing. No event may choose the
  program or its arguments, and it is never given pochta's keys.
- An email goes out at most once: a step is marked sending before SES is called, and a step that was
  sending when the process stopped is never sent again. Only one whose program was still writing goes back in line.
- Bounces and complaints come from SES's account-level suppression list, read before every send.
- Storage is SQLite alone, and the binary builds with `CGO_ENABLED=0`.
- Tests are end to end, in `e2e`, against the real binary and a fake SES. Never write unit tests.
  Time is a test's: `POCHTA_TEST_CLOCK` starts a clock that only `POST /v1/test/clock` moves, which
  also sends what is then due before it answers. No test waits on real time.
- Never commit real data, credentials, or the names of people or of whoever runs an installation.
