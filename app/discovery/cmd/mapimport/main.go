// Command mapimport 把 PostGIS 中的桂林 OSM 图层（guilin_poi / guilin_road /
// guilin_admin / guilin_boundary）导入 Discovery 的 MongoDB 数据库
// （map_pois / map_roads / map_admin_areas）。PostGIS 只作为离线导入源，
// Discovery 运行时不再读它。
//
// 用法（仓库根目录）：
//
//	go run ./app/discovery/cmd/mapimport \
//	  -postgis-dsn "postgres://..." -mongo-uri "mongodb://..." \
//	  -mongo-database cityflow_discovery
//
// 默认从 .env 读取 MAP_POSTGIS_DSN / DISCOVERY_MONGO_URI /
// DISCOVERY_MONGO_DATABASE；PostGIS DSN 也可以来自 configs/map.local.json
// 的 postgis_dsn。每批数据带一个 source_version（默认当前 UTC 时间），
// 导入完成后旧版本批次的多余文档会被清理。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	discoverymongo "cityflow/app/discovery/internal/adapter/mongo"
	platformmongo "cityflow/internal/platform/mongodb"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
)

// adcodeByName 是桂林各区县的官方行政区划代码。OSM 只有名称没有代码，
// 所以映射固定写在这里（临桂区 2013 年撤县设区后代码为 450312）。
var adcodeByName = map[string]string{
	"秀峰区": "450302", "叠彩区": "450303", "象山区": "450304", "七星区": "450305",
	"雁山区": "450311", "临桂区": "450312", "阳朔县": "450321", "灵川县": "450323",
	"全州县": "450324", "兴安县": "450325", "永福县": "450326", "灌阳县": "450327",
	"龙胜各族自治县": "450328", "资源县": "450329", "平乐县": "450330",
	"荔浦市": "450331", "恭城瑶族自治县": "450332",
}

const cityAdcode = "450300"

func main() {
	postgisDSN := flag.String("postgis-dsn", "", "PostGIS DSN; defaults to MAP_POSTGIS_DSN, then postgis_dsn in -map-config")
	mongoURI := flag.String("mongo-uri", "", "MongoDB URI; defaults to DISCOVERY_MONGO_URI")
	mongoDatabase := flag.String("mongo-database", "", "MongoDB database; defaults to DISCOVERY_MONGO_DATABASE, then cityflow_discovery")
	mapConfig := flag.String("map-config", "configs/map.local.json", "map config JSON used as fallback for postgis_dsn")
	version := flag.String("source-version", "", "import batch version; defaults to the current UTC timestamp")
	timeout := flag.Duration("timeout", 5*time.Minute, "overall import timeout")
	flag.Parse()

	_ = godotenv.Load(".env")

	dsn := firstNonEmpty(*postgisDSN, os.Getenv("MAP_POSTGIS_DSN"))
	if dsn == "" {
		dsn = postgisDSNFromMapConfig(*mapConfig)
	}
	if dsn == "" {
		log.Fatal("PostGIS DSN 未配置：使用 -postgis-dsn、MAP_POSTGIS_DSN，或在 map 配置里填写 postgis_dsn")
	}
	uri := firstNonEmpty(*mongoURI, os.Getenv("DISCOVERY_MONGO_URI"))
	if uri == "" {
		log.Fatal("MongoDB URI 未配置：使用 -mongo-uri 或 DISCOVERY_MONGO_URI")
	}
	database := firstNonEmpty(*mongoDatabase, os.Getenv("DISCOVERY_MONGO_DATABASE"), "cityflow_discovery")
	batchVersion := strings.TrimSpace(*version)
	if batchVersion == "" {
		batchVersion = time.Now().UTC().Format("20060102T150405Z")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	data, err := loadPostGIS(ctx, dsn)
	if err != nil {
		log.Fatalf("读取 PostGIS 失败: %v", err)
	}
	log.Printf("PostGIS 读取完成: POI %d、道路 %d、行政区 %d，批次 %s", len(data.POIs), len(data.Roads), len(data.Areas), batchVersion)

	store, err := discoverymongo.Open(ctx, platformmongo.Config{URI: uri, Database: database})
	if err != nil {
		log.Fatalf("连接 MongoDB 失败: %v", err)
	}
	defer store.Close(context.Background())

	report, err := discoverymongo.ImportLocalData(ctx, store.Database(), batchVersion, data)
	if err != nil {
		log.Fatalf("写入 MongoDB 失败: %v", err)
	}
	log.Printf("导入完成: POI %d（清理旧版 %d，跳过 %d）、道路 %d（清理旧版 %d，跳过 %d）、行政区 %d（清理旧版 %d，跳过 %d）",
		report.POIs, report.PrunedPOIs, report.SkippedPOIs,
		report.Roads, report.PrunedRoads, report.SkippedRoads,
		report.Areas, report.PrunedAreas, report.SkippedAreas)
}

func loadPostGIS(ctx context.Context, dsn string) (discoverymongo.LocalImportData, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return discoverymongo.LocalImportData{}, fmt.Errorf("连接 PostGIS: %w", err)
	}
	defer pool.Close()
	var data discoverymongo.LocalImportData
	if data.POIs, err = loadPOIs(ctx, pool); err != nil {
		return data, err
	}
	if data.Roads, err = loadRoads(ctx, pool); err != nil {
		return data, err
	}
	if data.Areas, err = loadAreas(ctx, pool); err != nil {
		return data, err
	}
	return data, nil
}

func loadPOIs(ctx context.Context, pool *pgxpool.Pool) ([]discoverymongo.LocalPOI, error) {
	rows, err := pool.Query(ctx, `
SELECT coalesce(p.source, 'node'), p.osm_id, coalesce(p.name, ''), coalesce(p.category, ''),
       coalesce(p.street, ''), coalesce(p.housenumber, ''), coalesce(p.phone, ''), coalesce(p.opening_hours, ''),
       ST_Y(p.geom), ST_X(p.geom)
FROM guilin_poi p
WHERE p.geom IS NOT NULL AND p.name IS NOT NULL AND p.name <> ''`)
	if err != nil {
		return nil, fmt.Errorf("查询 guilin_poi: %w", err)
	}
	defer rows.Close()
	var pois []discoverymongo.LocalPOI
	for rows.Next() {
		var item discoverymongo.LocalPOI
		if err := rows.Scan(&item.Origin, &item.OSMID, &item.Name, &item.Category,
			&item.Street, &item.Housenumber, &item.Phone, &item.OpeningHours,
			&item.Latitude, &item.Longitude); err != nil {
			return nil, fmt.Errorf("读取 guilin_poi: %w", err)
		}
		pois = append(pois, item)
	}
	return pois, rows.Err()
}

func loadRoads(ctx context.Context, pool *pgxpool.Pool) ([]discoverymongo.LocalRoad, error) {
	rows, err := pool.Query(ctx, `
SELECT osm_id, coalesce(name, ''), coalesce(highway, ''),
       coalesce(tags->'oneway', ''), coalesce(tags->'junction', ''),
       coalesce(tags->'surface', ''), coalesce(tags->'lanes', ''),
       ST_AsGeoJSON(geom)
FROM guilin_road
WHERE geom IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("查询 guilin_road: %w", err)
	}
	defer rows.Close()
	var roads []discoverymongo.LocalRoad
	for rows.Next() {
		var item discoverymongo.LocalRoad
		if err := rows.Scan(&item.OSMID, &item.Name, &item.Highway,
			&item.OneWay, &item.Junction, &item.Surface, &item.Lanes, &item.GeoJSON); err != nil {
			return nil, fmt.Errorf("读取 guilin_road: %w", err)
		}
		roads = append(roads, item)
	}
	return roads, rows.Err()
}

func loadAreas(ctx context.Context, pool *pgxpool.Pool) ([]discoverymongo.LocalArea, error) {
	var areas []discoverymongo.LocalArea
	var city discoverymongo.LocalArea
	err := pool.QueryRow(ctx, `
SELECT coalesce(name, ''), ST_AsGeoJSON(geom), ST_Y(ST_Centroid(geom)), ST_X(ST_Centroid(geom))
FROM guilin_boundary
WHERE geom IS NOT NULL
LIMIT 1`).Scan(&city.Name, &city.GeoJSON, &city.CenterLatitude, &city.CenterLongitude)
	if err != nil {
		return nil, fmt.Errorf("查询 guilin_boundary: %w", err)
	}
	city.Adcode = cityAdcode
	city.Level = "5"
	areas = append(areas, city)

	names := make([]string, 0, len(adcodeByName))
	for name := range adcodeByName {
		names = append(names, name)
	}
	sort.Strings(names)

	// 同名区县只取面积最大的多边形（OSM 里可能有飞地或碎片）。
	rows, err := pool.Query(ctx, `
SELECT DISTINCT ON (name) name, ST_AsGeoJSON(geom), ST_Y(ST_Centroid(geom)), ST_X(ST_Centroid(geom))
FROM guilin_admin
WHERE admin_level = '6' AND geom IS NOT NULL AND name = ANY($1)
ORDER BY name, ST_Area(geom) DESC`, names)
	if err != nil {
		return nil, fmt.Errorf("查询 guilin_admin: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var area discoverymongo.LocalArea
		if err := rows.Scan(&area.Name, &area.GeoJSON, &area.CenterLatitude, &area.CenterLongitude); err != nil {
			return nil, fmt.Errorf("读取 guilin_admin: %w", err)
		}
		adcode, ok := adcodeByName[area.Name]
		if !ok {
			continue
		}
		area.Adcode = adcode
		area.Level = "6"
		areas = append(areas, area)
	}
	return areas, rows.Err()
}

func postgisDSNFromMapConfig(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var cfg struct {
		PostGISDSN string `json:"postgis_dsn"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.PostGISDSN)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
