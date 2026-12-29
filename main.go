// Housten: phone-driven task runner. Vapi handles the call, this server
// queues tasks, runs them with `claude -p`, and calls back with a summary.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

type Email struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

type Task struct {
	ID       int
	Text     string
	Summary  string
	Email    *Email
	Attempts int
}

type Config struct {
	Addr, VapiSecret, VapiKey, AssistantID, PhoneNumberID string
	OwnerPhone, OwnerEmail, ResendKey, MailFrom, Workdir  string
	Timeout                                               time.Duration
	Loc                                                   *time.Location
	QuietStart, QuietEnd                                  int
}

// ponytail: all state in memory, a restart loses queued tasks and pending drafts. Add a JSON file if that bites.
type Server struct {
	cfg     Config
	mu      sync.Mutex
	nextID  int
	queue   chan *Task
	calls   map[string]*Task // vapi call id -> task
	pending *Task            // latest task with an unsent email draft
}

const resultSchema = `{"type":"object","properties":{"summary":{"type":"string"},"email":{"type":["object","null"],"properties":{"to":{"type":"string"},"subject":{"type":"string"},"body":{"type":"string"}},"required":["to","subject","body"]}},"required":["summary","email"]}`

const resultRules = `

---
When finished, return the structured result:
- summary: 1-2 very short sentences in the language of the task, to be read aloud on a phone call. Result, URL, or blocker only. No pleasantries.
- email: if the task was to write an email, the draft (to, subject, body), else null. NEVER send email yourself; Housten sends it after the owner approves. If you return a draft, the summary must end with a short question asking whether to send it.`

func main() {
	cfg := loadConfig()
	s := &Server{cfg: cfg, queue: make(chan *Task, 100), calls: map[string]*Task{}}
	go s.worker()

	e := echo.New()
	e.HideBanner = true
	e.GET("/health", func(c echo.Context) error { return c.String(200, "ok") })
	e.POST("/vapi", s.handleVapi)
	log.Fatal(e.Start(cfg.Addr))
}

func loadConfig() Config {
	must := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			log.Fatalf("missing env %s", k)
		}
		return v
	}
	or := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	timeout, err := time.ParseDuration(or("HOUSTEN_TASK_TIMEOUT", "30m"))
	if err != nil {
		log.Fatal(err)
	}
	loc, err := time.LoadLocation(or("HOUSTEN_TZ", "Europe/Berlin"))
	if err != nil {
		log.Fatal(err)
	}
	var qs, qe int
	if _, err := fmt.Sscanf(or("HOUSTEN_QUIET", "22-8"), "%d-%d", &qs, &qe); err != nil {
		log.Fatal("HOUSTEN_QUIET must look like 22-8")
	}
	return Config{
		Addr:          or("HOUSTEN_ADDR", ":8080"),
		VapiSecret:    must("HOUSTEN_VAPI_SECRET"),
		VapiKey:       must("HOUSTEN_VAPI_API_KEY"),
		AssistantID:   must("HOUSTEN_VAPI_ASSISTANT_ID"),
		PhoneNumberID: must("HOUSTEN_VAPI_PHONE_NUMBER_ID"),
		OwnerPhone:    must("HOUSTEN_OWNER_PHONE"),
		OwnerEmail:    must("HOUSTEN_OWNER_EMAIL"),
		ResendKey:     must("HOUSTEN_RESEND_API_KEY"),
		MailFrom:      must("HOUSTEN_MAIL_FROM"),
		Workdir:       must("HOUSTEN_WORKDIR"),
		Timeout:       timeout,
		Loc:           loc,
		QuietStart:    qs,
		QuietEnd:      qe,
	}
}

// --- Vapi webhook ---

type vapiMsg struct {
	Message struct {
		Type string `json:"type"`
		Call struct {
			ID       string `json:"id"`
			Customer struct {
				Number string `json:"number"`
			} `json:"customer"`
		} `json:"call"`
		EndedReason  string `json:"endedReason"`
		ToolCallList []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"toolCallList"`
	} `json:"message"`
}

func (s *Server) handleVapi(c echo.Context) error {
	if subtle.ConstantTimeCompare([]byte(c.Request().Header.Get("X-Vapi-Secret")), []byte(s.cfg.VapiSecret)) != 1 {
		return c.NoContent(http.StatusUnauthorized)
	}
	var m vapiMsg
	if err := c.Bind(&m); err != nil {
		return c.NoContent(http.StatusBadRequest)
	}
	msg := m.Message
	owner := msg.Call.Customer.Number == s.cfg.OwnerPhone

	switch msg.Type {
	case "assistant-request": // inbound call: only the owner gets an assistant
		if !owner {
			log.Printf("rejected call from %q", msg.Call.Customer.Number)
			return c.JSON(200, map[string]string{"error": "unknown caller"})
		}
		return c.JSON(200, map[string]string{"assistantId": s.cfg.AssistantID})

	case "tool-calls":
		results := []map[string]string{}
		for _, tc := range msg.ToolCallList {
			out := "Not allowed."
			if owner {
				out = s.tool(tc.Function.Name, tc.Function.Arguments)
			}
			results = append(results, map[string]string{"toolCallId": tc.ID, "result": out})
		}
		return c.JSON(200, map[string]any{"results": results})

	case "end-of-call-report":
		s.callEnded(msg.Call.ID, msg.EndedReason)
	}
	return c.NoContent(200)
}

func (s *Server) tool(name string, raw json.RawMessage) string {
	// Vapi sends arguments as an object, some models as a JSON string.
	var str string
	if json.Unmarshal(raw, &str) == nil {
		raw = json.RawMessage(str)
	}
	var args struct {
		Task    string `json:"task"`
		Approve bool   `json:"approve"`
	}
	json.Unmarshal(raw, &args)

	switch name {
	case "new_task":
		if strings.TrimSpace(args.Task) == "" {
			return "Empty task."
		}
		s.mu.Lock()
		s.nextID++
		t := &Task{ID: s.nextID, Text: args.Task}
		s.mu.Unlock()
		select {
		case s.queue <- t:
			return fmt.Sprintf("Queued as task %d (%d ahead).", t.ID, len(s.queue)-1)
		default:
			return "Queue full."
		}
	case "send_email":
		s.mu.Lock()
		t := s.pending
		s.pending = nil
		s.mu.Unlock()
		if t == nil {
			return "No email draft pending."
		}
		if !args.Approve {
			return "Draft discarded."
		}
		if err := s.sendMail(t.Email.To, t.Email.Subject, t.Email.Body, s.cfg.OwnerEmail); err != nil {
			log.Printf("task %d send: %v", t.ID, err)
			return "Sending failed: " + err.Error()
		}
		return "Sent to " + t.Email.To + "."
	}
	return "Unknown tool."
}

// --- task execution ---

func (s *Server) worker() {
	for t := range s.queue {
		s.run(t)
		go s.deliver(t)
	}
}

func (s *Server) run(t *Task) {
	log.Printf("task %d start: %s", t.ID, t.Text)
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "-p", t.Text+resultRules,
		"--output-format", "json", "--json-schema", resultSchema, "--dangerously-skip-permissions")
	cmd.Dir = s.cfg.Workdir
	cmd.Env = agentEnv(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()

	sum, mail, perr := parseResult(out)
	switch {
	case ctx.Err() != nil:
		t.Summary = fmt.Sprintf("Task %d timed out after %s.", t.ID, s.cfg.Timeout)
	case perr != nil:
		t.Summary = fmt.Sprintf("Task %d failed.", t.ID)
		log.Printf("task %d: run err=%v parse err=%v stderr=%s", t.ID, err, perr, stderr.String())
	default:
		t.Summary, t.Email = sum, mail
	}
	if t.Email != nil {
		s.mu.Lock()
		s.pending = t
		s.mu.Unlock()
	}
	log.Printf("task %d done: %s", t.ID, t.Summary)
}

// agentEnv strips Housten's own secrets (HOUSTEN_*) so the agent never sees them.
func agentEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "HOUSTEN_") {
			out = append(out, kv)
		}
	}
	return out
}

func parseResult(out []byte) (string, *Email, error) {
	var r struct {
		IsError bool `json:"is_error"`
		Result  string
		Output  *struct {
			Summary string `json:"summary"`
			Email   *Email `json:"email"`
		} `json:"structured_output"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", nil, err
	}
	if r.IsError || r.Output == nil || r.Output.Summary == "" {
		return "", nil, fmt.Errorf("no structured output: %.200s", r.Result)
	}
	return r.Output.Summary, r.Output.Email, nil
}

// --- callback ---

// quietWait returns how long to wait until calling is allowed again.
func quietWait(now time.Time, start, end int) time.Duration {
	h := now.Hour()
	quiet := (start > end && (h >= start || h < end)) || (start < end && h >= start && h < end)
	if !quiet {
		return 0
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), end, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next.Sub(now)
}

func (s *Server) deliver(t *Task) {
	if d := quietWait(time.Now().In(s.cfg.Loc), s.cfg.QuietStart, s.cfg.QuietEnd); d > 0 {
		log.Printf("task %d: quiet hours, calling in %s", t.ID, d.Round(time.Minute))
		time.Sleep(d)
	}
	s.call(t)
}

func (s *Server) call(t *Task) {
	t.Attempts++
	body := map[string]any{
		"assistantId":        s.cfg.AssistantID,
		"phoneNumberId":      s.cfg.PhoneNumberID,
		"customer":           map[string]string{"number": s.cfg.OwnerPhone},
		"assistantOverrides": map[string]string{"firstMessage": t.Summary},
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := postJSON("https://api.vapi.ai/call", s.cfg.VapiKey, body, &resp); err != nil || resp.ID == "" {
		log.Printf("task %d call failed: %v", t.ID, err)
		s.mailOwner(t)
		return
	}
	s.mu.Lock()
	s.calls[resp.ID] = t
	s.mu.Unlock()
}

var noAnswer = map[string]bool{
	"customer-did-not-answer": true, "customer-busy": true, "voicemail": true,
	"customer-did-not-give-microphone-permission": true, "twilio-failed-to-connect-call": true,
}

func (s *Server) callEnded(callID, reason string) {
	s.mu.Lock()
	t := s.calls[callID]
	delete(s.calls, callID)
	s.mu.Unlock()
	if t == nil {
		return
	}
	log.Printf("task %d callback ended: %s", t.ID, reason)
	if !noAnswer[reason] {
		return
	}
	if t.Attempts < 2 {
		time.AfterFunc(5*time.Minute, func() { s.deliver(t) })
		return
	}
	s.mailOwner(t)
}

func (s *Server) mailOwner(t *Task) {
	body := fmt.Sprintf("Task %d: %s\n\nResult: %s\n", t.ID, t.Text, t.Summary)
	if t.Email != nil {
		body += fmt.Sprintf("\nDraft (not sent, call Housten and say \"send\"):\nTo: %s\nSubject: %s\n\n%s\n", t.Email.To, t.Email.Subject, t.Email.Body)
	}
	if err := s.sendMail(s.cfg.OwnerEmail, fmt.Sprintf("Housten: task %d", t.ID), body, ""); err != nil {
		log.Printf("task %d: owner mail failed: %v", t.ID, err)
	}
}

func (s *Server) sendMail(to, subject, text, replyTo string) error {
	body := map[string]any{"from": s.cfg.MailFrom, "to": []string{to}, "subject": subject, "text": text}
	if replyTo != "" {
		body["reply_to"] = replyTo
	}
	return postJSON("https://api.resend.com/emails", s.cfg.ResendKey, body, nil)
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

func postJSON(url, token string, body, out any) error {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var msg bytes.Buffer
		msg.ReadFrom(resp.Body)
		return fmt.Errorf("%s: %s", resp.Status, msg.String())
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
