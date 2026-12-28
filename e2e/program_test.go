package e2e_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// wholeEmail is what a program that works answers.
const wholeEmail = `{"subject":"Hello, Zoë","text":"Hi.\nBye.","html":"<p>Zoë & co = “quoted”</p>\n<p>.</p>"}`

// written is a welcome that the shell script write.sh, beside the config, writes.
func written() sequence {
	return sequence{
		Name: "welcome", Trigger: "signup.completed",
		Steps: []step{{Name: "hello", Delay: "1h", Sender: "ada", Command: []string{"sh", "write.sh", "hello"}}},
	}
}

// program is what write.sh does from now on.
func (s *server) program(script string) {
	s.t.Helper()
	if err := os.WriteFile(s.beside("write.sh"), []byte(script), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// answers is a script that takes its input and prints an answer.
func answers(answer string) string {
	return "cat >/dev/null\ncat <<'END'\n" + answer + "\nEND\n"
}

func (s *server) beside(name string) string { return filepath.Join(filepath.Dir(s.config), name) }

func (s *server) fileBeside(name string) string {
	s.t.Helper()
	raw, err := os.ReadFile(s.beside(name))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(raw)
}

func TestAProgramWritesAnEmailInHTMLAndText(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, written())
	s.program("cat >person.json\nenv >env\necho \"$@\" >args\n" + answers(wholeEmail))
	event := signup("usr_1", "zoe@example.test", `Zoë "Z" <b>`, 0)
	event.Data = map[string]any{"plan": "a & b", "command": []string{"rm"}, "price": 29.99}
	s.send(event)
	s.at(time.Hour)
	sent := s.ses.sent()
	expect(t, "emails", len(sent), 1)
	expect(t, "Subject", sent[0].Header.Get("Subject"), "=?utf-8?q?Hello,_Zo=C3=AB?=")
	expect(t, "text", sent[0].Body, "Hi.\nBye.\n")
	expect(t, "html", sent[0].HTML, "<p>Zoë & co = “quoted”</p>\n<p>.</p>\n")
	link := strings.Trim(sent[0].Header.Get("List-Unsubscribe"), "<>")
	expect(t, "List-Unsubscribe-Post", sent[0].Header.Get("List-Unsubscribe-Post"), "List-Unsubscribe=One-Click")

	var person struct {
		FirstName      string `json:"first_name"`
		Email          string `json:"email"`
		UnsubscribeURL string `json:"unsubscribe_url"`
		Data           struct {
			Plan  string
			Price json.Number
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(s.fileBeside("person.json")), &person); err != nil {
		t.Fatal(err)
	}
	expect(t, "first_name", person.FirstName, `Zoë "Z" <b>`)
	expect(t, "email", person.Email, "zoe@example.test")
	expect(t, "unsubscribe_url", person.UnsubscribeURL, link)
	expect(t, "data.plan", person.Data.Plan, "a & b")
	expect(t, "data.price", person.Data.Price, "29.99")
	// The config alone says what runs, and the program is told none of pochta's keys.
	expect(t, "arguments", s.fileBeside("args"), "hello\n")
	for _, secret := range []string{adminKey, eventsKey, duckfunnelSecret, "AWS_"} {
		if strings.Contains(s.fileBeside("env"), secret) {
			t.Errorf("the program was given %s", secret)
		}
	}

	// One that writes no HTML sends plain text, as a template does. An event with no data is an empty object.
	s.program("cat >person.json\n" + answers(`{"subject":"Hello","text":"Hi."}`))
	s.send(signup("usr_2", "lee@example.test", "", time.Hour))
	s.at(2 * time.Hour)
	sent = s.ses.sent()
	expect(t, "emails by then", len(sent), 2)
	expect(t, "Content-Type", sent[1].Header.Get("Content-Type"), "text/plain; charset=utf-8")
	expect(t, "body", sent[1].Body, "Hi.\n")
	if person := s.fileBeside("person.json"); !strings.Contains(person, `"data":{}`) {
		t.Errorf("a person with no data is %s", person)
	}
}

func TestAnEmailItsProgramDidNotWriteWaitsAndGoesOutOnce(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"it fails after a whole answer": answers(wholeEmail) + "exit 3",
		"it says nothing":               "cat >/dev/null",
		"it is killed":                  answers(wholeEmail) + "kill -9 $$",
		"it never ends":                 answers(wholeEmail) + "exec sleep 600",
		"half an answer":                answers(wholeEmail[:len(wholeEmail)-20]),
		"not JSON":                      answers("Hi."),
		"two answers":                   answers(wholeEmail + wholeEmail),
		"no text":                       answers(`{"subject":"Hello","html":"<p>Hi.</p>"}`),
		"no subject":                    answers(`{"subject":" ","text":"Hi.","html":"<p>Hi.</p>"}`),
		"a subject of two lines":        answers(`{"subject":"Hello\nBcc: all@example.test","text":"Hi."}`),
		"empty HTML":                    answers(`{"subject":"Hello","text":"Hi.","html":""}`),
		"something else in it":          answers(`{"subject":"Hello","text":"Hi.","error":"no price"}`),
		"far too much":                  "yes | head -c 3000000",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sequence := written()
			if name == "it never ends" {
				sequence.Steps[0].Timeout = "200ms"
			}
			s := newServer(t, 25, sequence)
			s.program(script)
			s.send(signup("usr_1", "sam@example.test", "Sam", 0))
			s.at(time.Hour)
			expect(t, "emails", len(s.ses.sent()), 0)
			expect(t, "sends on record", len(read[[]any](s, "/v1/sends")), 0)
			expect(t, "scheduled", read[status](s, "/v1/status").Scheduled, 1)
			// Mended, it is asked again a minute later.
			s.program(answers(wholeEmail))
			s.at(time.Hour + time.Minute)
			expect(t, "emails once mended", len(s.ses.sent()), 1)
			s.at(24 * time.Hour)
			expect(t, "emails a day later", len(s.ses.sent()), 1)
		})
	}
}

func TestAnEmailItsProgramNeverWritesIsGivenUpWhenItIsLate(t *testing.T) {
	t.Parallel()
	sequence := written()
	sequence.Expire = "10m"
	s := newServer(t, 25, sequence)
	s.program("echo tried >>tries; exit 1")
	s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	for minute := range 30 {
		s.at(time.Hour + time.Duration(minute)*time.Minute)
	}
	// At once, then after 1, 2 and 4 minutes: the next try would be 15 minutes late.
	expect(t, "tries", s.fileBeside("tries"), strings.Repeat("tried\n", 4))
	s.program(answers(wholeEmail))
	s.at(48 * time.Hour)
	expect(t, "emails", len(s.ses.sent()), 0)
	expect(t, "scheduled", read[status](s, "/v1/status").Scheduled, 0)
}

func TestAnEmailInterruptedWhileItWasWrittenGoesOutLater(t *testing.T) {
	t.Parallel()
	s := newServer(t, 25, written())
	if err := syscall.Mkfifo(s.beside("writing"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.program("echo >writing\nexec sleep 600")
	s.send(signup("usr_1", "sam@example.test", "Sam", 0))
	writing := make(chan struct{})
	go func() {
		defer close(writing)
		_, _ = os.ReadFile(s.beside("writing"))
	}()
	s.atUntil(time.Hour, "the program runs", writing)
	s.program(answers(wholeEmail))
	s.at(time.Hour)
	expect(t, "emails", len(s.ses.sent()), 1)
}

func TestAConfigWhoseProgramCannotRunDoesNotStart(t *testing.T) {
	t.Parallel()
	for name, wrong := range map[string]struct {
		change func(*step)
		says   string
	}{
		"no such file":   {func(s *step) { s.Command = []string{"./emails", "hello"} }, "no such file"},
		"not on PATH":    {func(s *step) { s.Command = []string{"no-such-program"} }, "not found"},
		"a text too":     {func(s *step) { s.Text = "Hi." }, "give it, or them"},
		"a subject too":  {func(s *step) { s.Subject = "Hi" }, "give it, or them"},
		"no time at all": {func(s *step) { s.Timeout = "0s" }, "not a positive duration"},
		"a time for no program": {func(s *step) {
			*s = step{Name: "hello", Delay: "1h", Sender: "ada", Subject: "Hi", Text: "Hi.", Timeout: "5s"}
		}, "timeout is for a command"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sequence := written()
			wrong.change(&sequence.Steps[0])
			raw, err := json.Marshal(object{
				"product": "Product", "senders": object{"ada": object{"from": "hello@product.test"}},
				"sequences": []any{sequence}, "ses": object{"region": "eu-central-1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(t.TempDir(), "pochta.json")
			if err := os.WriteFile(config, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
			defer cancel()
			serve := exec.CommandContext(ctx, binary, "serve", "--data", t.TempDir(), "--config", config, "--base", base,
				"--listen", "127.0.0.1:0")
			serve.Env = append(os.Environ(), "POCHTA_ADMIN_KEY="+adminKey)
			output, err := serve.CombinedOutput()
			if err == nil || !strings.Contains(string(output), wrong.says) {
				t.Fatalf("it ended with %v and said %s, want %q", err, output, wrong.says)
			}
		})
	}
}
