package config

import (
	"cityflow/internal/platform/xxljob"

	"github.com/zeromicro/go-zero/zrpc"
)

type Config struct {
	zrpc.RpcServerConf
	DataSource                string `json:",optional"`
	JWTSecret                 string `json:",optional"`
	InternalJobToken          string `json:",optional"`
	RabbitMQURL               string `json:",optional"`
	AuthStatusCacheTTLSeconds int    `json:",default=60"`
	// InboxCacheEntries bounds the per-instance unread badge cache. The cache
	// has a one-second TTL, so capacity only needs to cover the active users of
	// a single instance.
	InboxCacheEntries int `json:",default=4096"`
	// Read messages expire sooner than unread ones; both windows are wall clock.
	InboxReadRetentionDays   int                `json:",default=90"`
	InboxUnreadRetentionDays int                `json:",default=180"`
	XXLJob                   xxljob.Settings    `json:",optional"`
	XXLJobRankLimit          int                `json:",default=10"`
	IdentityRPC              zrpc.RpcClientConf `json:",optional"`
	DiscoveryRPC             zrpc.RpcClientConf `json:",optional"`
	TrackingRPC              zrpc.RpcClientConf `json:",optional"`
	PaymentRPC               zrpc.RpcClientConf `json:",optional"`
	ReactionRPC              zrpc.RpcClientConf `json:",optional"`
}
