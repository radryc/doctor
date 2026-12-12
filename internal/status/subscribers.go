package status

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
	"sigs.k8s.io/yaml"
)

// SubscriberKind is the delivery channel for page updates.
type SubscriberKind string

const (
	SubscriberEmail   SubscriberKind = "email"
	SubscriberWebhook SubscriberKind = "webhook"
)

// SubscriberStatus is the double opt-in lifecycle.
type SubscriberStatus string

const (
	SubscriberPending      SubscriberStatus = "pending"
	SubscriberConfirmed    SubscriberStatus = "confirmed"
	SubscriberUnsubscribed SubscriberStatus = "unsubscribed"
)

// Subscriber is one status-page subscriber.
type Subscriber struct {
	Version        int              `json:"version" yaml:"version"`
	ID             string           `json:"id" yaml:"id"`
	Tenant         string           `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Page           string           `json:"page" yaml:"page"`
	Kind           SubscriberKind   `json:"kind" yaml:"kind"`
	Address        string           `json:"address" yaml:"address"`
	Status         SubscriberStatus `json:"status" yaml:"status"`
	Token          string           `json:"token" yaml:"token"`
	CreatedAt      time.Time        `json:"createdAt,omitempty" yaml:"createdAt,omitempty"`
	ConfirmedAt    *time.Time       `json:"confirmedAt,omitempty" yaml:"confirmedAt,omitempty"`
	UnsubscribedAt *time.Time       `json:"unsubscribedAt,omitempty" yaml:"unsubscribedAt,omitempty"`
}

// NewSubscriber builds a pending subscriber with a random id and token.
func NewSubscriber(tenant, page string, kind SubscriberKind, address string) (Subscriber, error) {
	kind = SubscriberKind(strings.ToLower(strings.TrimSpace(string(kind))))
	if kind != SubscriberEmail && kind != SubscriberWebhook {
		return Subscriber{}, fmt.Errorf("status: subscriber kind must be email or webhook")
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return Subscriber{}, fmt.Errorf("status: subscriber address is required")
	}
	id, err := randomToken("sub")
	if err != nil {
		return Subscriber{}, err
	}
	token, err := randomToken("tok")
	if err != nil {
		return Subscriber{}, err
	}
	return Subscriber{
		Version: 1, ID: id, Tenant: tenant, Page: page, Kind: kind,
		Address: address, Status: SubscriberPending, Token: token, CreatedAt: time.Now().UTC(),
	}, nil
}

func randomToken(prefix string) (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return prefix + "-" + hex.EncodeToString(sum[:12]), nil
}

// Validate checks a subscriber.
func (s *Subscriber) Validate() error {
	s.Kind = SubscriberKind(strings.ToLower(strings.TrimSpace(string(s.Kind))))
	switch s.Kind {
	case SubscriberEmail:
		if !strings.Contains(s.Address, "@") {
			return fmt.Errorf("status: subscriber %q has an invalid email", s.ID)
		}
	case SubscriberWebhook:
		if !strings.HasPrefix(s.Address, "https://") && !strings.HasPrefix(s.Address, "http://") {
			return fmt.Errorf("status: subscriber %q webhook must be an http(s) URL", s.ID)
		}
	default:
		return fmt.Errorf("status: subscriber %q kind must be email or webhook", s.ID)
	}
	switch s.Status {
	case SubscriberPending, SubscriberConfirmed, SubscriberUnsubscribed:
	default:
		return fmt.Errorf("status: subscriber %q has invalid status %q", s.ID, s.Status)
	}
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.Token) == "" {
		return fmt.Errorf("status: subscriber id and token are required")
	}
	return nil
}

// Confirm marks the subscriber confirmed (idempotent).
func (s *Subscriber) Confirm(at time.Time) {
	if s.Status == SubscriberConfirmed {
		return
	}
	s.Status = SubscriberConfirmed
	confirmed := at.UTC()
	s.ConfirmedAt = &confirmed
	s.UnsubscribedAt = nil
}

// Unsubscribe marks the subscriber unsubscribed (idempotent).
func (s *Subscriber) Unsubscribe(at time.Time) {
	s.Status = SubscriberUnsubscribed
	unsubscribed := at.UTC()
	s.UnsubscribedAt = &unsubscribed
}

// Notification is one queued delivery to a subscriber.
type Notification struct {
	Version       int        `json:"version"`
	ID            string     `json:"id"`
	Tenant        string     `json:"tenant,omitempty"`
	Page          string     `json:"page"`
	UpdateID      string     `json:"updateId"`
	SubscriberID  string     `json:"subscriberId"`
	Kind          string     `json:"kind"`
	Address       string     `json:"address"`
	Payload       string     `json:"payload"`
	Attempts      int        `json:"attempts,omitempty"`
	NextAttemptAt time.Time  `json:"nextAttemptAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	DeliveredAt   *time.Time `json:"deliveredAt,omitempty"`
}

func (s *Store) subscriberDir(tenant, page string) string {
	return fmt.Sprintf("%s/subscribers/%s/%s", s.Root, tenant, page)
}

func (s *Store) subscriberPath(tenant, page, id string) string {
	return s.subscriberDir(tenant, page) + "/" + id + ".yaml"
}

func (s *Store) outboxDir(tenant, page string) string {
	return fmt.Sprintf("%s/outbox/%s/%s", s.Root, tenant, page)
}

func (s *Store) outboxPath(tenant, page, id string) string {
	return s.outboxDir(tenant, page) + "/" + id + ".json"
}

// ListSubscribers returns every subscriber for a page.
func (s *Store) ListSubscribers(ctx context.Context, tenant, page string) ([]Subscriber, error) {
	entries, err := s.Files.ListDir(ctx, s.subscriberDir(tenant, page))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Subscriber
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, s.subscriberDir(tenant, page)+"/"+entry.Name)
		if err != nil {
			continue
		}
		var sub Subscriber
		if yaml.Unmarshal(data, &sub) != nil {
			continue
		}
		out = append(out, sub)
	}
	return out, nil
}

// GetSubscriber loads one subscriber and its CAS token.
func (s *Store) GetSubscriber(ctx context.Context, tenant, page, id string) (*Subscriber, string, error) {
	path := s.subscriberPath(tenant, page, id)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var sub Subscriber
	if err := yaml.Unmarshal(data, &sub); err != nil {
		return nil, "", fmt.Errorf("status: decode subscriber: %w", err)
	}
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &sub, version, nil
}

// PutSubscriber creates or replaces a subscriber.
func (s *Store) PutSubscriber(ctx context.Context, sub Subscriber, expected string) error {
	if err := sub.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(sub)
	if err != nil {
		return err
	}
	if strings.TrimSpace(expected) == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.subscriberPath(sub.Tenant, sub.Page, sub.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status subscriber update"})
	return err
}

// FindSubscriberByToken resolves a confirmation/unsubscribe token.
func (s *Store) FindSubscriberByToken(ctx context.Context, tenant, page, token string) (*Subscriber, error) {
	subs, err := s.ListSubscribers(ctx, tenant, page)
	if err != nil {
		return nil, err
	}
	for i := range subs {
		if subs[i].Token == token {
			return &subs[i], nil
		}
	}
	return nil, nil
}

// ListOutbox returns the queued notifications for a page.
func (s *Store) ListOutbox(ctx context.Context, tenant, page string) ([]Notification, error) {
	entries, err := s.Files.ListDir(ctx, s.outboxDir(tenant, page))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Notification
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".json") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, s.outboxDir(tenant, page)+"/"+entry.Name)
		if err != nil {
			continue
		}
		var msg Notification
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		out = append(out, msg)
	}
	return out, nil
}

// PutNotification creates or replaces one outbox entry.
func (s *Store) PutNotification(ctx context.Context, msg Notification) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	path := s.outboxPath(msg.Tenant, msg.Page, msg.ID)
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status notification update"})
	return err
}

// DeleteNotification removes a delivered outbox entry.
func (s *Store) DeleteNotification(ctx context.Context, tenant, page, id string) error {
	path := s.outboxPath(tenant, page, id)
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" || version == "absent" {
		return nil
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status notification delivered"})
	return err
}
