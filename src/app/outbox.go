package app

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"
)

const maxOutboxRounds = 20

// drainOutbox performs the pending operations one at a time and acknowledges
// each. Nothing is ever deleted; an operation it cannot or will not do is
// dead-lettered with a non-retryable error.
func drainOutbox(channel.Event) (any, error) {
	done := 0
	for round := 0; round < maxOutboxRounds; round++ {
		ops, err := channel.OutboxNext(channel.MaxOutboxBatch)
		if err != nil {
			return nil, err
		}
		if len(ops) == 0 {
			break
		}
		acked := 0
		for _, op := range ops {
			if err := channel.OutboxAck(op.ID, perform(op)); err != nil {
				logErr("outbox.ack_failed", err)
				continue
			}
			acked++
			done++
		}
		if acked == 0 {
			break
		}
	}
	return map[string]any{"done": done}, nil
}

func fail(code string, retryable bool) channel.Ack {
	return channel.Ack{Error: &channel.AckError{Code: code, Retryable: retryable}}
}

func perform(op channel.OutboxOp) channel.Ack {
	switch op.Kind {
	case channel.OpOrderStatus:
		return orderStatus(op)
	case channel.OpServiceSet:
		return serviceSet(op)
	}
	// availability.set and menu.publish are not declared (no menu snapshot
	// host function yet, ut-docs#6994); webshop kinds do not apply.
	return fail("unsupported_op", false)
}

// reasons maps the contract's reject reasons (staff and cloud-only,
// sales-channel-v1.md 14.8) to the platform's closed vocabulary. A reason is
// never free text: it could carry personal data.
var reasons = map[string]string{
	"busy": "busy", "item_unavailable": "item_unavailable", "closing_early": "closing_early", "other": "other",
	"deadline_expired": "pos_offline", "note_too_long": "order_invalid", "total_mismatch": "order_invalid",
}

// cancelReasons maps a till cancel reason (absent = the shop cancelled).
var cancelReasons = map[string]string{"": "store_cancelled", "item_unavailable": "item_unavailable", "other": "other"}

// actions is the order.status vocabulary (contract 14.5) and the platform
// status each one moves the order to ("" for prep_time, which moves none).
var actions = map[string]string{"accept": "accepted", "reject": "rejected", "preparing": "preparing", "ready": "ready",
	"collected": "picked_up", "prep_time": "", "cancel": "cancelled"}

func orderStatus(op channel.OutboxOp) channel.Ack {
	var p channel.OrderStatusPayload
	if json.Unmarshal(op.Payload, &p) != nil {
		return fail("invalid_payload", false)
	}
	id := p.ExternalOrderID
	if id == "" {
		id = op.ExternalID
	}
	if !okID(id) || (op.ExternalID != "" && op.ExternalID != id) {
		return fail("invalid_payload", false)
	}
	if _, ok := actions[p.Action]; !ok {
		return fail("unsupported_action", false)
	}
	body := map[string]any{"action": p.Action}
	switch p.Action {
	case "accept", "prep_time":
		if p.PrepMinutes < 1 || p.PrepMinutes > 240 {
			return fail("invalid_payload", false)
		}
		body["prep_minutes"] = p.PrepMinutes
	case "reject":
		r, ok := reasons[p.Reason]
		if !ok {
			return fail("invalid_payload", false)
		}
		body["reason"] = r
	case "cancel":
		r, ok := cancelReasons[p.Reason]
		if !ok {
			return fail("invalid_payload", false)
		}
		body["reason"] = r
	}
	at := now()
	if t, err := time.Parse(time.RFC3339, p.OccurredAt); err == nil {
		at = t.UTC()
	}
	body["occurred_at"] = at.Format(time.RFC3339)
	r, err := call("POST", "/orders/"+esc(id)+"/status", map[string]string{"Idempotency-Key": op.ID}, body)
	if err != nil {
		return failFor(err)
	}
	a := ackForStatus(r.Status, asError(r), p.Action)
	if a.Error == nil {
		a.ExternalID = id
		return a
	}
	if c := a.Error.Code; c == "invalid_transition" || c == "window_expired" {
		// The platform's answer is the truth (ADR-0215 Decision 2): re-read
		// the order and hand its real state to the host.
		if o, ferr := fetchOne(id); ferr == nil && o != nil {
			if serr := submitOrders([]apiOrder{*o}); serr != nil {
				logErr("outbox.resubmit_failed", serr)
			}
		}
	}
	return a
}

// ackForStatus classifies the platform's answer to a status change
// (sales-channel-v1.md 14.8). A 400 is never success.
func ackForStatus(status int, se *statusError, action string) channel.Ack {
	if status >= 200 && status < 300 {
		return channel.Ack{}
	}
	if se == nil {
		se = &statusError{Status: status}
	}
	if se.RetryAfter > 0 {
		// The SDK of this pin has no AckError.retry_after_s; the host's own
		// backoff applies. Logged so the wait is visible.
		channel.Log(channel.LevelInfo, "outbox.retry_after", map[string]any{"status": status, "retry_after_s": se.RetryAfter})
	}
	switch {
	case status == 409 && se.Code == "window_expired":
		return fail("window_expired", false)
	case status == 409 && se.Code == "bad_transition":
		if t := actions[action]; t != "" && t == se.State {
			return fail("already_in_state", false)
		}
		return fail("invalid_transition", false)
	case status == 422 && se.Code == "store_closed":
		return fail("store_closed", false)
	case status == 429:
		return fail("rate_limited", true)
	case status == 401:
		return fail("unauthorized", true) // the host refreshes its token
	case status >= 500 || status == 408:
		return fail("channel_error", true)
	case status == 404:
		return fail("not_found", false)
	}
	return fail("rejected_by_channel", false)
}

// failFor classifies a transport error.
func failFor(err error) channel.Ack {
	switch {
	case errors.Is(err, channel.ErrDenied):
		return fail("egress_denied", false)
	case errors.Is(err, channel.ErrQuota):
		return fail("rate_limited", true)
	}
	return fail("channel_unreachable", true)
}

// serviceSet pauses or resumes the store. It reads the contract shape
// `{state: open|paused, reason?}` (14.5) and the SDK's `{open: bool}`.
func serviceSet(op channel.OutboxOp) channel.Ack {
	var p struct {
		State  string `json:"state"`
		Open   *bool  `json:"open"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(op.Payload, &p) != nil {
		return fail("invalid_payload", false)
	}
	state := p.State
	if state == "" && p.Open != nil {
		state = "paused"
		if *p.Open {
			state = "open"
		}
	}
	if state != "open" && state != "paused" {
		return fail("invalid_payload", false)
	}
	r, err := call("PUT", "/service", map[string]string{"Idempotency-Key": op.ID}, map[string]string{"state": state})
	if err != nil {
		return failFor(err)
	}
	if r.Status >= 200 && r.Status < 300 {
		return channel.Ack{}
	}
	return ackForStatus(r.Status, asError(r), "")
}
