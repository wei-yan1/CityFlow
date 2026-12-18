package mongo

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"

	"cityflow/internal/common/location"
	"cityflow/internal/platform/maps"
)

const (
	// searchMaxDistance 限制关键词搜索的候选范围，避免整库 $geoNear 排序。
	searchMaxDistanceMeters = 200000
	// reversePOIRadiusMeters 与旧 PostGIS 反查保持一致：路网找不到时再看 150m 内的 POI。
	reversePOIRadiusMeters = 150
)

// SearchPlaces 在 map_pois 中按名称/街道模糊匹配，排序优先级与旧 PostGIS
// 相同：完全相同 → 前缀命中 → 名称更短 → 离默认中心更近。
func (s *Store) SearchPlaces(ctx context.Context, keyword string, center location.Point, limit int) ([]location.Place, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pattern := regexp.QuoteMeta(keyword)
	nameRegex := bson.D{{Key: "$regex", Value: pattern}, {Key: "$options", Value: "i"}}
	pipeline := bson.A{
		bson.D{{Key: "$geoNear", Value: bson.D{
			{Key: "near", Value: newGeoPoint(center.Latitude, center.Longitude)},
			{Key: "distanceField", Value: "distance"},
			{Key: "spherical", Value: true},
			{Key: "maxDistance", Value: searchMaxDistanceMeters},
		}}},
		bson.D{{Key: "$match", Value: bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "name", Value: nameRegex}},
			bson.D{{Key: "address.street", Value: nameRegex}},
		}}}}},
		bson.D{{Key: "$addFields", Value: bson.D{
			{Key: "exact_match", Value: bson.D{{Key: "$eq", Value: bson.A{"$name", keyword}}}},
			{Key: "prefix_match", Value: bson.D{{Key: "$regexMatch", Value: bson.D{
				{Key: "input", Value: "$name"},
				{Key: "regex", Value: "^" + pattern},
				{Key: "options", Value: "i"},
			}}}},
			{Key: "name_len", Value: bson.D{{Key: "$strLenCP", Value: "$name"}}},
		}}},
		bson.D{{Key: "$sort", Value: bson.D{
			{Key: "exact_match", Value: -1},
			{Key: "prefix_match", Value: -1},
			{Key: "name_len", Value: 1},
			{Key: "distance", Value: 1},
		}}},
		bson.D{{Key: "$limit", Value: int64(limit)}},
	}
	cursor, err := s.Database().Collection(collectionPOIs).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	return decodePOIPlaces(ctx, cursor)
}

// NearbyPlaces 用 2dsphere 的地理距离查询返回半径内的 POI，按距离升序。
func (s *Store) NearbyPlaces(ctx context.Context, center location.Point, radiusMeters float64, limit int) ([]location.Place, error) {
	if radiusMeters <= 0 || radiusMeters > 5000 {
		radiusMeters = 500
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pipeline := bson.A{
		bson.D{{Key: "$geoNear", Value: bson.D{
			{Key: "near", Value: newGeoPoint(center.Latitude, center.Longitude)},
			{Key: "distanceField", Value: "distance"},
			{Key: "spherical", Value: true},
			{Key: "maxDistance", Value: radiusMeters},
			{Key: "query", Value: bson.D{{Key: "name", Value: bson.D{{Key: "$ne", Value: ""}}}}},
		}}},
		bson.D{{Key: "$limit", Value: int64(limit)}},
	}
	cursor, err := s.Database().Collection(collectionPOIs).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	return decodePOIPlaces(ctx, cursor)
}

func decodePOIPlaces(ctx context.Context, cursor *driver.Cursor) ([]location.Place, error) {
	var docs []poiDoc
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, err
	}
	places := make([]location.Place, 0, len(docs))
	for _, doc := range docs {
		place := doc.place()
		if place.Name == "" || !doc.Location.valid() {
			continue
		}
		places = append(places, place)
	}
	return places, nil
}

// Place 按 OSM 图层和 id 取单个 POI（可信地点校验用）。
func (s *Store) Place(ctx context.Context, source string, osmID int64) (location.Place, bool, error) {
	if source != "node" && source != "way" {
		return location.Place{}, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var doc poiDoc
	err := s.Database().Collection(collectionPOIs).FindOne(ctx, bson.D{{Key: "_id", Value: placeID(source, osmID)}}).Decode(&doc)
	if errors.Is(err, driver.ErrNoDocuments) {
		return location.Place{}, false, nil
	}
	if err != nil {
		return location.Place{}, false, err
	}
	return doc.place(), true, nil
}

// Boundary 返回行政区的行政外环。450300 是桂林市边界（level 5），区县按 adcode 查。
func (s *Store) Boundary(ctx context.Context, adcode string) (*maps.Boundary, error) {
	adcode = strings.TrimSpace(adcode)
	if adcode == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var doc adminAreaDoc
	err := s.Database().Collection(collectionAdminAreas).FindOne(ctx, bson.D{{Key: "adcode", Value: adcode}}).Decode(&doc)
	if errors.Is(err, driver.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &maps.Boundary{
		Name:   doc.Name,
		Adcode: doc.Adcode,
		Center: doc.Center.point(),
		Rings:  parseOuterRings(doc.Geometry),
	}, nil
}

// City 用 $geoIntersects 找到包含该点的地级市（level 5）行政区。
func (s *Store) City(ctx context.Context, p location.Point) (string, string, *location.Point, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	filter := bson.D{
		{Key: "level", Value: "5"},
		{Key: "geometry", Value: bson.D{{Key: "$geoIntersects", Value: bson.D{{Key: "$geometry", Value: newGeoPoint(p.Latitude, p.Longitude)}}}}},
	}
	var doc adminAreaDoc
	err := s.Database().Collection(collectionAdminAreas).FindOne(ctx, filter).Decode(&doc)
	if errors.Is(err, driver.ErrNoDocuments) {
		return "", "", nil, nil
	}
	if err != nil {
		return "", "", nil, err
	}
	center := doc.Center.point()
	return doc.Name, doc.Adcode, &center, nil
}

// ReverseAddress 先找最近的命名道路，再找 150m 内最近的 POI，都没有就落到
// 默认城市名“桂林市”。
func (s *Store) ReverseAddress(ctx context.Context, p location.Point, radiusMeters float64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	near := newGeoPoint(p.Latitude, p.Longitude)
	var road roadDoc
	found, err := aggregateOne(ctx, s.Database().Collection(collectionRoads), bson.A{
		bson.D{{Key: "$geoNear", Value: bson.D{
			{Key: "near", Value: near},
			{Key: "distanceField", Value: "distance"},
			{Key: "spherical", Value: true},
			{Key: "maxDistance", Value: radiusMeters},
			{Key: "query", Value: bson.D{{Key: "name", Value: bson.D{{Key: "$ne", Value: ""}}}}},
		}}},
		bson.D{{Key: "$limit", Value: int64(1)}},
	}, &road)
	if err != nil {
		return "", err
	}
	if found && strings.TrimSpace(road.Name) != "" {
		return road.Name + "附近", nil
	}
	var poi poiDoc
	found, err = aggregateOne(ctx, s.Database().Collection(collectionPOIs), bson.A{
		bson.D{{Key: "$geoNear", Value: bson.D{
			{Key: "near", Value: near},
			{Key: "distanceField", Value: "distance"},
			{Key: "spherical", Value: true},
			{Key: "maxDistance", Value: reversePOIRadiusMeters},
			{Key: "query", Value: bson.D{{Key: "name", Value: bson.D{{Key: "$ne", Value: ""}}}}},
		}}},
		bson.D{{Key: "$limit", Value: int64(1)}},
	}, &poi)
	if err != nil {
		return "", err
	}
	if found && strings.TrimSpace(poi.Name) != "" {
		return poi.Name + "附近", nil
	}
	return "桂林市", nil
}

// aggregateOne 执行只取第一条的聚合管道；没有文档时返回 (false, nil)。
func aggregateOne(ctx context.Context, coll *driver.Collection, pipeline bson.A, out any) (bool, error) {
	cursor, err := coll.Aggregate(ctx, pipeline)
	if err != nil {
		return false, err
	}
	defer cursor.Close(ctx)
	if !cursor.Next(ctx) {
		return false, cursor.Err()
	}
	if err := cursor.Decode(out); err != nil {
		return false, err
	}
	return true, nil
}

// RoadWays 读取全部路网给本地最短路图使用；只在第一次路线请求时加载一次。
func (s *Store) RoadWays(ctx context.Context) ([]maps.RoadWay, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cursor, err := s.Database().Collection(collectionRoads).Find(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	ways := make([]maps.RoadWay, 0, 1024)
	for cursor.Next(ctx) {
		var doc roadDoc
		if err := cursor.Decode(&doc); err != nil {
			return nil, err
		}
		points := parseLines(doc.Geometry)
		if len(points) < 2 {
			continue
		}
		way := maps.RoadWay{Name: doc.Name, Highway: doc.Highway, OneWay: int8(doc.OneWay), Points: points}
		// maps.RoadWay.ID is the numeric OSM id; "w123" → 123.
		if id, ok := parseRoadWayID(doc.SourceID); ok {
			way.ID = id
		}
		ways = append(ways, way)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return ways, nil
}

// parseRoadWayID 从 source_id（"w123" / "123"）还原 OSM way id。
func parseRoadWayID(sourceID string) (int64, bool) {
	digits := strings.TrimPrefix(strings.TrimSpace(sourceID), "w")
	if digits == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// 确保 Store 实现 maps.LocalSource（编译期断言）。
var _ maps.LocalSource = (*Store)(nil)
