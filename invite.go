package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Slack's free plan has no API for inviting people, but an admin can make a
// shared invite link that anyone can join with. Slack keeps it active for 30
// days (or 400 people) and doesn't say when a given link expires, so the
// service counts from when an admin set it and reminds the admin channel
// before then.

const (
	// How long Slack keeps a shared invite link active
	inviteLinkLifetime = 30 * 24 * time.Hour
	// How often the link is read again from the store and reminders are
	// checked. A link set by hand in the store is given out within this
	// time (or at the next start); one set with the slash command at once
	inviteRefreshInterval = time.Hour
	// Time allowed for one read or write of the store
	inviteStoreTimeout = 5 * time.Second
	// The slash command admins set the link with, as named in the Slack app
	inviteCommand = "/invite-link"
	// Longest invite link accepted
	maxInviteURL = 300
	// The day shown for expiry dates
	dateLayout = "2006-01-02"
)

// reminderLeads are how long before a link expires the admin channel is
// reminded, latest last (0: when it has expired).
var reminderLeads = []time.Duration{5 * 24 * time.Hour, 24 * time.Hour, 0}

// The parts of a shared invite link's path: the workspace's Slack domain,
// and the link's token, e.g. zt-1abc-XyZ
var (
	inviteDomain = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	inviteToken  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// InviteLink is the shared invite link the page gives out.
type InviteLink struct {
	URL   string    `json:"url"`
	SetAt time.Time `json:"set_at"`
	// SetBy is the Slack user ID of the admin who set it
	SetBy string `json:"set_by,omitempty"`
	// Reminders is how many of reminderLeads have been sent for this link
	Reminders int `json:"reminders,omitempty"`
}

// Expires is when Slack deactivates the link, counting from when it was set.
func (l InviteLink) Expires() time.Time {
	return l.SetAt.UTC().Add(inviteLinkLifetime)
}

// LinkStore keeps the invite link where every instance of the service, and
// the next one, finds it.
type LinkStore interface {
	// Load returns the stored link, or a zero InviteLink if there is none.
	Load(ctx context.Context) (InviteLink, error)
	Save(ctx context.Context, link InviteLink) error
}

// Reminder posts a message to the admin channel.
type Reminder interface {
	Remind(ctx context.Context, text string) error
}

// Invites holds the current invite link and reminds the admins before it
// expires.
type Invites struct {
	Store     LinkStore
	Reminder  Reminder
	Workspace string
	// Domain, if set, is the workspace's Slack domain (<domain>.slack.com):
	// links of other workspaces are refused, wherever they come from
	Domain string
	Now    func() time.Time

	// write serializes this instance's reads and writes of the store, so a
	// reminder or a refresh can't put back a link an admin just replaced
	write sync.Mutex
	mu    sync.Mutex
	link  InviteLink
}

// Current returns the link and whether it is still active.
func (inv *Invites) Current() (InviteLink, bool) {
	inv.mu.Lock()
	l := inv.link
	inv.mu.Unlock()
	return l, l.URL != "" && inv.Now().Before(l.Expires())
}

// Refresh reads the link from the store.
func (inv *Invites) Refresh(ctx context.Context) error {
	inv.write.Lock()
	defer inv.write.Unlock()
	ctx, cancel := context.WithTimeout(ctx, inviteStoreTimeout)
	defer cancel()
	l, err := inv.load(ctx)
	if err != nil {
		return err
	}
	inv.mu.Lock()
	inv.link = l
	inv.mu.Unlock()
	return nil
}

// load reads the link from the store and checks its workspace.
func (inv *Invites) load(ctx context.Context) (InviteLink, error) {
	l, err := inv.Store.Load(ctx)
	if err != nil {
		return InviteLink{}, err
	}
	if l.URL != "" && inv.Domain != "" {
		if _, err := ParseInviteURL(l.URL, inv.Domain); err != nil {
			return InviteLink{}, fmt.Errorf("the stored invite link: %w", err)
		}
	}
	return l, nil
}

// Set stores a new link, set now by user.
func (inv *Invites) Set(ctx context.Context, link, user string) (InviteLink, error) {
	inv.write.Lock()
	defer inv.write.Unlock()
	l := InviteLink{URL: link, SetAt: inv.Now().UTC(), SetBy: user}
	if err := inv.Store.Save(ctx, l); err != nil {
		return InviteLink{}, err
	}
	inv.mu.Lock()
	inv.link = l
	inv.mu.Unlock()
	return l, nil
}

// Run reads the link again and sends the reminders that are due every
// inviteRefreshInterval, until ctx is done.
func (inv *Invites) Run(ctx context.Context) {
	tick := time.NewTicker(inviteRefreshInterval)
	defer tick.Stop()
	for {
		inv.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// tick reads the link, then sends the reminder that is due, if any. When
// the link can't be read, no reminder is sent: the copy in memory may be
// out of date.
func (inv *Invites) tick(ctx context.Context) {
	if err := inv.Refresh(ctx); err != nil {
		log.Printf("reading the invite link: %v", err)
		return
	}
	inv.remind(ctx)
}

// remind sends the latest reminder that is due and not sent yet, and records
// it in the store. After downtime, reminders that were missed and are no
// longer the latest are skipped.
func (inv *Invites) remind(ctx context.Context) {
	inv.mu.Lock()
	l := inv.link
	inv.mu.Unlock()
	if l.URL == "" {
		return
	}
	now := inv.Now()
	due := 0
	for i, lead := range reminderLeads {
		if !now.Before(l.Expires().Add(-lead)) {
			due = i + 1
		}
	}
	if due <= l.Reminders {
		return
	}
	// Posted without holding write, so setting a link never waits for Slack
	if err := inv.Reminder.Remind(ctx, inv.reminderText(l, now)); err != nil {
		log.Printf("reminding the admins of the invite link: %v", err)
		return
	}

	// Record the reminder on the link as stored now: an admin, or another
	// instance of the service, may have replaced it meanwhile, and writing
	// back the copy reminded of would undo that
	inv.write.Lock()
	defer inv.write.Unlock()
	ctx, cancel := context.WithTimeout(ctx, inviteStoreTimeout)
	defer cancel()
	cur, err := inv.load(ctx)
	if err != nil {
		log.Printf("recording the invite link's reminder (it may be sent again): %v", err)
		return
	}
	if cur.URL == l.URL && cur.SetAt.Equal(l.SetAt) && cur.Reminders < due {
		cur.Reminders = due
		if err := inv.Store.Save(ctx, cur); err != nil {
			log.Printf("recording the invite link's reminder (it may be sent again): %v", err)
		}
	}
	inv.mu.Lock()
	inv.link = cur
	inv.mu.Unlock()
}

func (inv *Invites) reminderText(l InviteLink, now time.Time) string {
	howTo := fmt.Sprintf("Make a new one in Slack (click the workspace name, then Invite people to %s, then Copy invite link) and set it here with `%s <link>`.",
		inv.Workspace, inviteCommand)
	if !now.Before(l.Expires()) {
		return fmt.Sprintf("The invite link to %s's Slack has expired, so the join page has no link to give out. %s",
			inv.Workspace, howTo)
	}
	return fmt.Sprintf("The invite link to %s's Slack expires in %s, on %s. %s",
		inv.Workspace, daysLeft(l.Expires().Sub(now)), l.Expires().Format(dateLayout), howTo)
}

// daysLeft says how long d is in days, rounded up.
func daysLeft(d time.Duration) string {
	const day = 24 * time.Hour
	n := (d + day - 1) / day
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// ParseInviteURL checks that text is a shared invite link of the workspace
// whose Slack domain is teamDomain, and returns it. Slack may send a link in
// a slash command as <url> or <url|label>.
func ParseInviteURL(text, teamDomain string) (string, error) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "<") && strings.HasSuffix(text, ">") {
		text = strings.TrimSuffix(strings.TrimPrefix(text, "<"), ">")
		text, _, _ = strings.Cut(text, "|")
	}
	if text == "" || len(text) > maxInviteURL || strings.ContainsAny(text, " \t\n") {
		return "", errors.New("send just the link")
	}
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "https" || u.Host != "join.slack.com" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return "", errors.New("that isn't a https://join.slack.com/ invite link")
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 5 || parts[0] != "" || parts[1] != "t" || !inviteDomain.MatchString(parts[2]) || parts[3] != "shared_invite" || !inviteToken.MatchString(parts[4]) {
		return "", errors.New("that isn't a shared invite link (https://join.slack.com/t/<workspace>/shared_invite/...)")
	}
	if teamDomain != "" && !strings.EqualFold(parts[2], teamDomain) {
		return "", fmt.Errorf("that link is for the workspace %q, not this one", parts[2])
	}
	return u.String(), nil
}
