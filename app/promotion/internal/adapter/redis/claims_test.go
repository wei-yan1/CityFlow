package promotionredis_test

import (
	"context"
	"testing"
	"time"

	promotionredis "cityflow/app/promotion/internal/adapter/redis"
	"cityflow/app/promotion/internal/domain/coupon"
)

// Complete 必须与 Release 争夺同一个 pending 状态。
// 覆盖写会让“库存已经加回去、claim 又标记成功”同时成立，等于凭空多发一张券。
func TestCompleteDoesNotOverwriteReleasedReservation(t *testing.T) {
	ctx := context.Background()
	client := testRedis(t)
	suffix := time.Now().Format("150405.000000")
	cache := promotionredis.New(client)
	stream := promotionredis.NewClaimStream(client,
		"test:claim:stream:"+suffix, "test:claim:group:"+suffix, time.Hour)

	couponID := "coupon-" + suffix
	userID := "user-" + suffix
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	end := now.Add(time.Hour)
	t.Cleanup(func() {
		_ = client.Del(ctx, cache.Key(couponID)).Err()
		_ = client.Del(ctx, "prs:user:coupon:"+couponID).Err()
		_ = client.Del(ctx, stream.Stream()).Err()
	})

	item := &coupon.Coupon{
		ID: couponID, Status: coupon.StatusActive, TotalQuantity: 5, ClaimedCount: 0,
		PerUserLimit: 1, StartsAt: &start, EndsAt: &end,
	}
	if err := cache.Warm(ctx, item); err != nil {
		t.Fatalf("warm: %v", err)
	}

	reservation, err := stream.Reserve(ctx, userID, couponID, "idem-"+suffix, "claim-"+suffix, now)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if reservation.Status != "ok" {
		t.Fatalf("reserve status = %q, want ok", reservation.Status)
	}
	if err := stream.Release(ctx, reservation, "soldout"); err != nil {
		t.Fatalf("release: %v", err)
	}

	applied, err := stream.Complete(ctx, reservation, "claim-"+suffix, "ok", "")
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if applied {
		t.Fatal("complete must not overwrite a reservation that was already released")
	}
	current, found, err := stream.Result(ctx, userID, couponID, "idem-"+suffix)
	if err != nil || !found {
		t.Fatalf("result: found=%v err=%v", found, err)
	}
	if current.Status != "failed" {
		t.Fatalf("status = %q, want failed", current.Status)
	}
}

// 限领计数的生命周期必须跟随活动周期。
// 复用幂等结果的 24h 会让跨天活动每过一天就能再领一轮，限领形同虚设。
func TestReserveUsesCampaignWindowForUserLimitTTL(t *testing.T) {
	ctx := context.Background()
	client := testRedis(t)
	suffix := time.Now().Format("150405.000000")
	cache := promotionredis.New(client)
	stream := promotionredis.NewClaimStream(client,
		"test:claim:stream:"+suffix, "test:claim:group:"+suffix, time.Hour)

	couponID := "coupon-ttl-" + suffix
	userID := "user-ttl-" + suffix
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	// 活动还剩 1 小时，限领计数的 TTL 应该是 1h + 1h 缓冲，而不是默认的 1h。
	end := now.Add(time.Hour)
	t.Cleanup(func() {
		_ = client.Del(ctx, cache.Key(couponID)).Err()
		_ = client.Del(ctx, "prs:user:coupon:"+couponID).Err()
		_ = client.Del(ctx, stream.Stream()).Err()
	})

	item := &coupon.Coupon{
		ID: couponID, Status: coupon.StatusActive, TotalQuantity: 5, ClaimedCount: 0,
		PerUserLimit: 2, StartsAt: &start, EndsAt: &end,
	}
	if err := cache.Warm(ctx, item); err != nil {
		t.Fatalf("warm: %v", err)
	}
	reservation, err := stream.Reserve(ctx, userID, couponID, "idem-ttl-"+suffix, "claim-ttl-"+suffix, now)
	if err != nil || reservation.Status != "ok" {
		t.Fatalf("reserve: status=%q err=%v", reservation.Status, err)
	}

	ttl, err := client.PTTL(ctx, "prs:user:coupon:"+couponID).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("limit counter has no ttl: %v", ttl)
	}
	if ttl < 90*time.Minute || ttl > 2*time.Hour+10*time.Second {
		t.Fatalf("limit counter ttl = %v, want ~2h derived from campaign end", ttl)
	}
}
