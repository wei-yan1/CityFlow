// Command claimcheck exercises the coupon claim path against a running
// Promotion RPC server. It exists to verify the local concurrency behaviour:
// the (user, coupon) lock, the idempotency key and the per-user limit.
//
//	go run ./tools/claimcheck -coupon <id> -c 20
//	go run ./tools/claimcheck -coupon <id> -c 20 -idem shared-key
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	promotionclient "cityflow/app/promotion/cmd/rpc/promotionclient"
	"cityflow/internal/common/auth"
	"cityflow/internal/security"

	"github.com/joho/godotenv"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8098", "promotion rpc endpoint")
	couponID := flag.String("coupon", "", "coupon id to claim")
	userID := flag.String("user", "", "user id; defaults to a generated one")
	concurrency := flag.Int("c", 20, "concurrent claim attempts")
	sharedIdempotency := flag.String("idem", "", "shared Idempotency-Key; empty means a unique key per attempt")
	flag.Parse()

	if *couponID == "" {
		log.Fatal("-coupon is required")
	}
	user := *userID
	generatedUser := user == ""
	if generatedUser {
		user = fmt.Sprintf("lock-probe-%d", time.Now().UnixNano())
	}
	_ = godotenv.Load(".env")
	secret := []byte(os.Getenv("CITYFLOW_JWT_SECRET"))
	if len(secret) == 0 {
		log.Fatal("CITYFLOW_JWT_SECRET is not set")
	}
	token, _, err := security.SignJWT(user, "", auth.RoleUser, secret, time.Now().UTC())
	if err != nil {
		log.Fatalf("sign jwt: %v", err)
	}

	client := zrpc.MustNewClient(zrpc.RpcClientConf{Endpoints: []string{*addr}})
	promotion := promotionclient.NewPromotion(client)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		success  int
		conflict int
		pending  int
		others   []string
		observed = map[string]int{}
	)
	start := time.Now()
	for i := 0; i < *concurrency; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			key := *sharedIdempotency
			if key == "" {
				key = fmt.Sprintf("probe-%d", i)
			}
			ctx = metadata.AppendToOutgoingContext(ctx, "x-idempotency-key", key)

			resp, claimErr := promotion.Claim(ctx, &promotionclient.ClaimCouponReq{
				UserId: user, CouponId: *couponID,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case claimErr == nil:
				success++
				if resp.GetCoupon() != nil {
					observed[resp.GetCoupon().GetId()]++
				}
			case status.Code(claimErr) == codes.FailedPrecondition:
				conflict++
			case status.Code(claimErr) == codes.Aborted:
				pending++
			default:
				others = append(others, claimErr.Error())
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	mine, mineErr := promotion.ListMine(ctx, &promotionclient.ListMineReq{UserId: user, Limit: 100})

	fmt.Printf("user=%s coupon=%s attempts=%d elapsed=%s\n", user, *couponID, *concurrency, elapsed.Round(time.Millisecond))
	fmt.Printf("success=%d conflict=%d pending=%d other=%d\n", success, conflict, pending, len(others))
	if len(observed) > 0 {
		ids := make([]string, 0, len(observed))
		for id := range observed {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Printf("distinct claim ids=%d\n", len(ids))
		for _, id := range ids {
			fmt.Printf("  %s x%d\n", id, observed[id])
		}
	}
	if mineErr != nil {
		fmt.Printf("list mine failed: %v\n", mineErr)
	} else {
		fmt.Printf("persisted claims=%d\n", len(mine.GetCoupons()))
		for _, item := range mine.GetCoupons() {
			fmt.Printf("  claim=%s claim_no=%d status=%s\n", item.GetId(), item.GetClaimNo(), item.GetStatus())
		}
	}
	for _, line := range others {
		fmt.Printf("unexpected: %s\n", line)
	}
	if generatedUser {
		fmt.Printf("\nrerun this probe with: -user %s\n", user)
	}
}
