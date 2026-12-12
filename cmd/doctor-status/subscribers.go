package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/status"
)

type subscribeRequest struct {
	Kind    string `json:"kind"`
	Address string `json:"address"`
}

func (s *server) handleSubscribers(w http.ResponseWriter, r *http.Request, pageName string) {
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), pageName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	tenant := s.tenant(r)
	switch r.Method {
	case http.MethodGet:
		subs, err := s.store.ListSubscribers(r.Context(), tenant, pageName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out := make([]map[string]any, 0, len(subs))
		for _, sub := range subs {
			out = append(out, map[string]any{
				"id": sub.ID, "kind": sub.Kind, "address": sub.Address,
				"status": sub.Status, "createdAt": sub.CreatedAt,
				"confirmedAt": sub.ConfirmedAt, "unsubscribedAt": sub.UnsubscribedAt,
			})
		}
		writeJSON(w, map[string]any{"page": pageName, "subscribers": out})
	case http.MethodPost:
		var req subscribeRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		sub, err := status.NewSubscriber(tenant, pageName, status.SubscriberKind(req.Kind), req.Address)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := sub.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.store.PutSubscriber(r.Context(), sub, "absent"); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if sub.Kind == status.SubscriberEmail {
			if s.notifier == nil || s.notifier.Email == nil {
				writeError(w, http.StatusServiceUnavailable, "email provider is not configured")
				return
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			confirmURL := scheme + "://" + r.Host + "/status/" + pageName + "/confirm?token=" + sub.Token
			body := "Confirm your subscription to " + pageName + " status updates: " + confirmURL
			if err := s.notifier.Email.Send(r.Context(), sub.Address, "Confirm your status subscription", body); err != nil {
				writeError(w, http.StatusBadGateway, "send confirmation: "+err.Error())
				return
			}
		}
		base := "/status/" + pageName
		writeJSONStatus(w, http.StatusCreated, map[string]any{
			"id": sub.ID, "kind": sub.Kind, "status": sub.Status,
			"confirmUrl":     base + "/confirm?token=" + sub.Token,
			"unsubscribeUrl": base + "/unsubscribe?token=" + sub.Token,
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *server) handleConfirm(w http.ResponseWriter, r *http.Request, pageName string) {
	s.handleOptIn(w, r, pageName, true)
}

func (s *server) handleUnsubscribe(w http.ResponseWriter, r *http.Request, pageName string) {
	s.handleOptIn(w, r, pageName, false)
}

func (s *server) handleOptIn(w http.ResponseWriter, r *http.Request, pageName string, confirm bool) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		writeError(w, http.StatusBadRequest, "token is required")
		return
	}
	tenant := s.tenant(r)
	sub, err := s.store.FindSubscriberByToken(r.Context(), tenant, pageName, token)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sub == nil {
		writeError(w, http.StatusNotFound, "token not found")
		return
	}
	_, version, err := s.store.GetSubscriber(r.Context(), tenant, pageName, sub.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.currentTime()
	if confirm {
		sub.Confirm(now)
	} else {
		sub.Unsubscribe(now)
	}
	if err := s.store.PutSubscriber(r.Context(), *sub, version); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "status": sub.Status, "id": sub.ID})
}

// enqueueUpdate queues one notification per confirmed subscriber.
func (s *server) enqueueUpdate(ctx context.Context, pageName string, update status.Update) {
	if s.notifier == nil {
		return
	}
	tenant := strings.TrimSpace(s.cfg.DefaultTenant)
	if tenant == "" {
		tenant = "default"
	}
	subs, err := s.store.ListSubscribers(ctx, tenant, pageName)
	if err != nil {
		log.Printf("status subscribers %s: %v", pageName, err)
		return
	}
	payload, err := status.NotificationPayload(pageName, update)
	if err != nil {
		log.Printf("status notification payload %s: %v", pageName, err)
		return
	}
	for _, sub := range subs {
		if sub.Status != status.SubscriberConfirmed {
			continue
		}
		msg := status.Notification{
			Version: 1, ID: update.ID + "-" + sub.ID, Tenant: tenant, Page: pageName,
			UpdateID: update.ID, SubscriberID: sub.ID, Kind: string(sub.Kind),
			Address: sub.Address, Payload: payload, CreatedAt: s.currentTime(),
		}
		if err := s.store.PutNotification(ctx, msg); err != nil {
			log.Printf("status notification %s/%s: %v", pageName, sub.ID, err)
		}
	}
}

func (s *server) outboxLoop(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.processOutbox(ctx); err != nil {
			log.Printf("status outbox: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *server) processOutbox(ctx context.Context) error {
	if s.notifier == nil {
		return nil
	}
	tenant := strings.TrimSpace(s.cfg.DefaultTenant)
	if tenant == "" {
		tenant = "default"
	}
	pages, err := s.store.ListPages(ctx, tenant)
	if err != nil {
		return err
	}
	now := s.currentTime()
	for _, page := range pages {
		msgs, err := s.store.ListOutbox(ctx, tenant, page.ID)
		if err != nil {
			return err
		}
		for _, msg := range msgs {
			if msg.DeliveredAt != nil || msg.NextAttemptAt.After(now) {
				continue
			}
			if err := s.notifier.Deliver(ctx, msg); err != nil {
				msg.Attempts++
				msg.LastError = err.Error()
				if msg.Attempts >= 8 {
					log.Printf("status notification %s giving up after %d attempts: %v", msg.ID, msg.Attempts, err)
					_ = s.store.DeleteNotification(ctx, tenant, page.ID, msg.ID)
					continue
				}
				msg.NextAttemptAt = now.Add(status.Backoff(msg.Attempts))
				if err := s.store.PutNotification(ctx, msg); err != nil {
					log.Printf("status notification retry %s: %v", msg.ID, err)
				}
				continue
			}
			if err := s.store.DeleteNotification(ctx, tenant, page.ID, msg.ID); err != nil {
				log.Printf("status notification ack %s: %v", msg.ID, err)
			}
		}
	}
	return nil
}
