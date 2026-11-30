package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// Slack's request signing scheme
	slackSignatureVersion = "v0"
	// Requests signed longer ago than this are refused, so a captured one
	// can't be replayed later
	slackMaxRequestAge = 5 * time.Minute
	// Slack sends a few hundred bytes for a slash command
	maxCommandBody = 8 << 10
	// Slack gives up on an answer after 3 seconds
	commandTimeout = 2500 * time.Millisecond
	// Who sees a slash command's answer
	replyEphemeral = "ephemeral"
	replyInChannel = "in_channel"
)

// Slack user IDs, which go in a <@...> mention
var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// InviteCommand answers the /invite-link slash command. With no text, it
// tells whoever sends it the current link and when it expires. With a link,
// sent from the admin channel, it sets the link; sent from anywhere else, it
// answers only "Denied.", so as not to say where it can be set.
type InviteCommand struct {
	SigningSecret []byte
	// AdminChannel is the ID of the channel the link may be set from
	AdminChannel string
	// AdminUsers, if not empty, are the IDs of the only users who may set
	// it, in that channel
	AdminUsers map[string]bool
	Invites    *Invites
	Now        func() time.Time
}

func (c *InviteCommand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Without a key there is nothing to check a signature with: refuse
	// everything rather than accept what an empty key signs
	if len(c.SigningSecret) == 0 || c.AdminChannel == "" {
		http.Error(w, "the slash command is not set up", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCommandBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !c.signed(r.Header, body) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Another command pointed at this URL must not act as this one
	if form.Get("command") != inviteCommand {
		reply(w, replyEphemeral, "Unknown command.")
		return
	}
	inAdminChannel := form.Get("channel_id") == c.AdminChannel

	text := strings.TrimSpace(form.Get("text"))
	if text == "" {
		reply(w, replyEphemeral, c.status(inAdminChannel))
		return
	}
	user := form.Get("user_id")
	if !slackUserID.MatchString(user) {
		user = ""
	}
	if !inAdminChannel || (len(c.AdminUsers) > 0 && !c.AdminUsers[user]) {
		reply(w, replyEphemeral, "Denied.")
		return
	}
	domain := c.Invites.Domain
	if domain == "" {
		domain = form.Get("team_domain")
	}
	link, err := ParseInviteURL(text, domain)
	if err != nil {
		reply(w, replyEphemeral, escape(fmt.Sprintf("Not set: %v.", err)))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), commandTimeout)
	defer cancel()
	l, err := c.Invites.Set(ctx, link, user)
	if err != nil {
		log.Printf("setting the invite link: %v", err)
		reply(w, replyEphemeral, "The link couldn't be saved. Please try again.")
		return
	}
	who := "Someone"
	if user != "" {
		who = "<@" + user + ">"
	}
	reply(w, replyInChannel, fmt.Sprintf("%s set a new invite link: %s\nIt expires about %s; I'll remind this channel before then.",
		who, l.URL, l.Expires().Format(dateLayout)))
}

// status describes the current link. Only the admin channel is told who set
// it and how to set a new one.
func (c *InviteCommand) status(inAdminChannel bool) string {
	l, active := c.Invites.Current()
	if !active {
		msg := "There is no active invite link."
		if inAdminChannel {
			msg += escape(fmt.Sprintf(" Set one with `%s <link>`.", inviteCommand))
		}
		return msg
	}
	msg := fmt.Sprintf("Invite link: %s\nIt expires about %s (in %s).",
		l.URL, l.Expires().Format(dateLayout), daysLeft(l.Expires().Sub(c.Now())))
	if inAdminChannel && slackUserID.MatchString(l.SetBy) {
		msg += fmt.Sprintf(" Set by <@%s> on %s.", l.SetBy, l.SetAt.UTC().Format(dateLayout))
	}
	return msg
}

// signed checks Slack's signature of the request: an HMAC-SHA256 of
// "v0:<timestamp>:<body>" keyed with the app's signing secret.
func (c *InviteCommand) signed(h http.Header, body []byte) bool {
	ts := h.Get("X-Slack-Request-Timestamp")
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	age := c.Now().Sub(time.Unix(secs, 0))
	if age > slackMaxRequestAge || age < -slackMaxRequestAge {
		return false
	}
	mac := hmac.New(sha256.New, c.SigningSecret)
	fmt.Fprintf(mac, "%s:%s:", slackSignatureVersion, ts)
	mac.Write(body)
	want := slackSignatureVersion + "=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(h.Get("X-Slack-Signature")), []byte(want))
}

// reply answers a slash command. text is Slack mrkdwn: escape anything in it
// that isn't meant as a link or mention.
func reply(w http.ResponseWriter, responseType, text string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"response_type": responseType, "text": text})
}
