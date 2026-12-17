package paymentservice

import (
	"context"
	"errors"
	"testing"
	"time"

	"cityflow/app/payment/domain/payment"
	"cityflow/internal/common/domain"
)

// 关单之后渠道才扣款成功：这是过去最严重的一条漏路径。
// MarkPaymentPaid 只认 PENDING，回调会被当成 state_conflict 丢掉；
// 对账又只扫 PENDING，于是钱收了、订单还是关闭的，没有任何人会发现。
func TestLatePaymentAfterCloseIsRefunded(t *testing.T) {
	ctx := context.Background()
	store, payments, _ := newPaymentTestService(t)
	item := createQuotedTask(t, store, 800)
	charge, err := payments.CreateCharge(ctx, CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClosePaymentOrder(ctx, charge.Payment.ID); err != nil {
		t.Fatalf("close payment: %v", err)
	}
	closed, err := store.PaymentOrder(ctx, charge.Payment.ID)
	if err != nil || closed.Status != payment.PaymentClosed {
		t.Fatalf("order should be closed: status=%v err=%v", closed, err)
	}

	if err := payments.handleLatePayment(ctx, closed, "TRADE-LATE", time.Now().UTC()); err != nil {
		t.Fatalf("handle late payment: %v", err)
	}

	final, err := store.PaymentOrder(ctx, charge.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != payment.PaymentRefunded {
		t.Fatalf("late payment should end REFUNDED, got %s", final.Status)
	}
	if final.PaidAt == nil {
		t.Fatal("late payment must record paid_at for audit")
	}
	if final.RefundReason == "" {
		t.Fatal("late payment must record a refund reason")
	}
}

// 只有 CLOSED 才是关单竞态。正常订单收到“扣款成功”必须交给 MarkPaymentPaid，
// 不能被这条补偿路径改写状态。
func TestLatePaymentRejectsOrderThatIsNotClosed(t *testing.T) {
	ctx := context.Background()
	store, payments, _ := newPaymentTestService(t)
	item := createQuotedTask(t, store, 500)
	charge, err := payments.CreateCharge(ctx, CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = payments.handleLatePayment(ctx, charge.Payment, "TRADE-X", time.Now().UTC())
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected ErrConflict for a non-closed order, got %v", err)
	}
	final, err := store.PaymentOrder(ctx, charge.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != payment.PaymentPending {
		t.Fatalf("a rejected late payment must not change status, got %s", final.Status)
	}
}

func TestClosedPaymentCanEnterRefundPath(t *testing.T) {
	if !payment.CanTransitionPayment(payment.PaymentClosed, payment.PaymentRefundPending) {
		t.Fatal("closed payment must be able to enter the refund path")
	}
	if !payment.CanTransitionPayment(payment.PaymentClosed, payment.PaymentRefunded) {
		t.Fatal("closed payment must be able to finish as refunded")
	}
	// 仍然不允许回到 PAID：券已经释放，再交付服务就是超发。
	if payment.CanTransitionPayment(payment.PaymentClosed, payment.PaymentPaid) {
		t.Fatal("closed payment must never move back to PAID")
	}
}
