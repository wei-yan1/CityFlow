package paymentservice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"cityflow/internal/common/domain"
	"cityflow/internal/platform/lock"

	"cityflow/app/payment/domain/payment"
)

// CreateCharge is the money-in entry point. The amount always comes from the
// task's quote on the server; a client can never name its own price.
func (s *PaymentService) CreateCharge(ctx context.Context, input CreateChargeInput) (*ChargeResult, error) {
	provider := strings.ToUpper(strings.TrimSpace(input.Provider))
	if provider == "" {
		provider = s.provider
	}
	if !payment.ValidProvider(provider) {
		return nil, fmt.Errorf("%w: unsupported payment provider", domain.ErrInvalidRequest)
	}
	gateway, err := s.gateway(provider)
	if err != nil {
		return nil, err
	}
	item, err := s.tasks.Get(ctx, input.TaskID)
	if err != nil {
		return nil, err
	}
	if item.CreatedBy != input.PayerID {
		return nil, domain.ErrForbidden
	}
	if item.Status != TaskStatusOpen {
		return nil, fmt.Errorf("%w: 只有待接单的任务可以支付", domain.ErrConflict)
	}
	if item.QuotedAmountFen == nil || *item.QuotedAmountFen <= 0 {
		return nil, fmt.Errorf("%w: 任务未设置报酬金额", domain.ErrInvalidRequest)
	}
	amount := *item.QuotedAmountFen
	var quote *CouponQuote
	if claimID := strings.TrimSpace(input.UserCouponID); claimID != "" {
		if s.coupons == nil {
			return nil, fmt.Errorf("%w: 优惠券服务未启用", domain.ErrUnavailable)
		}
		quote, err = s.coupons.QuoteForTask(ctx, input.PayerID, claimID, item.ID)
		if err != nil {
			return nil, err
		}
		amount = quote.PayableAmountFen
	}
	now := s.now()

	reuse, result, err := s.existingCharge(ctx, item.ID, provider, amount, quoteClaimID(quote), now, gateway)
	if err != nil {
		return nil, err
	}
	if result != nil {
		return result, nil
	}

	order := reuse
	if order == nil {
		created, createErr := s.createOrderLocked(ctx, item, provider, amount, input, now, quote)
		if createErr != nil {
			return nil, createErr
		}
		order = created
	}

	charge, err := gateway.Precreate(ctx, payment.ChargeRequest{
		OrderNo: order.ProviderOrderNo, TaskID: item.ID, PayerID: input.PayerID,
		AmountFen: order.AmountFen, Subject: paymentSubject(item),
		ExpiresAt: derefTime(order.ExpiresAt, now.Add(s.expiry)),
	})
	if err != nil {
		if _, markErr := s.orders.MarkPaymentFailed(ctx, order.ID, paymentFailure(err)); markErr != nil {
			log.Printf("warning: mark payment %s failed: %v", order.ID, markErr)
		}
		if releaseErr := s.releaseCouponAndClear(ctx, order); releaseErr != nil {
			log.Printf("warning: release coupon for failed payment %s: %v", order.ID, releaseErr)
		}
		return nil, fmt.Errorf("%w: 创建支付失败: %v", domain.ErrUnavailable, err)
	}
	expiresAt := charge.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = derefTime(order.ExpiresAt, now.Add(s.expiry))
	}
	if err := s.orders.SaveChargePayload(ctx, order.ID, charge.QRCode, charge.PayURL, expiresAt); err != nil {
		return nil, err
	}
	order.PayPayload, order.PayURL = charge.QRCode, charge.PayURL
	order.ExpiresAt = &expiresAt
	return &ChargeResult{Payment: order, QRCode: charge.QRCode, PayURL: charge.PayURL, ExpiresAt: &expiresAt}, nil
}

// existingCharge returns either a reusable pending order or a finished result.
// One live order per task keeps double clicks from creating two QR codes.
func (s *PaymentService) existingCharge(ctx context.Context, taskID, provider string, amount int64, couponClaimID string, now time.Time, gateway payment.Gateway) (*payment.PaymentOrder, *ChargeResult, error) {
	existing, err := s.orders.PaymentOrderByTask(ctx, taskID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	switch existing.Status {
	case payment.PaymentPaid, payment.PaymentRefundPending:
		return nil, &ChargeResult{
			Payment: existing, QRCode: existing.PayPayload, PayURL: existing.PayURL,
			ExpiresAt: existing.ExpiresAt, AlreadyPaid: true,
		}, nil
	case payment.PaymentRefundFailed:
		// The user's money is still at the platform. Creating a second charge
		// here would make them pay twice, so this needs manual resolution.
		return nil, nil, fmt.Errorf("%w: 原支付退款失败，请先联系平台处理", domain.ErrConflict)
	case payment.PaymentPending:
		if existing.AmountFen != amount || existing.Provider != provider || existing.CouponClaimID != couponClaimID {
			if err := s.closeProviderOrder(ctx, gateway, existing); err != nil {
				return nil, nil, err
			}
			return s.afterClosedCharge(ctx, existing)
		}
		if existing.ExpiresAt != nil && !existing.ExpiresAt.After(now) {
			if err := s.closeProviderOrder(ctx, gateway, existing); err != nil {
				return nil, nil, err
			}
			return s.afterClosedCharge(ctx, existing)
		}
		if existing.PayPayload != "" {
			return nil, &ChargeResult{Payment: existing, QRCode: existing.PayPayload, PayURL: existing.PayURL, ExpiresAt: existing.ExpiresAt}, nil
		}
		return existing, nil, nil
	default:
		return nil, nil, nil
	}
}

// closeProviderOrder closes the trade at the provider before closing it
// locally. If the provider cannot confirm the close, the caller must not create
// a second QR code: the old code may still be payable.
func (s *PaymentService) closeProviderOrder(ctx context.Context, gateway payment.Gateway, order *payment.PaymentOrder) error {
	if closer, ok := gateway.(payment.Closer); ok {
		if err := closer.Close(ctx, order.ProviderOrderNo); err != nil {
			return fmt.Errorf("%w: 关闭原支付单失败，请稍后重试: %v", domain.ErrUnavailable, err)
		}
	}
	return s.closeLocalAndRelease(ctx, order)
}

// closeLocalAndRelease only releases the coupon after the local order is
// confirmed CLOSED. Closing races with a provider payment success: when the CAS
// reports a conflict, the absolute source of truth is the reloaded local state.
// A PAID order must never release the claim.
func (s *PaymentService) closeLocalAndRelease(ctx context.Context, order *payment.PaymentOrder) error {
	closed, err := s.orders.ClosePaymentOrder(ctx, order.ID)
	if err != nil {
		if !errors.Is(err, domain.ErrConflict) {
			return err
		}
		current, loadErr := s.orders.PaymentOrder(ctx, order.ID)
		if loadErr != nil {
			return loadErr
		}
		switch current.Status {
		case payment.PaymentClosed, payment.PaymentFailed:
			return s.releaseCouponAndClear(ctx, current)
		case payment.PaymentRefunded:
			return s.completeRefund(ctx, current)
		case payment.PaymentPaid, payment.PaymentRefundPending, payment.PaymentRefundFailed:
			// The provider won the close race. Keep the claim locked/used; the
			// paid or refunded path owns any later release.
			return nil
		default:
			return err
		}
	}
	return s.releaseCouponAndClear(ctx, closed)
}

// afterClosedCharge re-reads the order because a callback may have won the
// race while the provider close was in flight. A paid order must be returned as
// already paid instead of creating a second charge.
func (s *PaymentService) afterClosedCharge(ctx context.Context, previous *payment.PaymentOrder) (*payment.PaymentOrder, *ChargeResult, error) {
	current, err := s.orders.PaymentOrder(ctx, previous.ID)
	if err != nil {
		return nil, nil, err
	}
	switch current.Status {
	case payment.PaymentPaid, payment.PaymentRefundPending:
		return nil, &ChargeResult{
			Payment: current, QRCode: current.PayPayload, PayURL: current.PayURL,
			ExpiresAt: current.ExpiresAt, AlreadyPaid: true,
		}, nil
	default:
		return nil, nil, nil
	}
}

// createChargeLockKey 的粒度是 (payer, task)：同一付款人对同一任务重复点才互斥，
// 不同用户、不同任务之间完全不打扰。
func createChargeLockKey(payerID, taskID string) string {
	return "pay:create:lock:" + taskID + ":" + payerID
}

// createOrderLocked 在按 (payer, task) 粒度的互斥下完成“锁券 + 建单”。
//
// 这把锁不保证“同一任务只有一张活跃支付单”——那是 payment_orders.active_task_id
// 唯一索引的职责。锁的作用只是把同一用户对同一任务的并发点击排在数据库前面，
// 减少唯一键冲突导致的事务回滚与错误响应。
//
// 实现用 MySQL 租约而不是 Redis：Payment 至今没有 Redis 依赖，为了一次冲突回滚
// 引入新存储并不划算。同一个 lock.With 模板，换个实现即可。
func (s *PaymentService) createOrderLocked(ctx context.Context, item *TaskView, provider string, amount int64, input CreateChargeInput, now time.Time, quote *CouponQuote) (*payment.PaymentOrder, error) {
	var order *payment.PaymentOrder
	err := lock.With(ctx, s.locker, createChargeLockKey(input.PayerID, item.ID), s.lockTTL, s.lockWait,
		func(ctx context.Context) error {
			locked := quote
			current := amount
			if locked != nil {
				// 只有在确定要建新单时才锁券，避免复用时白白占用。
				verified, lockErr := s.coupons.LockForTask(ctx, input.PayerID, locked.ClaimID, item.ID)
				if lockErr != nil {
					return lockErr
				}
				locked = verified
				current = verified.PayableAmountFen
			}
			created, createErr := s.newOrder(ctx, item, provider, current, input.IdempotencyKey, now, locked)
			if createErr != nil {
				if locked != nil {
					if releaseErr := s.releaseCoupon(ctx, locked.ClaimID, item.ID); releaseErr != nil {
						log.Printf("warning: release coupon %s after order failure: %v", locked.ClaimID, releaseErr)
					}
				}
				return createErr
			}
			order = created
			return nil
		})
	if err != nil {
		if errors.Is(err, lock.ErrBusy) {
			// 并发点击时前一个请求可能刚刚建好单，回读一次：用户应当拿到同一张
			// 支付单，而不是一条“正在创建”的错误。只有确实还在建才提示重试。
			if current, loadErr := s.orders.PaymentOrderByTask(ctx, item.ID); loadErr == nil &&
				current.Status == payment.PaymentPending {
				return current, nil
			}
			return nil, fmt.Errorf("%w: 支付单正在创建，请稍后重试", domain.ErrConflict)
		}
		return nil, err
	}
	return order, nil
}

func (s *PaymentService) newOrder(ctx context.Context, item *TaskView, provider string, amount int64, idempotencyKey string, now time.Time, quote *CouponQuote) (*payment.PaymentOrder, error) {
	id, err := payment.NewID()
	if err != nil {
		return nil, err
	}
	providerOrderNo, err := payment.NewProviderOrderNo("CF")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		idempotencyKey, err = payment.NewProviderOrderNo("IK")
		if err != nil {
			return nil, err
		}
	}
	if len(idempotencyKey) > 128 {
		return nil, fmt.Errorf("%w: idempotency key is too long", domain.ErrInvalidRequest)
	}
	expiresAt := now.Add(s.expiry)
	original := amount
	var claimID, couponTitle string
	var discount int64
	if quote != nil {
		original, discount = quote.OriginalAmountFen, quote.DiscountFen
		claimID, couponTitle = quote.ClaimID, quote.CouponTitle
	}
	return s.orders.CreatePaymentOrder(ctx, payment.PaymentOrder{
		ID: id, TaskID: item.ID, PayerID: item.CreatedBy, AmountFen: amount,
		OriginalAmountFen: original, DiscountFen: discount,
		CouponClaimID: claimID, CouponTitle: couponTitle,
		Currency: payment.CurrencyCNY, Status: payment.PaymentPending, Provider: provider,
		ProviderOrderNo: providerOrderNo, IdempotencyKey: idempotencyKey, ExpiresAt: &expiresAt,
	})
}

func quoteClaimID(quote *CouponQuote) string {
	if quote == nil {
		return ""
	}
	return quote.ClaimID
}

// Coupon redemption is deliberately best-effort: the payment provider is the
// source of truth for money, so a coupon write failure must never mark an
// actually-paid order as unpaid. Reconciliation can retry the claim later.
func (s *PaymentService) noteCouponUsed(ctx context.Context, order *payment.PaymentOrder) {
	if s.coupons == nil || order == nil || strings.TrimSpace(order.CouponClaimID) == "" {
		return
	}
	if err := s.coupons.MarkUsed(ctx, order.PayerID, order.CouponClaimID, order.TaskID, order.ID, order.DiscountFen); err != nil {
		log.Printf("warning: mark coupon %s used for payment %s: %v", order.CouponClaimID, order.ID, err)
	}
}

func (s *PaymentService) releaseCoupon(ctx context.Context, claimID, taskID string) error {
	if s.coupons == nil || strings.TrimSpace(claimID) == "" {
		return nil
	}
	if err := s.coupons.Release(ctx, claimID, taskID); err != nil {
		return fmt.Errorf("release coupon %s for task %s: %w", claimID, taskID, err)
	}
	return nil
}

// releaseCouponAndClear makes the local coupon_claim_id snapshot a retry handle,
// not a permanent record of coupon ownership. Money/audit facts stay on the
// payment order (discount_fen/provider_order_no); Promotion remains the sole
// owner of the claim lifecycle. Clearing is best-effort because a failed clear
// only leaves the reconciliation scan one extra idempotent release to retry.
func (s *PaymentService) releaseCouponAndClear(ctx context.Context, order *payment.PaymentOrder) error {
	if order == nil {
		return nil
	}
	if err := s.releaseCoupon(ctx, order.CouponClaimID, order.TaskID); err != nil {
		return err
	}
	if strings.TrimSpace(order.CouponClaimID) == "" {
		return nil
	}
	if err := s.orders.ClearCouponClaim(ctx, order.ID); err != nil {
		log.Printf("warning: clear released coupon snapshot on payment %s: %v", order.ID, err)
	}
	return nil
}

// completeRefund is the single transition to REFUNDED. Every callback, sync and
// reconciliation path uses it so the claim is released no matter which route
// observed the refund first. Release is idempotent, and a conflict is re-read:
// REFUNDED means the money is back and only the coupon cleanup may remain.
func (s *PaymentService) completeRefund(ctx context.Context, order *payment.PaymentOrder) error {
	refunded, err := s.orders.MarkPaymentRefunded(ctx, order.ID)
	if err != nil {
		if !errors.Is(err, domain.ErrConflict) {
			return err
		}
		current, loadErr := s.orders.PaymentOrder(ctx, order.ID)
		if loadErr != nil {
			return loadErr
		}
		if current.Status != payment.PaymentRefunded {
			return err
		}
		refunded = current
	}
	return s.releaseCouponAndClear(ctx, refunded)
}

func paymentSubject(item *TaskView) string {
	title := strings.TrimSpace(item.Title)
	if title == "" {
		return "CityFlow 配送服务"
	}
	return truncateRunes("CityFlow 配送服务 · "+title, 120)
}

func paymentFailure(err error) string {
	message := strings.TrimSpace(err.Error())
	if len([]rune(message)) > 250 {
		return string([]rune(message)[:250])
	}
	return message
}
