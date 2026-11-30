package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// SSMStore keeps the invite link in an AWS SSM parameter, as JSON. The link
// is public (the page gives it out), so the parameter is a plain String.
type SSMStore struct {
	Client *ssm.Client
	Name   string
}

// NewSSMStore uses the AWS credentials and region of the environment (on ECS,
// the task role, and AWS_REGION).
func NewSSMStore(name string) (LinkStore, error) {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, fmt.Errorf("AWS configuration: %w", err)
	}
	if cfg.Region == "" {
		return nil, errors.New("set AWS_REGION, for the SSM parameter")
	}
	return &SSMStore{Client: ssm.NewFromConfig(cfg), Name: name}, nil
}

func (s *SSMStore) Load(ctx context.Context) (InviteLink, error) {
	out, err := s.Client.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(s.Name)})
	var notFound *types.ParameterNotFound
	if errors.As(err, &notFound) {
		return InviteLink{}, nil
	}
	if err != nil {
		return InviteLink{}, fmt.Errorf("reading %s: %w", s.Name, err)
	}
	if out.Parameter == nil {
		return InviteLink{}, fmt.Errorf("reading %s: no parameter in the answer", s.Name)
	}
	return parseStoredLink(aws.ToString(out.Parameter.Value), aws.ToTime(out.Parameter.LastModifiedDate))
}

func (s *SSMStore) Save(ctx context.Context, link InviteLink) error {
	value, err := json.Marshal(link)
	if err != nil {
		return err
	}
	_, err = s.Client.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(s.Name),
		Value:     aws.String(string(value)),
		Type:      types.ParameterTypeString,
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("writing %s: %w", s.Name, err)
	}
	return nil
}

// parseStoredLink reads a stored link. A bare URL, as someone may put in the
// parameter by hand, or JSON without set_at, counts as set when the
// parameter was last modified.
func parseStoredLink(value string, modified time.Time) (InviteLink, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "https://") {
		link, err := ParseInviteURL(value, "")
		if err != nil {
			return InviteLink{}, fmt.Errorf("the stored invite link: %w", err)
		}
		return InviteLink{URL: link, SetAt: modified.UTC()}, nil
	}
	var l InviteLink
	if err := json.Unmarshal([]byte(value), &l); err != nil {
		return InviteLink{}, errors.New("the stored invite link is neither JSON nor a link")
	}
	if l.URL == "" {
		// No link yet, e.g. a parameter created with {}
		return InviteLink{}, nil
	}
	link, err := ParseInviteURL(l.URL, "")
	if err != nil {
		return InviteLink{}, fmt.Errorf("the stored invite link: %w", err)
	}
	l.URL = link
	if l.SetAt.IsZero() {
		l.SetAt = modified.UTC()
	}
	return l, nil
}
