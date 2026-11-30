// slack-invite gives out a Slack workspace's shared invite link. Admins set
// the link with a slash command, and the service reminds them in their
// channel to replace it before it expires.
//
// Configuration, from the environment:
//
//	INVITE_LINK_PARAMETER   AWS SSM parameter that holds the link (needs
//	                        AWS_REGION and credentials allowed to read and
//	                        write it); required
//	SLACK_SIGNING_SECRET    the Slack app's signing secret, which checks that
//	                        slash commands come from Slack
//	SLACK_SIGNING_SECRET_FILE  or a file holding it
//	SLACK_ADMIN_CHANNEL     ID of the channel the link may be set from
//	                        (C0123...); with the signing secret, turns on the
//	                        slash command, otherwise the link is set in the
//	                        parameter by hand
//	SLACK_ADMIN_USERS       IDs of the only users who may set the link
//	                        (U0123...,U0456...), in the admin channel;
//	                        empty: anyone in it
//	SLACK_WEBHOOK_URL       incoming webhook the reminders are posted to, in
//	                        the admin channel (https://hooks.slack.com/services/...);
//	                        without it, reminders only go to the log
//	SLACK_WEBHOOK_URL_FILE  or a file holding it
//	WORKSPACE_NAME          shown on the page and in reminders (default "OONI")
//	CONTACT_EMAIL           shown for people who have trouble joining
//	SLACK_SIGNIN_URL        the workspace's URL, linked for members to sign in
//	                        (https://<workspace>.slack.com/); invite links of
//	                        other workspaces are then refused
//	LISTEN_ADDR             address to listen on (default ":3000")
//
// Only the invite link is stored. Visitors give the service nothing, and
// nothing about them is logged.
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
	"strings"
	"syscall"
	"time"
)

const (
	defaultWorkspace  = "OONI"
	defaultListenAddr = ":3000"
	// The webhook client's limit for one post
	webhookClientTimeout = 15 * time.Second
	// Time allowed for requests to finish when the service stops
	shutdownTimeout = 10 * time.Second
	// Workspaces' URLs are https://<domain>.slack.com/
	slackDomainSuffix = ".slack.com"
	// Shortest signing secret accepted; Slack's are 32 characters
	minSigningSecret = 16
)

// Slack channel IDs: public (C) and older private (G) channels
var slackChannelID = regexp.MustCompile(`^[CG][A-Z0-9]+$`)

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
	// Read the link before serving, so the page has it from the start
	if err := srv.Invites.Refresh(ctx); err != nil {
		log.Printf("reading the invite link: %v", err)
	}
	go srv.Invites.Run(ctx)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		httpServer.Shutdown(shutdown)
	}()

	log.Printf("listening on %s", addr)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// secretFromEnv reads the secret name, or the file name_FILE holds it in.
// Blank secrets are refused.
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
		value = string(data)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("set %s or %s_FILE (not blank)", name, name)
	}
	return value, nil
}

// fromEnv configures the server. newStore makes the store of the invite
// link, from the name of its SSM parameter.
func fromEnv(getenv func(string) string, newStore func(string) (LinkStore, error)) (*Server, string, error) {
	parameter := getenv("INVITE_LINK_PARAMETER")
	if parameter == "" {
		return nil, "", errors.New("set INVITE_LINK_PARAMETER")
	}
	store, err := newStore(parameter)
	if err != nil {
		return nil, "", fmt.Errorf("INVITE_LINK_PARAMETER: %w", err)
	}

	// Without the webhook, reminders only go to the log
	var reminder Reminder = logReminder{}
	if getenv("SLACK_WEBHOOK_URL") != "" || getenv("SLACK_WEBHOOK_URL_FILE") != "" {
		webhook, err := secretFromEnv(getenv, "SLACK_WEBHOOK_URL")
		if err != nil {
			return nil, "", err
		}
		webhook, err = ValidateWebhookURL(webhook)
		if err != nil {
			return nil, "", fmt.Errorf("the Slack webhook: %w", err)
		}
		reminder = &SlackWebhook{URL: webhook, Client: &http.Client{Timeout: webhookClientTimeout}}
	}

	// Without the slash command, the link is set in the parameter by hand
	var command *InviteCommand
	channel := getenv("SLACK_ADMIN_CHANNEL")
	secretSet := getenv("SLACK_SIGNING_SECRET") != "" || getenv("SLACK_SIGNING_SECRET_FILE") != ""
	if channel != "" || secretSet {
		if !slackChannelID.MatchString(channel) {
			return nil, "", fmt.Errorf("SLACK_ADMIN_CHANNEL: %q is not a channel ID like C0123ABCD (set it with SLACK_SIGNING_SECRET)", channel)
		}
		secret, err := secretFromEnv(getenv, "SLACK_SIGNING_SECRET")
		if err != nil {
			return nil, "", fmt.Errorf("%w (with SLACK_ADMIN_CHANNEL)", err)
		}
		if len(secret) < minSigningSecret {
			return nil, "", fmt.Errorf("SLACK_SIGNING_SECRET: shorter than %d characters; copy it from the app's Basic Information page", minSigningSecret)
		}
		command = &InviteCommand{SigningSecret: []byte(secret), AdminChannel: channel, Now: time.Now}
		if users := getenv("SLACK_ADMIN_USERS"); users != "" {
			command.AdminUsers = map[string]bool{}
			for _, u := range strings.Split(users, ",") {
				u = strings.TrimSpace(u)
				if !slackUserID.MatchString(u) {
					return nil, "", fmt.Errorf("SLACK_ADMIN_USERS: %q is not a user ID like U0123ABCD", u)
				}
				command.AdminUsers[u] = true
			}
		}
	}

	page := Page{Workspace: getenv("WORKSPACE_NAME"), ContactEmail: getenv("CONTACT_EMAIL")}
	var domain string
	if signIn := getenv("SLACK_SIGNIN_URL"); signIn != "" {
		u, err := url.Parse(signIn)
		var ok bool
		if err == nil && u.Scheme == "https" && u.Port() == "" {
			domain, ok = strings.CutSuffix(u.Hostname(), slackDomainSuffix)
		}
		if !ok || !inviteDomain.MatchString(domain) {
			return nil, "", errors.New("SLACK_SIGNIN_URL must be the workspace's URL, https://<workspace>.slack.com/")
		}
		page.SignInURL = u.String()
	}
	if page.Workspace == "" {
		page.Workspace = defaultWorkspace
	}
	addr := getenv("LISTEN_ADDR")
	if addr == "" {
		addr = defaultListenAddr
	}

	invites := &Invites{Store: store, Reminder: reminder, Workspace: page.Workspace, Domain: domain, Now: time.Now}
	srv := &Server{Page: page, Invites: invites}
	if command != nil {
		command.Invites = invites
		srv.Command = command
	}
	return srv, addr, nil
}
