// slack-invite gives out a Slack workspace's shared invite link, which admins
// set with a slash command and are reminded to replace before it expires.
// When there is no active link, it takes requests to join and posts them to
// the admin channel, where an admin sends the invitation from Slack.
//
// Configuration, from the environment:
//
//	SLACK_WEBHOOK_URL       incoming webhook of the admin channel
//	                        (https://hooks.slack.com/services/...)
//	SLACK_WEBHOOK_URL_FILE  or a file holding it
//	WORKSPACE_NAME          shown on the page and in requests (default "OONI")
//	CONTACT_EMAIL           shown as a fallback for people who can't use the form
//	SLACK_SIGNIN_URL        the workspace's URL, linked for members to sign in
//	                        (https://<workspace>.slack.com/)
//	ASK_NOTE                true to ask what brings people to the workspace and
//	                        pass it on with their email address (default false:
//	                        only the email address is asked for)
//	CLIENT_IP_HEADER        header the load balancer puts the client's address
//	                        in, e.g. X-Forwarded-For (its last address is used);
//	                        only for rate limiting
//	RATE_LIMIT_PER_CLIENT   requests allowed per IPv4 address or IPv6 /64 in each
//	                        window (default 3)
//	RATE_LIMIT_TOTAL        requests allowed overall in each window (default 30)
//	RATE_LIMIT_WINDOW       the window, e.g. 1h or 30m (default 1h)
//	LISTEN_ADDR             address to listen on (default ":3000")
//
// For the invite link (all three, or none: then only the request form):
//
//	INVITE_LINK_PARAMETER   AWS SSM parameter that holds the link (needs
//	                        AWS_REGION and credentials allowed to read and
//	                        write it)
//	SLACK_SIGNING_SECRET    the Slack app's signing secret, which checks that
//	                        slash commands come from Slack
//	SLACK_SIGNING_SECRET_FILE  or a file holding it
//	SLACK_ADMIN_CHANNEL     ID of the channel the link may be set from
//	                        (C0123...), the one the webhook posts to
//
// Only the invite link is stored: requests go to Slack, and email and IP
// addresses aren't logged. IP addresses are only counted, by 16-bit IDs that thousands of
// addresses share, made with a key thrown away at the end of each rate
// limiting window.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	srv, addr, err := fromEnv(os.Getenv, NewSSMStore)
	if err != nil {
		log.Fatal(err)
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go srv.Limiter.Run(ctx)
	if srv.Invites != nil {
		// Read the link before serving, so the page has it from the start
		if err := srv.Invites.Refresh(ctx); err != nil {
			log.Printf("reading the invite link: %v", err)
		}
		go srv.Invites.Run(ctx)
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		httpServer.Shutdown(shutdown)
	}()

	log.Printf("listening on %s", addr)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// secretFromEnv reads the secret name, or the file name_FILE holds it in.
func secretFromEnv(getenv func(string) string, name string) (string, error) {
	value, file := getenv(name), getenv(name+"_FILE")
	switch {
	case value != "" && file != "":
		return "", fmt.Errorf("set %s or %s_FILE, not both", name, name)
	case file != "":
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(data)), nil
	case value == "":
		return "", fmt.Errorf("set %s or %s_FILE", name, name)
	}
	return strings.TrimSpace(value), nil
}

// fromEnv configures the server. newStore makes the store of the invite
// link, from the name of its SSM parameter.
func fromEnv(getenv func(string) string, newStore func(string) (LinkStore, error)) (*Server, string, error) {
	webhook, err := secretFromEnv(getenv, "SLACK_WEBHOOK_URL")
	if err != nil {
		return nil, "", err
	}
	webhook, err = ValidateWebhookURL(webhook)
	if err != nil {
		return nil, "", fmt.Errorf("the Slack webhook: %w", err)
	}

	page := Page{Workspace: getenv("WORKSPACE_NAME"), ContactEmail: getenv("CONTACT_EMAIL")}
	if signIn := getenv("SLACK_SIGNIN_URL"); signIn != "" {
		u, err := url.Parse(signIn)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, "", errors.New("SLACK_SIGNIN_URL must be an https URL")
		}
		page.SignInURL = u.String()
	}
	if page.Workspace == "" {
		page.Workspace = "OONI"
	}
	if v := getenv("ASK_NOTE"); v != "" {
		ask, err := strconv.ParseBool(v)
		if err != nil {
			return nil, "", fmt.Errorf("ASK_NOTE: %q is not true or false", v)
		}
		page.AskNote = ask
	}
	// A few requests per person, and few enough overall that a flood can't
	// bury the admin channel
	limiter := &Limiter{PerClient: 3, Total: 30, Window: time.Hour, Now: time.Now}
	for name, n := range map[string]*int{
		"RATE_LIMIT_PER_CLIENT": &limiter.PerClient,
		"RATE_LIMIT_TOTAL":      &limiter.Total,
	} {
		if v := getenv(name); v != "" {
			i, err := strconv.Atoi(v)
			if err != nil || i < 1 {
				return nil, "", fmt.Errorf("%s: %q is not a whole number above 0", name, v)
			}
			*n = i
		}
	}
	if v := getenv("RATE_LIMIT_WINDOW"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return nil, "", fmt.Errorf("RATE_LIMIT_WINDOW: %q is not a duration of at least 1m, like 1h", v)
		}
		limiter.Window = d
	}

	addr := getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":3000"
	}
	slack := &SlackWebhook{
		URL:       webhook,
		Workspace: page.Workspace,
		Client:    &http.Client{Timeout: 15 * time.Second},
	}
	srv := &Server{
		Notifier:       slack,
		Limiter:        limiter,
		Page:           page,
		ClientIPHeader: getenv("CLIENT_IP_HEADER"),
	}

	parameter, channel := getenv("INVITE_LINK_PARAMETER"), getenv("SLACK_ADMIN_CHANNEL")
	secretSet := getenv("SLACK_SIGNING_SECRET") != "" || getenv("SLACK_SIGNING_SECRET_FILE") != ""
	if parameter == "" && channel == "" && !secretSet {
		return srv, addr, nil
	}
	if parameter == "" || channel == "" || !secretSet {
		return nil, "", errors.New("for the invite link, set INVITE_LINK_PARAMETER, SLACK_ADMIN_CHANNEL and SLACK_SIGNING_SECRET together")
	}
	if !slackChannelID.MatchString(channel) {
		return nil, "", fmt.Errorf("SLACK_ADMIN_CHANNEL: %q is not a channel ID like C0123ABCD", channel)
	}
	secret, err := secretFromEnv(getenv, "SLACK_SIGNING_SECRET")
	if err != nil {
		return nil, "", err
	}
	store, err := newStore(parameter)
	if err != nil {
		return nil, "", fmt.Errorf("INVITE_LINK_PARAMETER: %w", err)
	}
	srv.Invites = &Invites{Store: store, Reminder: slack, Workspace: page.Workspace, Now: time.Now}
	srv.Command = &InviteCommand{
		SigningSecret: []byte(secret),
		AdminChannel:  channel,
		Invites:       srv.Invites,
		Now:           time.Now,
	}
	return srv, addr, nil
}

// Slack channel IDs: public (C) and older private (G) channels
var slackChannelID = regexp.MustCompile(`^[CG][A-Z0-9]+$`)
