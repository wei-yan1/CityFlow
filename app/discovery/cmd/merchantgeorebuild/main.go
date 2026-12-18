// Command merchantgeorebuild 从 Discovery 的 MySQL（merchant_profiles）全量
// 重建 MongoDB 的 merchant_geo 地图投影。
//
// 流程：从 MySQL 分页读取未归档商家 → 写入临时集合 merchant_geo_rebuild →
// 全部成功后用 renameCollection(dropTarget) 原子替换正式集合。重建期间
// 正式 merchant_geo 仍可正常响应地图查询，半成品不会暴露给前端。
//
// 用法（仓库根目录）：
//
//	go run ./app/discovery/cmd/merchantgeorebuild
//
// 默认从 .env 读取 DISCOVERY_DATABASE_DSN / DISCOVERY_MONGO_URI /
// DISCOVERY_MONGO_DATABASE，可用同名 flag 覆盖。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"log"
	"os"
	"strings"
	"time"

	"cityflow/app/discovery/domain/merchant"
	discoverymongo "cityflow/app/discovery/internal/adapter/mongo"
	platformmongo "cityflow/internal/platform/mongodb"
	platformmysql "cityflow/internal/platform/mysql"

	"github.com/joho/godotenv"
)

const rebuildBatchSize = 500

func main() {
	mysqlDSN := flag.String("mysql-dsn", "", "Discovery MySQL DSN; defaults to DISCOVERY_DATABASE_DSN")
	mongoURI := flag.String("mongo-uri", "", "MongoDB URI; defaults to DISCOVERY_MONGO_URI")
	mongoDatabase := flag.String("mongo-database", "", "MongoDB database; defaults to DISCOVERY_MONGO_DATABASE, then cityflow_discovery")
	timeout := flag.Duration("timeout", 5*time.Minute, "overall rebuild timeout")
	flag.Parse()

	_ = godotenv.Load(".env")

	dsn := firstNonEmpty(*mysqlDSN, os.Getenv("DISCOVERY_DATABASE_DSN"))
	if dsn == "" {
		log.Fatal("MySQL DSN 未配置：使用 -mysql-dsn 或 DISCOVERY_DATABASE_DSN")
	}
	uri := firstNonEmpty(*mongoURI, os.Getenv("DISCOVERY_MONGO_URI"))
	if uri == "" {
		log.Fatal("MongoDB URI 未配置：使用 -mongo-uri 或 DISCOVERY_MONGO_URI")
	}
	database := firstNonEmpty(*mongoDatabase, os.Getenv("DISCOVERY_MONGO_DATABASE"), "cityflow_discovery")

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	mysqlDB, err := platformmysql.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("连接 MySQL 失败: %v", err)
	}
	defer mysqlDB.Close()

	mongoStore, err := discoverymongo.Open(ctx, platformmongo.Config{URI: uri, Database: database})
	if err != nil {
		log.Fatalf("连接 MongoDB 失败: %v", err)
	}
	defer mongoStore.Close(context.Background())

	rows, err := mysqlDB.SQL().QueryContext(ctx, `
SELECT id, store_name, address, amap_poi_id, business_status, service_types, latitude, longitude, revision, updated_at
FROM merchant_profiles
WHERE is_archived = 0
ORDER BY id`)
	if err != nil {
		log.Fatalf("查询 merchant_profiles 失败: %v", err)
	}
	defer rows.Close()

	staging, err := discoverymongo.PrepareMerchantGeoRebuild(ctx, mongoStore.Database())
	if err != nil {
		log.Fatalf("准备重建集合失败: %v", err)
	}

	var total, skipped int
	for rows.Next() {
		var (
			id, name, address, status string
			amapPOIID                 sql.NullString
			serviceTypes              []byte
			latitude, longitude       float64
			revision                  int64
			updatedAt                 time.Time
		)
		if err := rows.Scan(&id, &name, &address, &amapPOIID, &status, &serviceTypes, &latitude, &longitude, &revision, &updatedAt); err != nil {
			log.Fatalf("读取 merchant_profiles 第 %d 行失败: %v", total+skipped+1, err)
		}
		var types []string
		if len(serviceTypes) > 0 {
			if err := json.Unmarshal(serviceTypes, &types); err != nil {
				log.Printf("商家 %s 的 service_types 无法解析，按空分类处理: %v", id, err)
			}
		}
		event := merchant.NewProjectionUpsert(merchant.Profile{
			ID:             id,
			Name:           name,
			Address:        address,
			ServiceTypes:   types,
			BusinessStatus: status,
			AMAPPOIID:      strings.TrimSpace(amapPOIID.String),
			Latitude:       latitude,
			Longitude:      longitude,
			Revision:       revision,
			UpdatedAt:      updatedAt.UTC(),
		})
		if err := discoverymongo.ReplaceProjectionDocument(ctx, staging, event); err != nil {
			// 单条坏数据（缺地址、坐标非法等）不阻断整批重建，跳过并告警。
			skipped++
			log.Printf("跳过商家 %s: %v", id, err)
			continue
		}
		total++
		if total%rebuildBatchSize == 0 {
			log.Printf("已重建 %d 个商家…", total)
		}
	}
	if err := rows.Err(); err != nil {
		log.Fatalf("遍历 merchant_profiles 失败: %v", err)
	}
	rows.Close()

	if err := discoverymongo.SwapMerchantGeoRebuild(ctx, mongoStore.Database()); err != nil {
		log.Fatalf("切换 merchant_geo 失败: %v", err)
	}
	log.Printf("merchant_geo 重建完成: 写入 %d 个商家，跳过 %d 个坏记录", total, skipped)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
