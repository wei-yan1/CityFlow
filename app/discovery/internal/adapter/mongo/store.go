// Package mongo 是 Discovery 的 MongoDB 适配器：本地地图空间数据
// （map_pois / map_roads / map_admin_areas）和商家地图投影（merchant_geo）。
//
// 商家资料与评价的权威存储仍在 Discovery 的 MySQL；MongoDB 只保存地图查询
// 需要的读模型，投影可以由 merchantgeorebuild 从 MySQL 重建。
package mongo

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	platformmongo "cityflow/internal/platform/mongodb"
)

// Store 持有 Discovery 自己的 MongoDB 连接（默认库名 cityflow_discovery）。
type Store struct {
	db *platformmongo.DB
}

// Open 连接数据库、初始化集合校验器和索引；任何一步失败都关闭连接。
func Open(ctx context.Context, cfg platformmongo.Config) (*Store, error) {
	db, err := platformmongo.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	schemaCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := EnsureSchema(schemaCtx, db.Database()); err != nil {
		_ = db.Close(context.Background())
		return nil, fmt.Errorf("initialize discovery mongo schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close(ctx)
}

func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("discovery mongo is not configured")
	}
	return s.db.Ping(ctx)
}

func (s *Store) Database() *mongo.Database {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Database()
}
