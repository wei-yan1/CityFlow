package paymentservice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"cityflow/app/payment/domain/payment"
	"cityflow/internal/common/auth"
	"cityflow/internal/common/domain"
)

// latePaymentRefundReason 是关单竞态的退款原因，会被写进订单和对账日志。
const latePaymentRefundReason = "订单已关闭但渠道扣款成功，自动原路退回"

// SimulatePaid is the mock-only shortcut. It is refused unless the order was
// created by the mock gateway and the deployment explicitly allows it.
func (s *PaymentService) SimulatePaid(ctx context.Context, orderID, payerID string) (*payment.PaymentOrder, error) {
	if !s.allowMockPay {
		return nil, domain.ErrForbidden
	}
	order, err := s.orders.PaymentOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order.Provider != payment.ProviderMock {
		return nil, fmt.Errorf("%w: only mock payments can be simulated", domain.ErrForbidden)
	}
	if order.PayerID != payerID {
		return nil, domain.ErrForbidden
	}
	paidAt := s.now()
	paid, err := s.orders.MarkPaymentPaid(ctx, order.ID, "MOCK-"+order.ID, paidAt)
	if err != nil {
		if !errors.Is(err, domain.ErrConflict) {
			return nil, err
		}
		// 关单之后才收到扣款成功：与真实回调走同一条自动退款路径，
		// 不能把订单改回 PAID——券已经释放，再交付服务就是超发。
		if lateErr := s.handleLatePayment(ctx, order, "MOCK-"+order.ID, paidAt); lateErr != nil {
			return nil, lateErr
		}
		return s.orders.PaymentOrder(ctx, order.ID)
	}
	s.noteCouponUsed(ctx, paid)
	return paid, nil
}

// SyncPayment actively queries the provider; webhooks can be delayed or lost,
// so the client and the reconciliation job both need this path.
func (s *PaymentService) SyncPayment(ctx context.Context, orderID, actorID, role string) (*payment.PaymentOrder, error) {
	order, err := s.orders.PaymentOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if role != auth.RoleAdmin && order.PayerID != actorID {
		return nil, domain.ErrForbidden
	}
	gateway, err := s.gateway(order.Provider)
	if err != nil {
		return nil, err
	}
	state, err := gateway.Query(ctx, order.ProviderOrderNo)
	if err != nil {
		return nil, fmt.Errorf("%w: 查询支付状态失败: %v", domain.ErrUnavailable, err)
	}
	switch state.Status {
	case payment.PaymentPaid:
		if state.AmountFen > 0 && state.AmountFen != order.AmountFen {
			return nil, fmt.Errorf("%w: 渠道返回金额 %d 分与支付单金额 %d 分不一致", domain.ErrConflict, state.AmountFen, order.AmountFen)
		}
		paidAt := derefTime(state.PaidAt, s.now())
		paidOrder, payErr := s.orders.MarkPaymentPaid(ctx, order.ID, state.TradeID, paidAt)
		if payErr != nil {
			if !errors.Is(payErr, domain.ErrConflict) {
				return nil, payErr
			}
			// 主动同步和回调走同一条关单竞态处理路径。
			if lateErr := s.handleLatePayment(ctx, order, state.TradeID, paidAt); lateErr != nil && !errors.Is(lateErr, domain.ErrConflict) {
				return nil, lateErr
			}
		} else {
			s.noteCouponUsed(ctx, paidOrder)
		}
	case payment.PaymentClosed:
		if err := s.closeLocalAndRelease(ctx, order); err != nil {
			return nil, err
		}
	case payment.PaymentRefunded:
		if err := s.completeRefund(ctx, order); err != nil {
			return nil, err
		}
	}
	return s.orders.PaymentOrder(ctx, order.ID)
}

func (s *PaymentService) Refund(ctx context.Context, orderID, actorID, role, reason string) (*payment.PaymentOrder, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "退款"
	}
	reason = truncateRunes(reason, 255)
	order, err := s.orders.PaymentOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if role != auth.RoleAdmin && order.PayerID != actorID {
		return nil, domain.ErrForbidden
	}
	if order.Status == payment.PaymentRefunded {
		if err := s.completeRefund(ctx, order); err != nil {
			return nil, err
		}
		return s.orders.PaymentOrder(ctx, order.ID)
	}
	switch order.Status {
	case payment.PaymentPaid, payment.PaymentRefundPending, payment.PaymentRefundFailed:
	default:
		return nil, fmt.Errorf("%w: 只有已支付的支付单可以退款", domain.ErrConflict)
	}
	if settlement, err := s.orders.SettlementByTask(ctx, order.TaskID); err == nil {
		switch settlement.Status {
		case payment.SettlementProcessing, payment.SettlementPaid, payment.SettlementUnknown:
			return nil, fmt.Errorf("%w: 骑手结算已开始或状态待核对，请先联系平台处理", domain.ErrConflict)
		case payment.SettlementPending:
			// Payout has not been claimed yet. Cancel it with a compare-and-set
			// first; if the worker has already claimed it, the refund is refused
			// rather than paying the rider and refunding the user twice.
			if _, err := s.orders.CancelPendingSettlement(ctx, settlement.ID, "退款前取消结算"); err != nil {
				if errors.Is(err, domain.ErrConflict) {
					return nil, fmt.Errorf("%w: 骑手结算已开始，请先联系平台处理", domain.ErrConflict)
				}
				return nil, err
			}
		}
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	gateway, err := s.gateway(order.Provider)
	if err != nil {
		return nil, err
	}
	if _, err := s.orders.MarkPaymentRefundPending(ctx, order.ID, reason); err != nil && !errors.Is(err, domain.ErrConflict) {
		return nil, err
	}
	refund, err := gateway.Refund(ctx, payment.RefundRequest{
		OrderNo: order.ProviderOrderNo, RefundNo: refundNumber(order),
		TradeID: order.ProviderTradeID, AmountFen: order.AmountFen, Reason: reason,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: 退款失败: %v", domain.ErrUnavailable, err)
	}
	switch refund.Status {
	case payment.PaymentRefunded:
		if err := s.completeRefund(ctx, order); err != nil {
			return nil, err
		}
	case payment.PaymentRefundFailed:
		reason := firstNonEmptyText(refund.FailReason, "provider rejected the refund")
		if _, err := s.orders.MarkPaymentRefundFailed(ctx, order.ID, truncateRunes(reason, 250)); err != nil && !errors.Is(err, domain.ErrConflict) {
			return nil, err
		}
	}
	return s.orders.PaymentOrder(ctx, order.ID)
}

// handleLatePayment 处理“本地已关单、渠道却扣款成功”的竞态。
//
// 关单时券已经释放、任务可能已经取消，这笔钱不可能再换来服务，所以不能把订单
// 改回 PAID，只能落成 REFUND_PENDING 并立刻发起原路退款。回调和对账补扫都走
// 这一个入口，保证两条路径的行为一致。
func (s *PaymentService) handleLatePayment(ctx context.Context, order *payment.PaymentOrder, tradeID string, paidAt time.Time) error {
	if order == nil {
		return nil
	}
	current, err := s.orders.PaymentOrder(ctx, order.ID)
	if err != nil {
		return err
	}
	if current.Status != payment.PaymentClosed {
		return fmt.Errorf("%w: payment is %s, cannot accept a late payment", domain.ErrConflict, current.Status)
	}
	updated, err := s.orders.MarkPaymentPaidAfterClose(ctx, current.ID, tradeID, latePaymentRefundReason, paidAt)
	if err != nil {
		return err
	}
	return s.autoRefund(ctx, updated, latePaymentRefundReason)
}

// autoRefund 用订单付款人的身份走标准退款流程。
// 复用 Refund 而不是复制一份退款逻辑：结算互斥、状态 CAS、渠道幂等都在那里。
func (s *PaymentService) autoRefund(ctx context.Context, order *payment.PaymentOrder, reason string) error {
	if order == nil || order.ID == "" {
		return nil
	}
	if _, err := s.Refund(ctx, order.ID, order.PayerID, auth.RoleAdmin, reason); err != nil {
		return fmt.Errorf("auto refund payment %s: %w", order.ID, err)
	}
	log.Printf("payment %s was paid after close; refund submitted", order.ID)
	return nil
}

func refundNumber(order *payment.PaymentOrder) string {
	prefix := "RF-" + order.ProviderOrderNo
	if len(prefix) > 64 {
		prefix = "RF-" + order.ID
	}
	return prefix
}
