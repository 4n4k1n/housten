package main

import (
	"testing"
	"time"
)

func TestQuietWait(t *testing.T) {
	loc := time.UTC
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, loc) }
	cases := []struct {
		now  time.Time
		want time.Duration
	}{
		{at(12, 0), 0},
		{at(21, 59), 0},
		{at(22, 0), 10 * time.Hour},
		{at(23, 30), 8*time.Hour + 30*time.Minute},
		{at(3, 0), 5 * time.Hour},
		{at(8, 0), 0},
	}
	for _, c := range cases {
		if got := quietWait(c.now, 22, 8); got != c.want {
			t.Errorf("quietWait(%v) = %v, want %v", c.now.Format("15:04"), got, c.want)
		}
	}
	if got := quietWait(at(13, 0), 12, 14); got != time.Hour {
		t.Errorf("same-day window: got %v", got)
	}
}

func TestParseResult(t *testing.T) {
	out := `{"is_error":false,"result":"x","structured_output":{"summary":"Done.","email":{"to":"a@b.c","subject":"Hi","body":"Yo"}}}`
	sum, mail, err := parseResult([]byte(out))
	if err != nil || sum != "Done." || mail == nil || mail.To != "a@b.c" {
		t.Fatalf("got %q %+v %v", sum, mail, err)
	}
	_, mail, err = parseResult([]byte(`{"structured_output":{"summary":"Ok.","email":null}}`))
	if err != nil || mail != nil {
		t.Fatalf("null email: %+v %v", mail, err)
	}
	if _, _, err := parseResult([]byte(`{"is_error":true,"result":"boom"}`)); err == nil {
		t.Fatal("expected error")
	}
}

func TestAgentEnv(t *testing.T) {
	got := agentEnv([]string{"HOUSTEN_VAPI_SECRET=x", "GITEA_TOKEN=y", "PATH=/bin"})
	if len(got) != 2 || got[0] != "GITEA_TOKEN=y" {
		t.Fatalf("got %v", got)
	}
}
