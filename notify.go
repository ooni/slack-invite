package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Time allowed for one post to Slack
const webhookTimeout = 10 * time.Second

// ValidateWebhookURL checks that raw is a Slack incoming webhook, so messages
// can't be sent anywhere else by mistake.
func ValidateWebhookURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return "", errors.New("not a URL")
	}
	if u.Scheme != "https" || u.Hostname() != "hooks.slack.com" {
		return "", errors.New("must be an https://hooks.slack.com/ incoming webhook")
	}
	return u.String(), nil
}

// SlackWebhook posts to the admin channel through an incoming webhook.
type SlackWebhook struct {
	URL    string
	Client *http.Client
}

// Remind posts text, which the service wrote, to the admin channel.
func (s *SlackWebhook) Remind(ctx context.Context, text string) error {
	body, err := json.Marshal(map[string]any{
		"text":         escape(text),
		"unfurl_links": false,
		"unfurl_media": false,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("making the request to Slack")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(httpReq)
	if err != nil {
		// The error names the URL, which holds the webhook's secret: keep it
		// out of the logs
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("posting to Slack: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("Slack answered %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// logReminder writes reminders to the log, for when there is no webhook.
type logReminder struct{}

func (logReminder) Remind(ctx context.Context, text string) error {
	log.Printf("reminder (no Slack webhook set): %s", text)
	return nil
}

// escape replaces the characters Slack uses for parsing (& < >) with the
// entities it shows as those characters.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
