package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newServer(c *clock) *Server {
	inv, _, _ := newInvites(c)
	return &Server{
		Page:    Page{Workspace: "OONI", ContactEmail: "contact@example.org", SignInURL: "https://example.slack.com/"},
		Invites: inv,
		Command: newCommand(c, inv),
	}
}

func TestIndex(t *testing.T) {
	w := httptest.NewRecorder()
	newServer(&clock{testStart}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<form") {
		t.Fatalf("status %d:\n%s", w.Code, body)
	}
	for _, want := range []string{`src="/assets/org-logo.png"`, `src="/assets/slack.svg"`,
		`href="https://example.slack.com/"`, `href="mailto:contact@example.org"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in the page", want)
		}
	}
}

func TestOnlySlackCommandsArePosted(t *testing.T) {
	h := newServer(&clock{testStart}).Handler()
	for _, path := range []string{"/", "/health"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader("email=ada%40example.org")))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d", path, w.Code)
		}
	}
	// Unsigned
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/slack/commands", strings.NewReader("text=")))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("unsigned command: status %d", w.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	newServer(&clock{testStart}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	for _, h := range []string{"Content-Security-Policy", "Strict-Transport-Security", "X-Content-Type-Options", "Referrer-Policy"} {
		if w.Header().Get(h) == "" {
			t.Errorf("no %s", h)
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action 'none'") {
		t.Error("the page may post forms")
	}
}

func TestAssets(t *testing.T) {
	h := newServer(&clock{testStart}).Handler()
	for path, ctype := range map[string]string{
		"/assets/org-logo.png": "image/png",
		"/assets/slack.svg":    "image/svg+xml",
		"/assets/favicon.png":  "image/png",
		"/badge.svg":           "image/svg+xml",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != ctype || w.Body.Len() == 0 {
			t.Errorf("%s: status %d, %q, %d bytes", path, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
		}
		if !strings.HasPrefix(w.Header().Get("Cache-Control"), "public") {
			t.Errorf("%s: not cacheable", path)
		}
	}
	for _, path := range []string{"/assets/", "/assets/missing.png", "/assets/../main.go"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code == 200 {
			t.Errorf("%s: status 200", path)
		}
	}
}

func TestSlackWebhookReminder(t *testing.T) {
	var got map[string]any
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s with %q", r.Method, r.Header.Get("Content-Type"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte("ok"))
	}))
	defer slack.Close()

	n := &SlackWebhook{URL: slack.URL, Client: slack.Client()}
	if err := n.Remind(context.Background(), "set it with `/invite-link <link>` & go"); err != nil {
		t.Fatal(err)
	}
	// & < > are Slack's control characters
	if got["text"] != "set it with `/invite-link &lt;link&gt;` &amp; go" || got["unfurl_links"] != false {
		t.Fatalf("%v", got)
	}
}

func TestSlackWebhookErrorHidesTheURL(t *testing.T) {
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	hook := slack.URL + "/services/T000/B000/SECRETPART"
	slack.Close() // so posting fails
	n := &SlackWebhook{URL: hook, Client: &http.Client{Timeout: time.Second}}
	err := n.Remind(context.Background(), "hello")
	if err == nil || strings.Contains(err.Error(), "SECRETPART") || strings.Contains(err.Error(), "/services/") {
		t.Fatalf("error: %v", err)
	}
}

func TestSlackWebhookError(t *testing.T) {
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid_token", http.StatusForbidden)
	}))
	defer slack.Close()
	n := &SlackWebhook{URL: slack.URL, Client: slack.Client()}
	if err := n.Remind(context.Background(), "hello"); err == nil || !strings.Contains(err.Error(), "invalid_token") {
		t.Fatalf("error: %v", err)
	}
}

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	hook := "https://hooks.slack.com/services/T000/B000/XXXX"
	good := func(extra map[string]string) map[string]string {
		m := map[string]string{
			"SLACK_WEBHOOK_URL":     hook,
			"INVITE_LINK_PARAMETER": "/oonidevops/slack_invite/invite_link",
			"SLACK_SIGNING_SECRET":  testSecret,
			"SLACK_ADMIN_CHANNEL":   testChannel,
		}
		for k, v := range extra {
			if v == "" {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		return m
	}
	var gotName string
	store := func(name string) (LinkStore, error) { gotName = name; return &fakeStore{}, nil }
	blank := t.TempDir() + "/blank"
	if err := os.WriteFile(blank, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, addr, err := fromEnv(env(good(map[string]string{"SLACK_WEBHOOK_URL": hook + "\n"})), store)
	if err != nil || addr != ":3000" || s.Page.Workspace != "OONI" || s.Invites == nil || s.Command == nil ||
		gotName != "/oonidevops/slack_invite/invite_link" {
		t.Fatalf("defaults: %v %q %+v %q", err, addr, s, gotName)
	}

	// Only the parameter: the link is set by hand, reminders go to the log
	s, _, err = fromEnv(env(map[string]string{"INVITE_LINK_PARAMETER": "/p"}), store)
	if err != nil || s.Command != nil || s.Invites == nil {
		t.Fatalf("parameter only: %v %+v", err, s)
	}
	if _, ok := s.Invites.Reminder.(logReminder); !ok {
		t.Fatalf("reminder without a webhook: %T", s.Invites.Reminder)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/slack/commands", strings.NewReader("text=")))
	if w.Code != http.StatusNotFound {
		t.Fatalf("slash command without its settings: status %d", w.Code)
	}

	s, _, err = fromEnv(env(good(map[string]string{"SLACK_SIGNIN_URL": "https://openobservatory.slack.com/"})), store)
	if err != nil || s.Invites.Domain != "openobservatory" {
		t.Fatalf("domain from SLACK_SIGNIN_URL: %v", err)
	}
	s, _, err = fromEnv(env(good(map[string]string{"SLACK_ADMIN_USERS": "U0ADA, U0BOB"})), store)
	if err != nil || !s.Command.(*InviteCommand).AdminUsers["U0BOB"] || len(s.Command.(*InviteCommand).AdminUsers) != 2 {
		t.Fatalf("SLACK_ADMIN_USERS: %v", err)
	}

	bad := []map[string]string{
		{"SLACK_WEBHOOK_URL_FILE": "/x"},
		{"SLACK_WEBHOOK_URL": "https://evil.example/hook"},
		{"SLACK_WEBHOOK_URL": "http://hooks.slack.com/services/x"},
		{"SLACK_WEBHOOK_URL": "", "SLACK_WEBHOOK_URL_FILE": "/does/not/exist"},
		{"SLACK_SIGNING_SECRET": ""}, // the channel alone
		{"SLACK_SIGNING_SECRET": "", "SLACK_SIGNING_SECRET_FILE": "/does/not/exist"},
		{"SLACK_SIGNING_SECRET": "   "},
		{"SLACK_SIGNING_SECRET": "", "SLACK_SIGNING_SECRET_FILE": blank},
		{"SLACK_SIGNING_SECRET": "short"},
		{"SLACK_ADMIN_USERS": "U0ADA,@bob"},
		{"SLACK_ADMIN_CHANNEL": ""}, // the secret alone
		{"SLACK_ADMIN_CHANNEL": "#admins"},
		{"INVITE_LINK_PARAMETER": ""},
		{"SLACK_SIGNIN_URL": "javascript:alert(1)"},
		{"SLACK_SIGNIN_URL": "https://example.org/"},
		{"SLACK_SIGNIN_URL": "https://evil.example/.slack.com"},
	}
	for _, m := range bad {
		if _, _, err := fromEnv(env(good(m)), store); err == nil {
			t.Errorf("accepted %v", m)
		}
	}
	failing := func(string) (LinkStore, error) { return nil, errors.New("set AWS_REGION") }
	if _, _, err := fromEnv(env(good(nil)), failing); err == nil {
		t.Error("accepted a store that can't be made")
	}
}
