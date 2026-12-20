package notifications

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/notifyclient"
	"iag-procurement/backend/internal/signals"
)

// Service writes in-app notification rows and forwards email dispatch
// to the central iag-notifications service via notifyclient. The
// previous Redis-queue + SMTP path was removed in favour of central
// dispatch, which owns retries, idempotency, provider plumbing, and
// audit. Procurement is still authoritative for in-app rows because
// they are served back to its own frontend.
type Service struct {
	store  *Store
	notify notifyclient.Dispatcher
	// orderFile makes the order document a supplier email names (issue_id).
	orderFile func(ctx context.Context, issueID int64) (filename string, pdf []byte, err error)
}

// SetOrderFile says where order documents come from.
func (s *Service) SetOrderFile(f func(ctx context.Context, issueID int64) (string, []byte, error)) {
	s.orderFile = f
}

// EmailConnected reports whether an email can leave at all. Without it the
// dispatcher only writes to the log.
func (s *Service) EmailConnected() bool {
	_, noop := s.notify.(notifyclient.Noop)
	return !noop
}

func NewService(store *Store, notify notifyclient.Dispatcher) *Service {
	if notify == nil {
		notify = notifyclient.Noop{}
	}
	return &Service{store: store, notify: notify}
}

// List returns recent in-app notifications.
// alertRetryDelay spaces the single retry of a failed alert dispatch.
var alertRetryDelay = 2 * time.Second

func (s *Service) List(ctx context.Context, limit int) ([]Row, error) {
	return s.store.List(ctx, limit)
}

// MarkRead marks a single notification as read.
func (s *Service) MarkRead(ctx context.Context, id int64) error {
	return s.store.MarkRead(ctx, id)
}

// Register wires default signal handlers onto the bus.
func (s *Service) Register(bus *signals.Bus) {
	bus.On(events.ProcurementAlert, s.onProcurementAlert)
	bus.On(events.RequisitionPending, s.onRequisitionPending)
	bus.On(events.RequisitionDecided, s.onRequisitionDecided)
}

func (s *Service) onProcurementAlert(ctx context.Context, e signals.Event) error {
	var p AlertJobPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("procurement.alert payload: %w", err)
	}
	return s.EnqueueAlertEmail(ctx, p)
}

func (s *Service) onRequisitionPending(ctx context.Context, e signals.Event) error {
	var p struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("requisition.pending payload: %w", err)
	}
	title := "Requisition pending approval"
	body := fmt.Sprintf("%s (%s) needs approval.", p.Title, p.ID)
	_, err := s.store.InsertInApp(ctx, events.RequisitionPending, title, body, "warning")
	return err
}

// onRequisitionDecided tells the requester the outcome of the tiered
// (amount-band) approval path. That path emitted requisition.decided with no
// subscriber, so Bus.Emit ran zero handlers and returned nil: an approval or
// rejection reached the requester through no channel at all, and nothing
// logged it. The desk-chain path has always notified on the same transitions
// (see requisition_desk_chain.go); this brings the two into line.
func (s *Service) onRequisitionDecided(ctx context.Context, e signals.Event) error {
	var p struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Status    string `json:"status"`
		Requester string `json:"requester"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("requisition.decided payload: %w", err)
	}
	if p.Requester == "" {
		// No addressable requester: still record the in-app row so the decision
		// is visible in procurement's own UI rather than lost entirely.
		title := "Requisition " + p.Status
		_, err := s.store.InsertInApp(ctx, events.RequisitionDecided, title,
			fmt.Sprintf("%s (%s) was %s.", p.Title, p.ID, p.Status), severityForOutcome(p.Status))
		return err
	}
	return s.EnqueueAlertEmail(ctx, AlertJobPayload{
		To:      []string{p.Requester},
		Title:   "Requisition " + p.Status + ": " + p.Title,
		Message: fmt.Sprintf("%s (%s) was %s.", p.Title, p.ID, p.Status),
	})
}

func severityForOutcome(status string) string {
	if status == "rejected" {
		return "warning"
	}
	return "info"
}

// EnqueueAlertEmail records an in-app notification and dispatches an
// email per recipient via the central notifications service. A failed
// central dispatch is logged but does not fail the operation — the
// in-app row is the source of truth for the operator-facing alert.
// Notifications dedups by (eventId, channel, recipient), so the
// per-recipient EventID derived from the in-app row id makes retries
// safe.
func (s *Service) EnqueueAlertEmail(ctx context.Context, p AlertJobPayload) error {
	if len(p.To) == 0 && p.Audience == "" {
		return fmt.Errorf("notifications: missing recipients")
	}
	body := p.Message
	if p.Detail != "" {
		body = p.Message + "\n\n" + p.Detail
	}
	inAppID, err := s.store.InsertInApp(ctx, events.ProcurementAlert, p.Title, body, "info")
	if err != nil {
		return err
	}
	eventID := "procurement.alert." + strconv.FormatInt(inAppID, 10)
	variables := map[string]string{
		"Title": p.Title,
		"Body":  body,
	}

	// Dispatch every recipient concurrently.
	//
	// This ran as a serial loop, each iteration a blocking HTTP POST with a
	// ten-second client timeout, on the request path of the Approve button. A
	// desk with five holders and a slow notifications service meant a spinner
	// measured in tens of seconds on the most-used interaction in the product.
	//
	// Failures stay warnings: the in-app row is already written and is the
	// source of truth for the operator-facing alert, and the outcome event went
	// to the transactional outbox before this was ever called. A lost email
	// delays a nudge, never an approval.
	// An audience with no explicit recipients is one dispatch: the central
	// service fans it out to whatever addresses the administrator has routed.
	targets := p.To
	if len(targets) == 0 {
		targets = []string{""}
	}

	var wg sync.WaitGroup
	for _, to := range targets {
		wg.Add(1)
		go func(to string) {
			defer wg.Done()
			// One eventID across recipients is correct: the central service
			// dedupes on (eventId, channel, recipient), so each address gets
			// its own delivery while a retry of this same alert does not
			// duplicate any of them.
			req := notifyclient.DispatchRequest{
				Channel:    "email",
				Recipient:  to,
				Audience:   p.Audience,
				TemplateID: "procurement.alert",
				Variables:  variables,
				EventID:    eventID,
			}
			// One retry: a failed dispatch used to be logged and dropped. The
			// stable event id makes the retry safe — if the first attempt did
			// reach the service, the second is reported as a duplicate.
			_, err := s.notify.Dispatch(ctx, req)
			if err != nil && ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-time.After(alertRetryDelay):
					_, err = s.notify.Dispatch(ctx, req)
				}
			}
			if err != nil {
				slog.WarnContext(ctx, "procurement.alert dispatch failed",
					"recipient", to,
					"audience", p.Audience,
					"eventId", eventID,
					"err", err,
				)
			}
		}(to)
	}
	wg.Wait()
	return nil
}
