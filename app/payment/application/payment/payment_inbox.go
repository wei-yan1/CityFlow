package paymentservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"cityflow/app/payment/domain/payment"
	"cityflow/internal/common/auth"
	"cityflow/internal/common/domain"
)

// HandleTaskEvent is the Payment consumer's boundary. It is idempotent via the
// inbox (event ID) and again via settlement/refund business keys. Returning nil
// acknowledges the event; returning an error asks the transport to retry.
func (s *PaymentService) HandleTaskEvent(ctx context.Context, eventID, eventType string, payload []byte) error {
	if s.inbox != nil {
		claimed, err := s.inbox.ClaimInbox(ctx, eventID, eventType, payload)
		if err != nil {
			return fmt.Errorf("claim payment inbox: %w", err)
		}
		if !claimed {
			status, statusErr := s.inbox.InboxStatus(ctx, eventID)
			if statusErr != nil {
				return fmt.Errorf("payment inbox status %s: %w", eventID, statusErr)
			}
			switch status {
			case "PROCESSED":
				log.Printf("payment inbox: duplicate event %s (%s) already processed, acknowledged", eventID, eventType)
				return nil
			case "PROCESSING":
				// ClaimInbox returns false while another delivery still owns the
				// lease. ACKing here would silently drop the event for the whole
				// lease window if that owner crashes, so ask the transport to retry
				// instead. The payload is already durable and RecoverInbox replays
				// stale PROCESSING rows if retries are exhausted.
				return fmt.Errorf("payment inbox event %s is still PROCESSING; retry later", eventID)
			default:
				return fmt.Errorf("payment inbox event %s has unexpected state %q; retry", eventID, status)
			}
		}
	}
	if err := s.processTaskEvent(ctx, eventType, payload); err != nil {
		s.markInboxFailed(ctx, eventID, err)
		return err
	}
	if s.inbox != nil {
		if markErr := s.inbox.MarkInboxProcessed(ctx, eventID, s.now()); markErr != nil {
			return fmt.Errorf("mark payment inbox processed: %w", markErr)
		}
	}
	return nil
}

// processTaskEvent applies the event's business side effect without touching
// the inbox. It is shared by the live consumer and the Inbox recovery worker.
func (s *PaymentService) processTaskEvent(ctx context.Context, eventType string, payload []byte) error {
	var item TaskView
	if err := json.Unmarshal(payload, &item); err != nil {
		return fmt.Errorf("decode %s payload: %w", eventType, err)
	}
	switch eventType {
	case "task.completed.v1":
		if item.ID == "" || item.Status != TaskStatusCompleted {
			return fmt.Errorf("%w: completed event has no completed task", domain.ErrInvalidRequest)
		}
		_, err := s.EnsureSettlement(ctx, &item)
		return err
	case "task.cancelled.v1":
		if item.ID == "" || item.Status != TaskStatusCancelled {
			return fmt.Errorf("%w: cancelled event has no cancelled task", domain.ErrInvalidRequest)
		}
		return s.RefundCancelledTask(ctx, &item)
	default:
		log.Printf("payment consumer: ignoring unsupported event %s", eventType)
		return nil
	}
}

// RecoverInbox replays events whose consumer crashed after claiming the inbox
// row but before finishing the settlement/refund side effect. It only leases
// rows after the PROCESSING lease expires, so a live consumer is not raced.
func (s *PaymentService) RecoverInbox(ctx context.Context) (int, error) {
	if s.inbox == nil {
		return 0, nil
	}
	events, err := s.inbox.ClaimRecoverableInbox(ctx, s.now().Add(-inboxRecoveryLease), inboxRecoveryBatch, inboxMaxAttempts)
	if err != nil {
		return 0, fmt.Errorf("claim recoverable payment inbox: %w", err)
	}
	recovered := 0
	for _, event := range events {
		if err := s.processTaskEvent(ctx, event.EventType, event.Payload); err != nil {
			if event.Attempts >= inboxMaxAttempts {
				s.markInboxFailed(ctx, event.EventID, err)
			} else if retryErr := s.inbox.MarkInboxRetrying(ctx, event.EventID, truncateRunes(err.Error(), 250), s.now()); retryErr != nil {
				log.Printf("warning: reschedule payment inbox %s: %v", event.EventID, retryErr)
			}
			continue
		}
		if markErr := s.inbox.MarkInboxProcessed(ctx, event.EventID, s.now()); markErr != nil {
			log.Printf("warning: mark recovered payment inbox %s processed: %v", event.EventID, markErr)
			continue
		}
		recovered++
	}
	return recovered, nil
}

// RunInboxRecoveryWorker periodically replays stale inbox rows. Multiple
// Payment instances may run it because ClaimRecoverableInbox uses a lease and
// FOR UPDATE SKIP LOCKED.
func (s *PaymentService) RunInboxRecoveryWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = inboxRecoveryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	if count, err := s.RecoverInbox(ctx); err != nil {
		log.Printf("warning: inbox recovery worker: %v", err)
	} else if count > 0 {
		log.Printf("payment inbox recovery: replayed %d events", count)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if count, err := s.RecoverInbox(ctx); err != nil {
				log.Printf("warning: inbox recovery worker: %v", err)
			} else if count > 0 {
				log.Printf("payment inbox recovery: replayed %d events", count)
			}
		}
	}
}

func (s *PaymentService) markInboxFailed(ctx context.Context, eventID string, cause error) {
	if s.inbox == nil || eventID == "" {
		return
	}
	if err := s.inbox.MarkInboxFailed(ctx, eventID, truncateRunes(cause.Error(), 250)); err != nil {
		log.Printf("warning: mark payment inbox failed %s: %v", eventID, err)
	}
}

// RefundCancelledTask returns nil when there is no paid order to refund; that
// is a normal outcome for an unpaid task and must not be retried forever.
func (s *PaymentService) RefundCancelledTask(ctx context.Context, item *TaskView) error {
	if item == nil || item.ID == "" {
		return fmt.Errorf("%w: cancelled event has no task id", domain.ErrInvalidRequest)
	}
	order, err := s.orders.PaymentOrderByTask(ctx, item.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.closeCancelledPayment(ctx, order, firstNonEmptyText(item.CancelReason, "任务取消"))
}

// closeCancelledPayment is shared by the task.cancelled.v1 consumer and the
// pending-payment reconciliation scan. Task cancellation and payment closure
// are different aggregates: Task owns the cancel reason, while Payment owns the
// order transition and asks Promotion to release only its own claim fields.
func (s *PaymentService) closeCancelledPayment(ctx context.Context, order *payment.PaymentOrder, reason string) error {
	if order == nil {
		return nil
	}
	switch order.Status {
	case payment.PaymentClosed, payment.PaymentFailed:
		return s.releaseCouponAndClear(ctx, order)
	case payment.PaymentRefunded:
		// Refunded already means the money is back. Release is idempotent and
		// covers a crash between the REFUNDED CAS and the coupon cleanup.
		return s.completeRefund(ctx, order)
	case payment.PaymentPaid, payment.PaymentRefundPending, payment.PaymentRefundFailed:
		// The task may have been paid just before cancellation. Refund with the
		// payer recorded on the payment order; the event's CreatedBy is only a
		// Task projection and must not become Payment's authorization source.
		_, err := s.Refund(ctx, order.ID, order.PayerID, auth.RoleUser, reason)
		return err
	case payment.PaymentPending:
		gateway, err := s.gateway(order.Provider)
		if err != nil {
			return err
		}
		if err := s.closeProviderOrder(ctx, gateway, order); err != nil {
			return err
		}
		current, err := s.orders.PaymentOrder(ctx, order.ID)
		if err != nil {
			return err
		}
		if current.Status == payment.PaymentPending {
			return fmt.Errorf("%w: 取消任务时支付单仍未关闭", domain.ErrConflict)
		}
		if current.Status == payment.PaymentClosed || current.Status == payment.PaymentFailed {
			// closeProviderOrder already released the claim after the local
			// close succeeded. Releasing a second time would still be safe, but
			// returning here keeps the cancellation path single-purpose.
			return nil
		}
		return s.closeCancelledPayment(ctx, current, reason)
	default:
		return nil
	}
}
