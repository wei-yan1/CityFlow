package authn

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"google.golang.org/grpc"
)

type paymentWorkerKey struct{}

func PaymentWorkerToken(secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("cityflow/payment-worker/task-list/v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func IsPaymentWorker(ctx context.Context) bool {
	allowed, _ := ctx.Value(paymentWorkerKey{}).(bool)
	return allowed
}

// PaymentWorkerAuth preserves normal user authentication on all other calls.
// The worker token is scoped to read-only Task inspection and the single
// Promotion Release compensation method. Payment may never claim or mutate a
// task through this identity, and every other RPC still requires user auth.
func PaymentWorkerAuth(secret []byte, next grpc.UnaryServerInterceptor, methods ...string) grpc.UnaryServerInterceptor {
	expected := []byte(PaymentWorkerToken(secret))
	allowed := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		allowed[method] = struct{}{}
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if _, ok := allowed[info.FullMethod]; ok {
			if token, ok := BearerFromMetadata(ctx); ok && hmac.Equal([]byte(token), expected) {
				return handler(context.WithValue(ctx, paymentWorkerKey{}, true), req)
			}
		}
		return next(ctx, req, info, handler)
	}
}
