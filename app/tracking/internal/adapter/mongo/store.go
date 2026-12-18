// Package mongo 是 Tracking 的 MongoDB 适配器：骑手历史轨迹归档
// （cityflow_tracking.rider_track_points）。
//
// 实时位置仍由 Redis GEO / 快照 / 待归档 ZSET 承担；这里只负责 MQ 归档
// 消费落库和历史查询。使用普通集合而不是 Time Series 集合：归档链路依赖
// (rider_id, version) 唯一性吸收 MQ 重投，而 Time Series 集合不支持唯一索引。
package mongo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"cityflow/internal/common/location"
	platformmongo "cityflow/internal/platform/mongodb"
)

const (
	collectionTrackPoints = "rider_track_points"
	namespaceExistsCode   = 48
)

type geoPoint struct {
	Type        string     `bson:"type"`
	Coordinates [2]float64 `bson:"coordinates"`
}

func newGeoPoint(lat, lon float64) geoPoint {
	return geoPoint{Type: "Point", Coordinates: [2]float64{lon, lat}}
}

func (g geoPoint) point() location.Point {
	return location.Point{Latitude: g.Coordinates[1], Longitude: g.Coordinates[0]}
}

func (g geoPoint) valid() bool {
	if g.Type != "Point" {
		return false
	}
	return (location.Point{Latitude: g.Coordinates[1], Longitude: g.Coordinates[0]}).Valid()
}

// trackPointDoc 是 rider_track_points 的文档结构。_id 固定为
// "rider_id:version"，同一个点被 MQ 重复投递时覆盖写同一条文档。
type trackPointDoc struct {
	ID             string    `bson:"_id"`
	RiderID        string    `bson:"rider_id"`
	TaskID         string    `bson:"task_id,omitempty"`
	Version        int64     `bson:"version"`
	ObservedAt     time.Time `bson:"observed_at"`
	UpdatedAt      time.Time `bson:"updated_at"`
	Location       geoPoint  `bson:"location"`
	AccuracyMeters float64   `bson:"accuracy_meters"`
	Source         string    `bson:"source"`
}

// Store 持有 Tracking 自己的 MongoDB 连接（默认库名 cityflow_tracking）。
type Store struct {
	db   *platformmongo.DB
	coll *driver.Collection
}

// Open 连接数据库并初始化 rider_track_points 的校验器与索引。
func Open(ctx context.Context, cfg platformmongo.Config) (*Store, error) {
	db, err := platformmongo.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	schemaCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := EnsureSchema(schemaCtx, db.Database()); err != nil {
		_ = db.Close(context.Background())
		return nil, fmt.Errorf("initialize tracking mongo schema: %w", err)
	}
	// 生产归档确认用 majority：副本集下多数节点确认后消费者才删 Redis 缓冲点。
	// 单机实例上 majority 等价于单节点确认，不具备副本容错语义。
	coll := db.Database().Collection(collectionTrackPoints, options.Collection().SetWriteConcern(writeconcern.Majority()))
	return &Store{db: db, coll: coll}, nil
}

func (s *Store) Close(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close(ctx)
}

func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("tracking mongo is not configured")
	}
	return s.db.Ping(ctx)
}

// EnsureSchema 创建集合（带 $jsonSchema 校验器）和索引，重复调用幂等。
// 索引只有两个：归档幂等/按版本反查的 (rider_id, version) 唯一索引，以及
// 历史接口主要走的 (rider_id, observed_at, version) 时间窗索引。暂不建
// 2dsphere 索引：每个 GPS 点都维护空间索引会放大写入和存储，只有确实需要
// 按区域反查历史点再加。
func EnsureSchema(ctx context.Context, db *driver.Database) error {
	if db == nil {
		return fmt.Errorf("mongo database is nil")
	}
	validator := bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"rider_id", "version", "location", "observed_at", "source"},
		"properties": bson.M{
			"rider_id":        bson.M{"bsonType": "string"},
			"task_id":         bson.M{"bsonType": "string"},
			"version":         bson.M{"bsonType": bson.A{"long", "int", "double"}},
			"observed_at":     bson.M{"bsonType": "date"},
			"updated_at":      bson.M{"bsonType": "date"},
			"source":          bson.M{"bsonType": "string"},
			"accuracy_meters": bson.M{"bsonType": bson.A{"double", "int", "long", "decimal"}},
			"location": bson.M{
				"bsonType": "object",
				"required": bson.A{"type", "coordinates"},
				"properties": bson.M{
					"type": bson.M{"enum": bson.A{"Point"}},
					"coordinates": bson.M{
						"bsonType": "array",
						"minItems": 2,
						"maxItems": 2,
						"items":    bson.M{"bsonType": bson.A{"double", "int", "long", "decimal"}},
					},
				},
			},
		},
	}}
	err := db.CreateCollection(ctx, collectionTrackPoints, options.CreateCollection().SetValidator(validator).SetValidationLevel("strict"))
	if err != nil {
		var cmdErr driver.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != namespaceExistsCode {
			return err
		}
		res := db.RunCommand(ctx, bson.D{
			{Key: "collMod", Value: collectionTrackPoints},
			{Key: "validator", Value: validator},
			{Key: "validationLevel", Value: "strict"},
		})
		if err := res.Err(); err != nil {
			return err
		}
	}
	indexes := []driver.IndexModel{
		{
			Keys:    bson.D{{Key: "rider_id", Value: 1}, {Key: "version", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			Keys: bson.D{{Key: "rider_id", Value: 1}, {Key: "observed_at", Value: 1}, {Key: "version", Value: 1}},
		},
	}
	if _, err := db.Collection(collectionTrackPoints).Indexes().CreateMany(ctx, indexes); err != nil {
		return fmt.Errorf("ensure indexes for %s: %w", collectionTrackPoints, err)
	}
	return nil
}

// ArchiveTrackPoints 批量幂等写入轨迹点。每个点都归一到和旧 MySQL 归档
// 相同的字段语义（version 缺失时退回 observed_at 毫秒时间戳，source 默认
// device），再按确定性 _id 覆盖写。批量写使用 ordered:false，单条失败不
// 阻塞其它点；并发写同一个点撞上唯一键时视为已归档（重复投递无害）。
func (s *Store) ArchiveTrackPoints(ctx context.Context, points []location.TrackPoint) error {
	if s == nil || s.coll == nil {
		return errors.New("tracking mongo store is unavailable")
	}
	if len(points) == 0 {
		return nil
	}
	now := time.Now().UTC()
	models := make([]driver.WriteModel, 0, len(points))
	for _, point := range points {
		doc, err := trackPointDocument(point, now)
		if err != nil {
			return err
		}
		upsert := true
		models = append(models, &driver.ReplaceOneModel{
			Filter:      bson.D{{Key: "_id", Value: doc.ID}},
			Replacement: doc,
			Upsert:      &upsert,
		})
	}
	_, err := s.coll.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	if err == nil {
		return nil
	}
	var bulkErr driver.BulkWriteException
	if errors.As(err, &bulkErr) && bulkErr.WriteConcernError == nil {
		onlyDuplicates := true
		for _, writeErr := range bulkErr.WriteErrors {
			if writeErr.Code != 11000 {
				onlyDuplicates = false
				break
			}
		}
		if onlyDuplicates {
			return nil
		}
	}
	return fmt.Errorf("archive rider track batch: %w", err)
}

func trackPointDocument(point location.TrackPoint, now time.Time) (trackPointDoc, error) {
	riderID := strings.TrimSpace(point.RiderID)
	if riderID == "" {
		return trackPointDoc{}, errors.New("rider_id is required for archived track point")
	}
	observedAt := point.ObservedAt
	if observedAt.IsZero() {
		observedAt = point.UpdatedAt
	}
	receivedAt := point.UpdatedAt
	if receivedAt.IsZero() {
		receivedAt = now
	}
	version := point.Version
	if version <= 0 {
		version = observedAt.UnixMilli()
	}
	if version <= 0 {
		version = receivedAt.UnixMilli()
	}
	if version <= 0 {
		return trackPointDoc{}, fmt.Errorf("tracked point for %s has no usable version", riderID)
	}
	loc := newGeoPoint(point.Latitude, point.Longitude)
	if !loc.valid() {
		return trackPointDoc{}, fmt.Errorf("tracked point for %s has invalid coordinates", riderID)
	}
	source := point.Source
	if source == "" {
		source = "device"
	}
	return trackPointDoc{
		ID:             riderID + ":" + strconv.FormatInt(version, 10),
		RiderID:        riderID,
		TaskID:         point.TaskID,
		Version:        version,
		ObservedAt:     observedAt.UTC(),
		UpdatedAt:      receivedAt.UTC(),
		Location:       loc,
		AccuracyMeters: point.Accuracy,
		Source:         source,
	}, nil
}

// RiderTrack 按骑手和履约时间窗读取历史轨迹：observed_at 升序、version 升序，
// after 是上一页最后一条的 version 游标。字段语义与旧 MySQL 归档一致。
func (s *Store) RiderTrack(ctx context.Context, riderID string, from, to time.Time, after uint64, limit int) ([]location.TrackPoint, error) {
	if s == nil || s.coll == nil {
		return nil, errors.New("tracking mongo store is unavailable")
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 501 {
		limit = 501
	}
	filter := bson.D{{Key: "rider_id", Value: riderID}}
	if !from.IsZero() || !to.IsZero() {
		rangeCond := bson.D{}
		if !from.IsZero() {
			rangeCond = append(rangeCond, bson.E{Key: "$gte", Value: from.UTC()})
		}
		if !to.IsZero() {
			rangeCond = append(rangeCond, bson.E{Key: "$lte", Value: to.UTC()})
		}
		filter = append(filter, bson.E{Key: "observed_at", Value: rangeCond})
	}
	if after > 0 {
		filter = append(filter, bson.E{Key: "version", Value: bson.D{{Key: "$gt", Value: int64(after)}}})
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "observed_at", Value: 1}, {Key: "version", Value: 1}}).
		SetLimit(int64(limit))
	cursor, err := s.coll.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("read rider track archive: %w", err)
	}
	defer cursor.Close(ctx)
	result := make([]location.TrackPoint, 0, limit)
	for cursor.Next(ctx) {
		var doc trackPointDoc
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode rider track archive: %w", err)
		}
		if !doc.Location.valid() {
			continue
		}
		result = append(result, location.TrackPoint{
			ID:     uint64(doc.Version),
			TaskID: doc.TaskID,
			Position: location.Position{
				Source:     doc.Source,
				RiderID:    doc.RiderID,
				TaskID:     doc.TaskID,
				Point:      doc.Location.point(),
				Accuracy:   doc.AccuracyMeters,
				ObservedAt: doc.ObservedAt.UTC(),
				UpdatedAt:  doc.UpdatedAt.UTC(),
				Version:    doc.Version,
			},
		})
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate rider track archive: %w", err)
	}
	return result, nil
}

// 确保 Store 实现 repository.TrackArchive（编译期断言在 svc 装配处也能发现）。
var _ interface {
	ArchiveTrackPoints(context.Context, []location.TrackPoint) error
	RiderTrack(context.Context, string, time.Time, time.Time, uint64, int) ([]location.TrackPoint, error)
} = (*Store)(nil)
