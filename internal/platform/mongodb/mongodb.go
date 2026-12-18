// Package mongodb 打开服务自有的 MongoDB 连接。
//
// Discovery 用它存本地地图空间数据和商家地图投影，Tracking 用它存骑手历史
// 轨迹。两个服务共用一个集群，但各自只传自己的数据库名和账号，这里既不
// 建库也不跨库访问。
package mongodb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	defaultConnectTimeout = 5 * time.Second
	defaultMaxPoolSize    = 20
)

// Config 是单个服务连接自己 MongoDB 数据库所需的参数。
type Config struct {
	URI                    string
	Database               string
	ConnectTimeout         time.Duration
	ServerSelectionTimeout time.Duration
	MaxPoolSize            uint64
}

// DB 持有一个已 ping 通过的客户端和它锁定的数据库。
type DB struct {
	client   *mongo.Client
	database *mongo.Database
}

// Open 建立连接并做一次带超时的 ping，失败时不会留下半开的连接池。
func Open(ctx context.Context, cfg Config) (*DB, error) {
	uri := strings.TrimSpace(cfg.URI)
	databaseName := strings.TrimSpace(cfg.Database)
	if uri == "" {
		return nil, fmt.Errorf("mongo URI is empty")
	}
	if databaseName == "" {
		return nil, fmt.Errorf("mongo database name is empty")
	}
	connectTimeout := cfg.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}
	selectionTimeout := cfg.ServerSelectionTimeout
	if selectionTimeout <= 0 {
		selectionTimeout = connectTimeout
	}
	poolSize := cfg.MaxPoolSize
	if poolSize == 0 {
		poolSize = defaultMaxPoolSize
	}
	client, err := mongo.Connect(options.Client().
		ApplyURI(uri).
		SetConnectTimeout(connectTimeout).
		SetServerSelectionTimeout(selectionTimeout).
		SetMaxPoolSize(poolSize))
	if err != nil {
		return nil, fmt.Errorf("connect mongo: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, selectionTimeout)
	defer cancel()
	if err := client.Ping(pingCtx, readpref.Primary()); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("ping mongo: %w", err)
	}
	return &DB{client: client, database: client.Database(databaseName)}, nil
}

func (d *DB) Client() *mongo.Client {
	if d == nil {
		return nil
	}
	return d.client
}

func (d *DB) Database() *mongo.Database {
	if d == nil {
		return nil
	}
	return d.database
}

// Ping 供服务健康检查使用，区分 Mongo 不可用与 MySQL 不可用。
func (d *DB) Ping(ctx context.Context) error {
	if d == nil || d.client == nil {
		return fmt.Errorf("mongo is not configured")
	}
	return d.client.Ping(ctx, readpref.Primary())
}

// Close 断开客户端；调用方传入的 ctx 决定清理等待上限。
func (d *DB) Close(ctx context.Context) error {
	if d == nil || d.client == nil {
		return nil
	}
	return d.client.Disconnect(ctx)
}
