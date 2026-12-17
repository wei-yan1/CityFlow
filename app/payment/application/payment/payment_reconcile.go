package paymentservice

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"cityflow/app/payment/domain/payment"
	"cityflow/app/payment/repository"
	"cityflow/internal/common/domain"
)

// RunWorker runs the scalable payout loop alongside the singleton-style
// reconciliation scans. Deployments may run the payout loop on every Payment
// instance because claims use SKIP LOCKED and a lease, while electing one
// instance to run the scans.
func (s *PaymentService) RunWorker(ctx context.Context, interval time.Duration) {
	var workers sync.WaitGroup
	workers.Add(3)
	go func() {
		defer workers.Done()
		s.RunSettlementWorker(ctx, interval)
	}()
	go func() {
		defer workers.Done()
		s.RunReconciliationWorker(ctx, interval)
	}()
	go func() {
		defer workers.Done()
		s.RunInboxRecoveryWorker(ctx, interval)
	}()
	workers.Wait()
}

// RunSettlementWorker can run on multiple instances. ClaimDueSettlements
// atomically leases disjoint batches using FOR UPDATE SKIP LOCKED.
func (s *PaymentService) RunSettlementWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	if _, err := s.SettleOnce(ctx); err != nil {
		log.Printf("warning: settlement worker: %v", err)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SettleOnce(ctx); err != nil {
				log.Printf("warning: settlement worker: %v", err)
			}
		}
	}
}

// RunReconciliationWorker scans payment/refund states and repairs missed
// settlement creation. Keep this on one elected instance until each scan has
// its own row claims/leases; these scans can call external channels.
func (s *PaymentService) RunReconciliationWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.reconcile(ctx)
	s.ReconcileOnce(ctx)
	s.purgeInboxIfDue(ctx)
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ticks++
			if ticks%4 == 0 {
				s.ReconcileOnce(ctx)
				s.reconcile(ctx)
				s.purgeInboxIfDue(ctx)
			}
		}
	}
}

// purgeInboxIfDue deletes old PROCESSED inbox rows. Keeping every historical
// event makes deduplication slower and the table larger; 30 days is longer than
// any broker replay/restore window we rely on.
func (s *PaymentService) purgeInboxIfDue(ctx context.Context) {
	if s == nil || s.inbox == nil {
		return
	}
	now := s.now()
	if !s.lastInboxPurge.IsZero() && now.Sub(s.lastInboxPurge) < inboxPurgeEvery {
		return
	}
	s.lastInboxPurge = now
	total, err := s.PurgeInboxJob(ctx)
	if err != nil {
		log.Printf("warning: purge payment inbox: %v", err)
		return
	}
	if total > 0 {
		log.Printf("payment inbox purge: deleted %d processed rows older than %s", total, inboxRetention)
	}
}

// ReconcileOnce is the scheduled safety net that a webhook cannot replace:
// expiring payments are queried and closed, and refunds left in
// REFUND_PENDING are queried or retried with the same refund number.
func (s *PaymentService) ReconcileOnce(ctx context.Context) (int, int) {
	release, ok := s.acquireReconcileLock(ctx)
	if !ok {
		return 0, 0
	}
	defer release()
	now := s.now()
	s.releaseOrphanedCoupons(ctx)
	// 已关闭的订单不会出现在 PendingPayments 里，而“关单之后渠道才扣款”正是
	// 最需要发现的一类事实：回调可能丢失，本地状态也已经终态。
	checkedPayments := s.reconcileClosedPayments(ctx, now)
	payments, err := s.orders.PendingPayments(ctx, now.Add(-time.Minute), 20)
	if err != nil {
		log.Printf("warning: reconcile pending payments: %v", err)
		payments = nil
	}
	for _, order := range payments {
		checkedPayments++
		s.reconcilePayment(ctx, order, now)
	}

	refunds, err := s.orders.RefundPendingPayments(ctx, now.Add(-time.Minute), 20)
	if err != nil {
		log.Printf("warning: reconcile pending refunds: %v", err)
		refunds = nil
	}
	checkedRefunds := 0
	for _, order := range refunds {
		checkedRefunds++
		s.reconcileRefund(ctx, order)
	}

	// REFUND_FAILED is terminal for the synchronous caller but not for the
	// scheduled safety net. Retry a bounded batch after a cooldown; the provider
	// refund number is stable, so resubmission is idempotent.
	failedRefunds, err := s.orders.RefundFailedPayments(ctx, now.Add(-5*time.Minute), 20)
	if err != nil {
		log.Printf("warning: reconcile failed refunds: %v", err)
		failedRefunds = nil
	}
	for _, order := range failedRefunds {
		checkedRefunds++
		s.reconcileRefund(ctx, order)
	}
	return checkedPayments, checkedRefunds
}

// releaseOrphanedCoupons repairs the terminal state where a payment order was
// already CLOSED/REFUNDED/FAILED but the Promotion claim was not released. The
// eligibility check is Task's status, not a guessed Payment state: only a
// cancelled task can have no future charge that would legitimately reuse the
// same claim. After a successful release the local claim snapshot is cleared so
// the scan does not call Promotion forever.
func (s *PaymentService) releaseOrphanedCoupons(ctx context.Context) {
	orders, err := s.orders.CouponReleaseCandidates(ctx, 20)
	if err != nil {
		log.Printf("warning: list coupon release candidates: %v", err)
		return
	}
	for _, order := range orders {
		task, err := s.tasks.Get(ctx, order.TaskID)
		if err != nil {
			log.Printf("warning: release coupon for order %s: read task: %v", order.ID, err)
			continue
		}
		if task.Status != TaskStatusCancelled {
			continue
		}
		if order.Status == payment.PaymentRefunded {
			err = s.completeRefund(ctx, order)
		} else {
			err = s.releaseCoupon(ctx, order.CouponClaimID, order.TaskID)
		}
		if err != nil {
			log.Printf("warning: release coupon for terminal order %s: %v", order.ID, err)
			continue
		}
		if err := s.orders.ClearCouponClaim(ctx, order.ID); err != nil {
			log.Printf("warning: clear released coupon snapshot on order %s: %v", order.ID, err)
		}
	}
}

const (
	reconcileJobName = "payment.reconcile"
	// 租约必须长于一次扫描的最坏耗时，又要短到进程崩溃后能尽快被接管。
	reconcileLockTTL = 10 * time.Minute
)

// acquireReconcileLock 让对账扫描在同一时刻只跑在一个实例上。
//
// 这条扫描会调用外部支付渠道，重复执行既浪费配额，又会把真实的状态冲突淹没在
// 两份并发日志里。租约表不可用时不阻断扫描：宁可重复查询，也不能让兜底停摆。
func (s *PaymentService) acquireReconcileLock(ctx context.Context) (func(), bool) {
	if !s.reconcileMu.TryLock() {
		return nil, false
	}
	releaseLocal := func() { s.reconcileMu.Unlock() }
	locker, ok := s.orders.(repository.JobLocker)
	if !ok {
		return releaseLocal, true
	}
	acquired, err := locker.TryAcquireJobLock(ctx, reconcileJobName, s.jobOwner, reconcileLockTTL)
	if err != nil {
		log.Printf("warning: acquire reconcile job lock: %v", err)
		return releaseLocal, true
	}
	if !acquired {
		releaseLocal()
		return nil, false
	}
	return func() {
		defer releaseLocal()
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if releaseErr := locker.ReleaseJobLock(releaseCtx, reconcileJobName, s.jobOwner); releaseErr != nil {
			log.Printf("warning: release reconcile job lock: %v", releaseErr)
		}
	}, true
}

// reconcileClosedPayments 补扫“本地已关单、渠道却扣款成功”的订单。
//
// 这条路径不能只靠回调：回调可能在关单之前到达（本地 CAS 失败后返回错误，
// 渠道重试若干次后放弃），也可能整条丢失。定期主动查询是唯一可靠的兜底。
// 处理过的订单会离开 CLOSED 状态，因此不会被重复扫描。
func (s *PaymentService) reconcileClosedPayments(ctx context.Context, now time.Time) int {
	scanner, ok := s.orders.(repository.ClosedPaymentScanner)
	if !ok {
		return 0
	}
	orders, err := scanner.ClosedPayments(ctx, now.Add(-closedPaymentWindow), closedPaymentScanBatch)
	if err != nil {
		log.Printf("warning: list closed payments: %v", err)
		return 0
	}
	for _, order := range orders {
		s.reconcileClosedPayment(ctx, order, now)
	}
	return len(orders)
}

func (s *PaymentService) reconcileClosedPayment(ctx context.Context, order *payment.PaymentOrder, now time.Time) {
	gateway, err := s.gateway(order.Provider)
	if err != nil {
		// 渠道未配置的订单没有可查询的远端事实，等配置补齐后再扫。
		return
	}
	state, err := gateway.Query(ctx, order.ProviderOrderNo)
	if err != nil {
		log.Printf("warning: query closed payment %s: %v", order.ID, err)
		return
	}
	if state.Status != payment.PaymentPaid {
		return
	}
	if state.AmountFen > 0 && state.AmountFen != order.AmountFen {
		log.Printf("warning: closed payment %s amount mismatch: provider=%d local=%d", order.ID, state.AmountFen, order.AmountFen)
		return
	}
	if err := s.handleLatePayment(ctx, order, state.TradeID, derefTime(state.PaidAt, now)); err != nil {
		log.Printf("warning: refund late payment %s: %v", order.ID, err)
	}
}

func (s *PaymentService) reconcilePayment(ctx context.Context, order *payment.PaymentOrder, now time.Time) {
	gateway, err := s.gateway(order.Provider)
	if err != nil {
		log.Printf("warning: reconcile payment %s: %v", order.ID, err)
		return
	}
	// A cancel event can be lost or processed before this payment row exists.
	// The pending scan is therefore a second, durable cancellation path: close
	// the provider order before releasing anything and never release a claim if
	// the close race turns out to have been paid.
	if task, taskErr := s.tasks.Get(ctx, order.TaskID); taskErr == nil && task.Status == TaskStatusCancelled {
		if err := s.closeCancelledPayment(ctx, order, firstNonEmptyText(task.CancelReason, "任务取消")); err != nil {
			log.Printf("warning: reconcile cancelled payment %s: %v", order.ID, err)
		}
		return
	} else if taskErr != nil {
		log.Printf("warning: read task %s for cancelled payment reconcile: %v", order.TaskID, taskErr)
	}
	state, err := gateway.Query(ctx, order.ProviderOrderNo)
	if err != nil {
		log.Printf("warning: query payment %s: %v", order.ID, err)
		return
	}
	switch state.Status {
	case payment.PaymentPaid:
		if state.AmountFen > 0 && state.AmountFen != order.AmountFen {
			log.Printf("warning: payment %s amount mismatch: provider=%d local=%d", order.ID, state.AmountFen, order.AmountFen)
			return
		}
		if paidOrder, payErr := s.orders.MarkPaymentPaid(ctx, order.ID, state.TradeID, derefTime(state.PaidAt, now)); payErr != nil {
			if !errors.Is(payErr, domain.ErrConflict) {
				log.Printf("warning: reconcile payment %s paid: %v", order.ID, payErr)
			}
		} else {
			s.noteCouponUsed(ctx, paidOrder)
		}
	case payment.PaymentClosed:
		if err := s.closeLocalAndRelease(ctx, order); err != nil {
			log.Printf("warning: reconcile payment %s closed: %v", order.ID, err)
		}
	case payment.PaymentRefunded:
		if err := s.completeRefund(ctx, order); err != nil {
			log.Printf("warning: reconcile payment %s refunded: %v", order.ID, err)
		}
	default:
		if order.ExpiresAt != nil && !order.ExpiresAt.After(now) {
			if err := s.closeProviderOrder(ctx, gateway, order); err != nil {
				log.Printf("warning: expire payment %s: %v", order.ID, err)
			}
		}
	}
}

func (s *PaymentService) reconcileRefund(ctx context.Context, order *payment.PaymentOrder) {
	gateway, err := s.gateway(order.Provider)
	if err != nil {
		log.Printf("warning: reconcile refund %s: %v", order.ID, err)
		return
	}
	number := refundNumber(order)
	if query, ok := gateway.(payment.RefundQuerier); ok {
		refund, err := query.QueryRefund(ctx, order.ProviderOrderNo, number)
		if err == nil {
			switch refund.Status {
			case payment.PaymentRefunded:
				if err := s.completeRefund(ctx, order); err != nil {
					log.Printf("warning: mark refunded %s: %v", order.ID, err)
				}
				return
			case payment.PaymentRefundFailed:
				reason := firstNonEmptyText(refund.FailReason, "provider reported a refund failure")
				if _, err := s.orders.MarkPaymentRefundFailed(ctx, order.ID, truncateRunes(reason, 250)); err != nil && !errors.Is(err, domain.ErrConflict) {
					log.Printf("warning: mark refund failed %s: %v", order.ID, err)
				}
				return
			case payment.PaymentRefundPending:
				return
			}
		}
	}
	// The query could not confirm a refund (some providers return "not found"
	// when the original request never reached them). Re-submitting with the
	// same refund number is idempotent at both Alipay and WeChat.
	refund, err := gateway.Refund(ctx, payment.RefundRequest{
		OrderNo: order.ProviderOrderNo, RefundNo: number,
		TradeID: order.ProviderTradeID, AmountFen: order.AmountFen, Reason: "定时退款补偿",
	})
	if err != nil {
		log.Printf("warning: retry refund %s: %v", order.ID, err)
		return
	}
	switch refund.Status {
	case payment.PaymentRefunded:
		if err := s.completeRefund(ctx, order); err != nil {
			log.Printf("warning: mark refunded %s: %v", order.ID, err)
		}
	case payment.PaymentRefundFailed:
		reason := firstNonEmptyText(refund.FailReason, "provider rejected the refund")
		if _, err := s.orders.MarkPaymentRefundFailed(ctx, order.ID, truncateRunes(reason, 250)); err != nil && !errors.Is(err, domain.ErrConflict) {
			log.Printf("warning: mark refund failed %s: %v", order.ID, err)
		}
	}
}

const (
	settlementReconcilePageSize = 200
	settlementReconcileMaxPages = 10

	// 关单之后才扣款只可能发生在关单后的短时间窗内，扫最近 24 小时足够；
	// 处理过的订单会离开 CLOSED 状态，不会被重复扫描。
	closedPaymentWindow    = 24 * time.Hour
	closedPaymentScanBatch = 20
)

func (s *PaymentService) reconcile(ctx context.Context) {
	seen := 0
	for page := 0; page < settlementReconcileMaxPages; page++ {
		items, err := s.tasks.List(ctx, TaskStatusCompleted, repository.Page{
			Limit: settlementReconcilePageSize, Offset: page * settlementReconcilePageSize,
		})
		if err != nil {
			log.Printf("warning: settlement reconcile page %d: %v", page, err)
			return
		}
		for _, item := range items {
			if _, err := s.EnsureSettlement(ctx, item); err != nil {
				log.Printf("warning: reconcile settlement for task %s: %v", item.ID, err)
			}
		}
		seen += len(items)
		if len(items) < settlementReconcilePageSize {
			return
		}
	}
	log.Printf("warning: settlement reconcile stopped after %d completed tasks; older tasks need a bounded backfill", seen)
}
