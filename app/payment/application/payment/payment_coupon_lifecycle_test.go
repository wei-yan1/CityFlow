package paymentservice

import (
	"context"
	"sync"
	"testing"

	"cityflow/app/payment/domain/payment"
)

type recordingCouponGate struct {
	mu         sync.Mutex
	releases   []string
	releaseErr error
	used       []string
	usedCalls  []couponUseCall
}

type couponUseCall struct {
	userID, claimID, taskID, paymentOrderID string
	discountFen                             int64
}

func (g *recordingCouponGate) QuoteForTask(_ context.Context, _, claimID, _ string) (*CouponQuote, error) {
	return &CouponQuote{ClaimID: claimID, CouponID: "coupon-1", CouponTitle: "测试券", OriginalAmountFen: 800, DiscountFen: 100, PayableAmountFen: 700}, nil
}

func (g *recordingCouponGate) LockForTask(_ context.Context, _, claimID, _ string) (*CouponQuote, error) {
	return g.QuoteForTask(context.Background(), "", claimID, "")
}

func (g *recordingCouponGate) MarkUsed(_ context.Context, userID, claimID, taskID, paymentOrderID string, discountFen int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.used = append(g.used, claimID)
	g.usedCalls = append(g.usedCalls, couponUseCall{userID: userID, claimID: claimID, taskID: taskID, paymentOrderID: paymentOrderID, discountFen: discountFen})
	return nil
}

func (g *recordingCouponGate) Release(_ context.Context, claimID, _ string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releases = append(g.releases, claimID)
	return g.releaseErr
}

func (g *recordingCouponGate) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.releases)
}

func TestCancelPendingPaymentClosesOrderAndReleasesCoupon(t *testing.T) {
	store, payments, _ := newPaymentTestService(t)
	gate := &recordingCouponGate{}
	payments.WithCoupons(gate)
	item := createQuotedTask(t, store, 800)

	charge, err := payments.CreateCharge(context.Background(), CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK", UserCouponID: "claim-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if charge.Payment.Status != payment.PaymentPending || charge.Payment.CouponClaimID != "claim-1" {
		t.Fatalf("unexpected pending coupon charge: %+v", charge.Payment)
	}
	if _, err := store.Cancel(context.Background(), item.ID, "user-1", "行程有变"); err != nil {
		t.Fatal(err)
	}
	if err := payments.RefundCancelledTask(context.Background(), &TaskView{ID: item.ID, Status: TaskStatusCancelled, CancelReason: "行程有变"}); err != nil {
		t.Fatal(err)
	}
	stored, err := store.PaymentOrder(context.Background(), charge.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != payment.PaymentClosed {
		t.Fatalf("cancelling an unpaid task must close the pending order, got %s", stored.Status)
	}
	if stored.CouponClaimID != "" {
		t.Fatalf("closed order must clear its released coupon snapshot, got %q", stored.CouponClaimID)
	}
	if gate.count() != 1 || gate.releases[0] != "claim-1" {
		t.Fatalf("pending cancellation must release the claim exactly once, got %v", gate.releases)
	}
}

func TestPaidCancellationRefundReleasesCoupon(t *testing.T) {
	store, payments, _ := newPaymentTestService(t)
	gate := &recordingCouponGate{}
	payments.WithCoupons(gate)
	item := createQuotedTask(t, store, 800)

	charge, err := payments.CreateCharge(context.Background(), CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK", UserCouponID: "claim-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payments.SimulatePaid(context.Background(), charge.Payment.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	if len(gate.usedCalls) != 1 {
		t.Fatalf("paid charge must write the coupon as used, got %+v", gate.usedCalls)
	}
	if call := gate.usedCalls[0]; call.userID != "user-1" || call.claimID != "claim-1" || call.taskID != item.ID || call.paymentOrderID != charge.Payment.ID || call.discountFen != 100 {
		t.Fatalf("MarkUsed must receive payer, claim, task, payment order and discount, got %+v", call)
	}
	if _, err := store.Cancel(context.Background(), item.ID, "user-1", "临时取消"); err != nil {
		t.Fatal(err)
	}
	if err := payments.RefundCancelledTask(context.Background(), &TaskView{ID: item.ID, Status: TaskStatusCancelled, CancelReason: "临时取消"}); err != nil {
		t.Fatal(err)
	}
	stored, err := store.PaymentOrder(context.Background(), charge.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != payment.PaymentRefunded {
		t.Fatalf("paid cancellation must refund the order, got %s", stored.Status)
	}
	if stored.CouponClaimID != "" {
		t.Fatalf("refunded order must clear its released coupon snapshot, got %q", stored.CouponClaimID)
	}
	if gate.count() == 0 {
		t.Fatal("a completed refund must release the coupon claim")
	}
}

func TestRefundedReplayRepairsCouponRelease(t *testing.T) {
	store, payments, _ := newPaymentTestService(t)
	gate := &recordingCouponGate{releaseErr: context.DeadlineExceeded}
	payments.WithCoupons(gate)
	item := createQuotedTask(t, store, 800)

	charge, err := payments.CreateCharge(context.Background(), CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK", UserCouponID: "claim-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payments.SimulatePaid(context.Background(), charge.Payment.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := payments.Refund(context.Background(), charge.Payment.ID, "user-1", "USER", "退款重试"); err == nil {
		t.Fatal("the first release should fail so the state is left REFUNDED with a dirty claim")
	}
	stored, err := store.PaymentOrder(context.Background(), charge.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != payment.PaymentRefunded {
		t.Fatalf("money state must still be REFUNDED after a coupon release error, got %s", stored.Status)
	}
	gate.mu.Lock()
	gate.releaseErr = nil
	gate.mu.Unlock()
	if _, err := payments.Refund(context.Background(), charge.Payment.ID, "user-1", "USER", "退款重试"); err != nil {
		t.Fatal(err)
	}
	if gate.count() < 2 {
		t.Fatalf("a refunded replay must retry coupon release, got %d attempts", gate.count())
	}
}
