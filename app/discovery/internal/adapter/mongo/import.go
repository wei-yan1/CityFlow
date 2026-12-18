package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// LocalPOI 是一条从 PostGIS 图层导出的 OSM 地点（WGS84）。
type LocalPOI struct {
	Origin       string // node | way
	OSMID        int64
	Name         string
	Category     string
	Street       string
	Housenumber  string
	Phone        string
	OpeningHours string
	Latitude     float64
	Longitude    float64
}

// LocalRoad 是一条 OSM 道路，GeoJSON 为 ST_AsGeoJSON 产出的 LineString/MultiLineString。
type LocalRoad struct {
	OSMID    int64
	Name     string
	Highway  string
	OneWay   string
	Junction string
	Surface  string
	Lanes    string
	GeoJSON  string
}

// LocalArea 是一条行政区边界；Level "5" 是地级市，"6" 是区县。
type LocalArea struct {
	Adcode          string
	Name            string
	Level           string
	CenterLatitude  float64
	CenterLongitude float64
	GeoJSON         string
}

// LocalImportData 是一整批待导入的本地地图数据。
type LocalImportData struct {
	POIs  []LocalPOI
	Roads []LocalRoad
	Areas []LocalArea
}

// LocalImportReport 汇总一批导入的结果；Skipped* 是缺名称、坐标或几何非法
// 而被丢弃的坏记录，Pruned* 是上一批遗留、本次被清理的旧版本文档数。
type LocalImportReport struct {
	POIs         int
	Roads        int
	Areas        int
	SkippedPOIs  int
	SkippedRoads int
	SkippedAreas int
	PrunedPOIs   int64
	PrunedRoads  int64
	PrunedAreas  int64
}

// ImportLocalData 以 source_version 为批次号整批导入本地图层：
// 按来源 ID 覆盖写入当前批次文档，然后清理 source_version 不等于当前批次
// 的旧文档（某一层本次一条都没写入时不清理，避免误删已有数据）。
// 文档 _id 由来源 ID 决定，重复导入同一批数据是幂等的。
func ImportLocalData(ctx context.Context, db *driver.Database, version string, data LocalImportData) (LocalImportReport, error) {
	version = normalizeSourceVersion(version)
	if err := validateSourceVersion(version); err != nil {
		return LocalImportReport{}, err
	}
	if db == nil {
		return LocalImportReport{}, fmt.Errorf("mongo database is nil")
	}
	now := time.Now().UTC()
	var report LocalImportReport

	poiModels := make([]driver.WriteModel, 0, len(data.POIs))
	for _, item := range data.POIs {
		doc, ok := poiDocument(item, version, now)
		if !ok {
			report.SkippedPOIs++
			continue
		}
		poiModels = append(poiModels, replaceByID(doc.ID, doc))
	}
	report.POIs = len(poiModels)

	roadModels := make([]driver.WriteModel, 0, len(data.Roads))
	for _, item := range data.Roads {
		doc, ok := roadDocument(item, version, now)
		if !ok {
			report.SkippedRoads++
			continue
		}
		roadModels = append(roadModels, replaceByID(doc.ID, doc))
	}
	report.Roads = len(roadModels)

	areaModels := make([]driver.WriteModel, 0, len(data.Areas))
	for _, item := range data.Areas {
		doc, ok := adminAreaDocument(item, version, now)
		if !ok {
			report.SkippedAreas++
			continue
		}
		areaModels = append(areaModels, replaceByID(doc.ID, doc))
	}
	report.Areas = len(areaModels)

	batches := []struct {
		collection string
		models     []driver.WriteModel
	}{
		{collectionPOIs, poiModels},
		{collectionRoads, roadModels},
		{collectionAdminAreas, areaModels},
	}
	for _, batch := range batches {
		if len(batch.models) == 0 {
			continue
		}
		if _, err := db.Collection(batch.collection).BulkWrite(ctx, batch.models, options.BulkWrite().SetOrdered(false)); err != nil {
			return report, fmt.Errorf("bulk write %s: %w", batch.collection, err)
		}
	}

	prune := func(collection string) (int64, error) {
		res, err := db.Collection(collection).DeleteMany(ctx, bson.D{{Key: "source_version", Value: bson.D{{Key: "$ne", Value: version}}}})
		if err != nil {
			return 0, fmt.Errorf("prune stale %s: %w", collection, err)
		}
		return res.DeletedCount, nil
	}
	var err error
	if len(poiModels) > 0 {
		if report.PrunedPOIs, err = prune(collectionPOIs); err != nil {
			return report, err
		}
	}
	if len(roadModels) > 0 {
		if report.PrunedRoads, err = prune(collectionRoads); err != nil {
			return report, err
		}
	}
	if len(areaModels) > 0 {
		if report.PrunedAreas, err = prune(collectionAdminAreas); err != nil {
			return report, err
		}
	}
	return report, nil
}

func replaceByID(id string, doc any) driver.WriteModel {
	return &driver.ReplaceOneModel{
		Filter:      bson.D{{Key: "_id", Value: id}},
		Replacement: doc,
		Upsert:      boolPtr(true),
	}
}

func boolPtr(v bool) *bool { return &v }

func poiDocument(item LocalPOI, version string, now time.Time) (poiDoc, bool) {
	origin := strings.ToLower(strings.TrimSpace(item.Origin))
	if origin != "node" && origin != "way" {
		return poiDoc{}, false
	}
	name := strings.TrimSpace(item.Name)
	if name == "" || item.OSMID <= 0 {
		return poiDoc{}, false
	}
	loc := newGeoPoint(item.Latitude, item.Longitude)
	if !loc.valid() {
		return poiDoc{}, false
	}
	tags := make(map[string]string, 2)
	if phone := strings.TrimSpace(item.Phone); phone != "" {
		tags["phone"] = phone
	}
	if hours := strings.TrimSpace(item.OpeningHours); hours != "" {
		tags["opening_hours"] = hours
	}
	if len(tags) == 0 {
		tags = nil
	}
	street := strings.TrimSpace(item.Street)
	housenumber := strings.TrimSpace(item.Housenumber)
	return poiDoc{
		ID:       placeID(origin, item.OSMID),
		Source:   geoSourceOSM,
		SourceID: originPrefix(origin) + strconv.FormatInt(item.OSMID, 10),
		Origin:   origin,
		Name:     name,
		Category: strings.TrimSpace(item.Category),
		Tags:     tags,
		Address: poiAddress{
			Full:        strings.TrimSpace(street + " " + housenumber),
			Street:      street,
			Housenumber: housenumber,
		},
		Location:      loc,
		SourceVersion: version,
		ImportedAt:    now,
	}, true
}

func originPrefix(origin string) string {
	if origin == "way" {
		return "w"
	}
	return "n"
}

func roadDocument(item LocalRoad, version string, now time.Time) (roadDoc, bool) {
	if item.OSMID <= 0 {
		return roadDoc{}, false
	}
	geometry, ok := decodeGeoJSONLine(item.GeoJSON)
	if !ok {
		return roadDoc{}, false
	}
	tags := make(map[string]string, 2)
	if surface := strings.TrimSpace(item.Surface); surface != "" {
		tags["surface"] = surface
	}
	if lanes := strings.TrimSpace(item.Lanes); lanes != "" {
		tags["lanes"] = lanes
	}
	if len(tags) == 0 {
		tags = nil
	}
	sourceID := "w" + strconv.FormatInt(item.OSMID, 10)
	return roadDoc{
		ID:            geoSourceOSM + ":" + sourceID,
		Source:        geoSourceOSM,
		SourceID:      sourceID,
		Name:          strings.TrimSpace(item.Name),
		Highway:       strings.TrimSpace(item.Highway),
		OneWay:        int32(parseOneWay(item.OneWay, item.Junction)),
		Tags:          tags,
		Geometry:      geometry,
		SourceVersion: version,
		ImportedAt:    now,
	}, true
}

func adminAreaDocument(item LocalArea, version string, now time.Time) (adminAreaDoc, bool) {
	adcode := strings.TrimSpace(item.Adcode)
	name := strings.TrimSpace(item.Name)
	level := strings.TrimSpace(item.Level)
	if adcode == "" || name == "" || level == "" {
		return adminAreaDoc{}, false
	}
	geometry, ok := decodeGeoJSONLine(item.GeoJSON)
	if !ok {
		return adminAreaDoc{}, false
	}
	center := newGeoPoint(item.CenterLatitude, item.CenterLongitude)
	if !center.valid() {
		return adminAreaDoc{}, false
	}
	return adminAreaDoc{
		ID:            adcode,
		Adcode:        adcode,
		Name:          name,
		Level:         level,
		Center:        center,
		Geometry:      geometry,
		Source:        geoSourceOSM,
		SourceVersion: version,
		ImportedAt:    now,
	}, true
}

// decodeGeoJSONLine 把 ST_AsGeoJSON 的几何转成 geoLine。只接受面/线类型，
// 坐标保持 [lon, lat] 原样存储，读取端 parseLines / parseOuterRings 再拆。
func decodeGeoJSONLine(raw string) (geoLine, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return geoLine{}, false
	}
	var shape struct {
		Type        string          `json:"type"`
		Coordinates json.RawMessage `json:"coordinates"`
	}
	if err := json.Unmarshal([]byte(raw), &shape); err != nil {
		return geoLine{}, false
	}
	switch shape.Type {
	case "LineString", "MultiLineString", "Polygon", "MultiPolygon":
	default:
		return geoLine{}, false
	}
	var coords any
	decoder := json.NewDecoder(bytes.NewReader(shape.Coordinates))
	if err := decoder.Decode(&coords); err != nil {
		return geoLine{}, false
	}
	if arr, ok := coords.([]any); !ok || len(arr) == 0 {
		return geoLine{}, false
	}
	return geoLine{Type: shape.Type, Coordinates: coords}, true
}
