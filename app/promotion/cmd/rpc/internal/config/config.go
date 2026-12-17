package config

import (
	"cityflow/internal/platform/xxljob"

	"github.com/zeromicro/go-zero/zrpc"
)

type Config struct {
	zrpc.RpcServerConf
	DataSource  string          `json:",optional"`
	JWTSecret   string          `json:",optional"`
	RabbitMQURL string          `json:",optional"`
	XXLJob      xxljob.Settings `json:",optional"`

	RedisAddr     string `json:",optional"`
	RedisPassword string `json:",optional"`
	RedisDB       int    `json:",default=0"`

	// ClaimMode=sync 走同步 DB 事务；reserve 走 Redis 预扣 + Stream 异步落库。
	ClaimMode               string `json:",default=sync"`
	ClaimWaitMS             int    `json:",default=300"`
	ClaimBatch              int64  `json:",default=50"`
	ClaimWorkers            int    `json:",default=2"`
	ClaimStream             string `json:",default=prs:claim:stream"`
	ClaimGroup              string `json:",default=promotion-claim"`
	ClaimResultTTLSeconds   int    `json:",default=86400"`
	ClaimReclaimIdleSeconds int    `json:",default=30"`

	// 同步领券链路按 (user, coupon) 粒度加 Redis 互斥锁，只降低同一用户的
	// 并发事务冲突，正确性仍由数据库唯一键与条件 UPDATE 保证。
	ClaimLockEnabled bool `json:",default=true"`
	ClaimLockTTLMS   int  `json:",default=3000"`
	ClaimLockWaitMS  int  `json:",default=200"`
}
