package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testLink    = "https://join.slack.com/t/openobservatory/shared_invite/zt-3abc123-XyZ_09-q"
	testDomain  = "openobservatory"
	testChannel = "C0ADMIN01"
	testSecret  = "8f742231b10e8888abcd99yyyzzz85a5"
	day         = 24 * time.Hour
)

var testStart = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// fakeStore keeps the link as JSON, as the SSM parameter does.
type fakeStore struct {
	mu    sync.Mutex
	value []byte
	saves int
	err   error
}

func (f *fakeStore) Load(ctx context.Context) (InviteLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return InviteLink{}, f.err
	}
	var l InviteLink
	if f.value == nil {
		return l, nil
	}
	err := json.Unmarshal(f.value, &l)
	return l, err
}

func (f *fakeStore) Save(ctx context.Context, l InviteLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.value, _ = json.Marshal(l)
	f.saves++
	return nil
}

func noStore(string) (LinkStore, error) { return &fakeStore{}, nil }

// fakeReminder records reminders instead of posting them.
type fakeReminder struct {
	texts []string
	err   error
}

func (f *fakeReminder) Remind(ctx context.Context, text string) error {
	if f.err != nil {
		return f.err
	}
	f.texts = append(f.texts, text)
	return nil
}

// clock is a time the tests move.
type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newInvites(c *clock) (*Invites, *fakeStore, *fakeReminder) {
	store, rem := &fakeStore{}, &fakeReminder{}
	return &Invites{Store: store, Reminder: rem, Workspace: "OONI", Now: c.Now}, store, rem
}

func newCommand(c *clock, inv *Invites) *InviteCommand {
	return &InviteCommand{SigningSecret: []byte(testSecret), AdminChannel: testChannel, Invites: inv, Now: c.Now}
}

// signedRequest is a slash command request as Slack signs it at signedAt.
func signedRequest(body string, signedAt time.Time) *http.Request {
	ts := strconv.FormatInt(signedAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte("v0:" + ts + ":" + body))
	r := httptest.NewRequest("POST", "/slack/commands", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Slack-Request-Timestamp", ts)
	r.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	return r
}

// command sends a slash command signed as Slack does, at the clock's time.
func command(t *testing.T, h http.Handler, c *clock, channel, text string) (int, map[string]string) {
	t.Helper()
	body := url.Values{
		"command": {inviteCommand}, "text": {text}, "channel_id": {channel},
		"user_id": {"U0ADA"}, "team_domain": {testDomain},
	}.Encode()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, signedRequest(body, c.now))
	var got map[string]string
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("answer %q: %v", w.Body.String(), err)
		}
	}
	return w.Code, got
}

func TestParseInviteURL(t *testing.T) {
	good := map[string]string{
		testLink:                        testLink,
		"  " + testLink + "\n":          testLink,
		"<" + testLink + ">":            testLink,
		"<" + testLink + "|join.slack>": testLink,
		strings.Replace(testLink, "openobservatory", "OpenObservatory", 1): strings.Replace(testLink, "openobservatory", "OpenObservatory", 1),
	}
	for in, want := range good {
		if got, err := ParseInviteURL(in, testDomain); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	bad := []string{
		"",
		"http://join.slack.com/t/openobservatory/shared_invite/zt-1",
		"https://evil.example/t/openobservatory/shared_invite/zt-1",
		"https://join.slack.com.evil.example/t/openobservatory/shared_invite/zt-1",
		"https://user@join.slack.com/t/openobservatory/shared_invite/zt-1",
		"https://join.slack.com:8443/t/openobservatory/shared_invite/zt-1",
		"https://join.slack.com/t/openobservatory/shared_invite/zt-1?x=1",
		"https://join.slack.com/t/openobservatory/shared_invite/zt-1#x",
		"https://join.slack.com/t/openobservatory/shared_invite/",
		"https://join.slack.com/t/openobservatory/shared_invite/zt-1/more",
		"https://join.slack.com/t/openobservatory/other/zt-1",
		"https://join.slack.com/t/another-workspace/shared_invite/zt-1",
		"https://join.slack.com/t/<!channel>/shared_invite/zt-1",
		"https://join.slack.com/t/openobservatory/shared_invite/zt-%3C1",
		testLink + " " + testLink,
		"https://join.slack.com/t/openobservatory/shared_invite/zt-" + strings.Repeat("a", maxInviteURL),
	}
	for _, in := range bad {
		if got, err := ParseInviteURL(in, testDomain); err == nil {
			t.Errorf("accepted %q as %q", in, got)
		}
	}
}

func TestParseStoredLink(t *testing.T) {
	modified := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	// Put in the parameter by hand: set when it was last modified
	l, err := parseStoredLink(testLink+"\n", modified)
	if err != nil || l.URL != testLink || !l.SetAt.Equal(modified) {
		t.Fatalf("bare link: %+v %v", l, err)
	}
	stored, _ := json.Marshal(InviteLink{URL: testLink, SetAt: testStart, SetBy: "U0ADA", Reminders: 2})
	l, err = parseStoredLink(string(stored), modified)
	if err != nil || l.URL != testLink || !l.SetAt.Equal(testStart) || l.Reminders != 2 {
		t.Fatalf("JSON: %+v %v", l, err)
	}
	for _, bad := range []string{"", "nonsense", "https://evil.example/", `{"url":"https://evil.example/"}`} {
		if l, err := parseStoredLink(bad, modified); err == nil {
			t.Errorf("accepted %q as %+v", bad, l)
		}
	}
}

func TestCommandSetsTheLinkFromTheAdminChannel(t *testing.T) {
	c := &clock{testStart}
	inv, store, _ := newInvites(c)
	code, got := command(t, newCommand(c, inv), c, testChannel, testLink)
	if code != 200 || got["response_type"] != replyInChannel ||
		!strings.Contains(got["text"], "<@U0ADA> set a new invite link: "+testLink) ||
		!strings.Contains(got["text"], "2026-12-31") {
		t.Fatalf("%d %v", code, got)
	}
	saved, _ := store.Load(context.Background())
	if saved.URL != testLink || !saved.SetAt.Equal(testStart) || saved.SetBy != "U0ADA" {
		t.Fatalf("stored %+v", saved)
	}
	if l, active := inv.Current(); !active || l.URL != testLink {
		t.Fatalf("current %+v %v", l, active)
	}
}

func TestCommandIsDeniedElsewhere(t *testing.T) {
	c := &clock{testStart}
	inv, store, _ := newInvites(c)
	for _, text := range []string{testLink, "not a link"} {
		code, got := command(t, newCommand(c, inv), c, "C0OTHER", text)
		// Nothing says where the link can be set
		if code != 200 || got["response_type"] != replyEphemeral || got["text"] != "Denied." {
			t.Fatalf("%q: %d %v", text, code, got)
		}
	}
	if store.saves != 0 {
		t.Fatal("the link was set from another channel")
	}
}

func TestCommandShowsTheLink(t *testing.T) {
	c := &clock{testStart}
	inv, _, _ := newInvites(c)
	cmd := newCommand(c, inv)

	_, got := command(t, cmd, c, "C0OTHER", "")
	if got["response_type"] != replyEphemeral || got["text"] != "There is no active invite link." {
		t.Fatalf("no link, elsewhere: %v", got)
	}
	_, got = command(t, cmd, c, testChannel, "")
	if !strings.Contains(got["text"], "Set one with `"+inviteCommand+" &lt;link&gt;`") {
		t.Fatalf("no link, admin channel: %v", got)
	}

	command(t, cmd, c, testChannel, testLink)
	c.now = c.now.Add(3*day + time.Hour)
	_, got = command(t, cmd, c, "D0DIRECT", "")
	if got["response_type"] != replyEphemeral || got["text"] != "Invite link: "+testLink+"\nIt expires about 2026-12-31 (in 27 days)." {
		t.Fatalf("elsewhere: %v", got)
	}
	_, got = command(t, cmd, c, testChannel, "")
	if !strings.HasSuffix(got["text"], " Set by <@U0ADA> on 2026-12-01.") {
		t.Fatalf("admin channel: %v", got)
	}

	c.now = testStart.Add(inviteLinkLifetime)
	_, got = command(t, cmd, c, "C0OTHER", "")
	if got["text"] != "There is no active invite link." {
		t.Fatalf("expired: %v", got)
	}
}

func TestCommandRefusesBadLinks(t *testing.T) {
	c := &clock{testStart}
	inv, store, _ := newInvites(c)
	for _, text := range []string{"hello", "https://evil.example/x", strings.Replace(testLink, testDomain, "another", 1)} {
		code, got := command(t, newCommand(c, inv), c, testChannel, text)
		if code != 200 || got["response_type"] != replyEphemeral || !strings.HasPrefix(got["text"], "Not set: ") {
			t.Fatalf("%q: %d %v", text, code, got)
		}
	}
	if store.saves != 0 {
		t.Fatal("a bad link was stored")
	}
}

func TestCommandStoreFailure(t *testing.T) {
	c := &clock{testStart}
	inv, store, _ := newInvites(c)
	store.err = errors.New("AccessDenied")
	_, got := command(t, newCommand(c, inv), c, testChannel, testLink)
	if got["response_type"] != replyEphemeral || !strings.Contains(got["text"], "couldn't be saved") {
		t.Fatalf("%v", got)
	}
	if _, active := inv.Current(); active {
		t.Fatal("a link that wasn't saved is given out")
	}
}

func TestCommandSignature(t *testing.T) {
	c := &clock{testStart}
	inv, store, _ := newInvites(c)
	cmd := newCommand(c, inv)
	body := "text=&channel_id=" + testChannel
	post := func(r *http.Request) int {
		w := httptest.NewRecorder()
		cmd.ServeHTTP(w, r)
		return w.Code
	}
	if code := post(signedRequest(body, c.now)); code != 200 {
		t.Fatalf("control: %d", code)
	}

	cases := map[string]func(r *http.Request){
		"no signature":    func(r *http.Request) { r.Header.Del("X-Slack-Signature") },
		"wrong signature": func(r *http.Request) { r.Header.Set("X-Slack-Signature", "v0="+strings.Repeat("0", 64)) },
		"no timestamp":    func(r *http.Request) { r.Header.Del("X-Slack-Request-Timestamp") },
		"changed timestamp": func(r *http.Request) {
			r.Header.Set("X-Slack-Request-Timestamp", strconv.FormatInt(c.now.Unix()-1, 10))
		},
		"changed body": func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader("text=" + url.QueryEscape(testLink) + "&channel_id=" + testChannel))
		},
	}
	for name, mutate := range cases {
		r := signedRequest(body, c.now)
		mutate(r)
		if code := post(r); code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, code)
		}
	}
	// Signed too long ago (a replay), or too far in the future
	for _, skew := range []time.Duration{slackMaxRequestAge + time.Second, -slackMaxRequestAge - time.Second} {
		if code := post(signedRequest(body, c.now.Add(-skew))); code != http.StatusUnauthorized {
			t.Errorf("signed %s before: %d", skew, code)
		}
	}
	if store.saves != 0 {
		t.Fatal("stored something")
	}
}

func TestReminders(t *testing.T) {
	c := &clock{testStart}
	inv, store, rem := newInvites(c)
	ctx := context.Background()
	if _, err := inv.Set(ctx, testLink, "U0ADA"); err != nil {
		t.Fatal(err)
	}
	expires := testStart.Add(inviteLinkLifetime)

	steps := []struct {
		at   time.Time
		want string // the new reminder, or ""
	}{
		{testStart.Add(day), ""},
		{expires.Add(-5*day - time.Minute), ""},
		{expires.Add(-5 * day), "expires in 5 days, on 2026-12-31"},
		{expires.Add(-4 * day), ""}, // sent once
		{expires.Add(-day), "expires in 1 day, on 2026-12-31"},
		{expires.Add(-time.Minute), ""},
		{expires, "has expired, so the join page shows the request form"},
		{expires.Add(10 * day), ""},
	}
	for _, s := range steps {
		c.now = s.at
		before := len(rem.texts)
		// As Run does: read the store again, then remind
		if err := inv.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		inv.remind(ctx)
		switch {
		case s.want == "" && len(rem.texts) != before:
			t.Fatalf("at %s: unexpected reminder %q", s.at, rem.texts[before:])
		case s.want != "" && (len(rem.texts) != before+1 || !strings.Contains(rem.texts[before], s.want)):
			t.Fatalf("at %s: want %q, got %q", s.at, s.want, rem.texts[before:])
		}
	}
	for _, text := range rem.texts {
		if !strings.Contains(text, "Invite people to OONI") || !strings.Contains(text, "`"+inviteCommand+" <link>`") {
			t.Fatalf("no instructions: %q", text)
		}
	}
	// What was sent is recorded, so a restarted service doesn't send it again
	stored, _ := store.Load(ctx)
	if stored.Reminders != len(reminderLeads) {
		t.Fatalf("stored %+v", stored)
	}
}

func TestRemindersAfterDowntimeSendOnlyTheLatest(t *testing.T) {
	c := &clock{testStart}
	inv, _, rem := newInvites(c)
	inv.Set(context.Background(), testLink, "")
	c.now = testStart.Add(inviteLinkLifetime + day)
	inv.remind(context.Background())
	inv.remind(context.Background())
	if len(rem.texts) != 1 || !strings.Contains(rem.texts[0], "has expired") {
		t.Fatalf("%q", rem.texts)
	}
}

func TestReminderIsRetriedWhenPostingFails(t *testing.T) {
	c := &clock{testStart}
	inv, _, rem := newInvites(c)
	inv.Set(context.Background(), testLink, "")
	c.now = testStart.Add(inviteLinkLifetime - day)
	rem.err = errors.New("Slack is down")
	inv.remind(context.Background())
	rem.err = nil
	inv.remind(context.Background())
	if len(rem.texts) != 1 || !strings.Contains(rem.texts[0], "1 day") {
		t.Fatalf("%q", rem.texts)
	}
}

func TestNewLinkStartsItsOwnReminders(t *testing.T) {
	c := &clock{testStart}
	inv, store, rem := newInvites(c)
	ctx := context.Background()
	inv.Set(ctx, testLink, "")
	c.now = testStart.Add(inviteLinkLifetime - 5*day)
	inv.remind(ctx)
	newLink := strings.Replace(testLink, "zt-3abc123", "zt-4def456", 1)
	if _, err := inv.Set(ctx, newLink, "U0ADA"); err != nil {
		t.Fatal(err)
	}
	inv.remind(ctx)
	stored, _ := store.Load(ctx)
	if len(rem.texts) != 1 || stored.URL != newLink || stored.Reminders != 0 {
		t.Fatalf("%q %+v", rem.texts, stored)
	}
}

func TestPageGivesOutTheActiveLink(t *testing.T) {
	c := &clock{testStart}
	inv, _, _ := newInvites(c)
	s := newServer(&fakeNotifier{})
	s.Invites = inv
	s.Command = newCommand(c, inv)
	get := func() string {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return w.Body.String()
	}
	form := `<form method="post" action="/">`
	if body := get(); !strings.Contains(body, form) {
		t.Fatalf("no link: no form\n%s", body)
	}

	// Through the server's routes, as Slack posts it
	if code, _ := command(t, s.Handler(), c, testChannel, testLink); code != 200 {
		t.Fatalf("command through the server: %d", code)
	}
	body := get()
	if !strings.Contains(body, `<a class="button" href="`+testLink+`"`) || strings.Contains(body, form) {
		t.Fatalf("active link:\n%s", body)
	}

	c.now = testStart.Add(inviteLinkLifetime)
	if body := get(); strings.Contains(body, testLink) || !strings.Contains(body, form) {
		t.Fatalf("expired link:\n%s", body)
	}
}

func TestFromEnvInviteLink(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"SLACK_WEBHOOK_URL": "https://hooks.slack.com/services/T000/B000/XXXX"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	all := map[string]string{
		"INVITE_LINK_PARAMETER": "/oonidevops/slack_invite/invite_link",
		"SLACK_SIGNING_SECRET":  testSecret,
		"SLACK_ADMIN_CHANNEL":   testChannel,
	}
	var gotName string
	store := func(name string) (LinkStore, error) { gotName = name; return &fakeStore{}, nil }

	s, _, err := fromEnv(env(base(nil)), store)
	if err != nil || s.Invites != nil || s.Command != nil {
		t.Fatalf("off by default: %v %+v", err, s)
	}
	s, _, err = fromEnv(env(base(all)), store)
	if err != nil || s.Invites == nil || s.Command == nil || gotName != all["INVITE_LINK_PARAMETER"] {
		t.Fatalf("on: %v %+v %q", err, s, gotName)
	}
	for _, drop := range []string{"INVITE_LINK_PARAMETER", "SLACK_SIGNING_SECRET", "SLACK_ADMIN_CHANNEL"} {
		m := base(all)
		delete(m, drop)
		if _, _, err := fromEnv(env(m), store); err == nil {
			t.Errorf("accepted without %s", drop)
		}
	}
	for k, v := range map[string]string{"SLACK_ADMIN_CHANNEL": "#admins", "SLACK_SIGNING_SECRET_FILE": "/does/not/exist"} {
		m := base(all)
		m[k] = v
		if _, _, err := fromEnv(env(m), store); err == nil {
			t.Errorf("accepted %s=%s", k, v)
		}
	}
	failing := func(string) (LinkStore, error) { return nil, errors.New("set AWS_REGION") }
	if _, _, err := fromEnv(env(base(all)), failing); err == nil {
		t.Error("accepted a store that can't be made")
	}
}
