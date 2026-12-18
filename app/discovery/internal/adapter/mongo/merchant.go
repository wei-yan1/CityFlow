package mongo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"cityflow/app/discovery/domain/merchant"
	"cityflow/internal/common/location"
)

const (
	defaultMerchantMapLimit = 200
	maxMerchantMapLimit     = 500
)

// MerchantGeo 是 merchant_geo 集合的读写句柄：读接口给地图视野查询，
// 写接口只被商家 outbox 消费者和重建命令调用。
type MerchantGeo struct {
	coll *driver.Collection
}

// MerchantGeo 返回正式集合 merchant_geo 的句柄。
func (s *Store) MerchantGeo() *MerchantGeo {
	return &MerchantGeo{coll: s.Database().Collection(collectionMerchantGeo)}
}

// MapMerchants 返回视野 bounds 内营业中的商家（最多 limit 条，WGS84 坐标）。
// 返回值第二项表示是否因为超出上限被截断，前端据此提示用户放大地图。
func (g *MerchantGeo) MapMerchants(ctx context.Context, bounds location.Bounds, limit int) ([]location.Place, bool, error) {
	if !bounds.Valid() {
		return nil, false, fmt.Errorf("商家视野 bounds 无效")
	}
	if limit <= 0 {
		limit = defaultMerchantMapLimit
	}
	if limit > maxMerchantMapLimit {
		limit = maxMerchantMapLimit
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	box := bson.A{
		bson.A{bounds.West, bounds.South},
		bson.A{bounds.East, bounds.South},
		bson.A{bounds.East, bounds.North},
		bson.A{bounds.West, bounds.North},
		bson.A{bounds.West, bounds.South},
	}
	filter := bson.D{
		{Key: "business_status", Value: "OPEN"},
		{Key: "location", Value: bson.D{{Key: "$geoWithin", Value: bson.D{{Key: "$geometry", Value: bson.D{
			{Key: "type", Value: "Polygon"},
			{Key: "coordinates", Value: bson.A{box}},
		}}}}}},
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "updated_at", Value: -1}, {Key: "_id", Value: 1}}).
		SetLimit(int64(limit + 1))
	cursor, err := g.coll.Find(ctx, filter, opts)
	if err != nil {
		return nil, false, err
	}
	defer cursor.Close(ctx)
	var docs []merchantGeoDoc
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, false, err
	}
	truncated := len(docs) > limit
	if truncated {
		docs = docs[:limit]
	}
	places := make([]location.Place, 0, len(docs))
	for _, doc := range docs {
		if !doc.Location.valid() {
			continue
		}
		places = append(places, location.Place{
			ID:        doc.ID,
			Name:      doc.Name,
			Category:  "MERCHANT",
			Address:   doc.Address,
			Location:  doc.Location.point(),
			AMAPPOIID: doc.AMAPPOIID,
		})
	}
	return places, truncated, nil
}

// Apply 把一个 merchant.changed.v1 事件投影到 merchant_geo。
//
// upsert 只匹配 source_version 更小的现存文档：如果替换时撞上 _id 唯一键，
// 说明更新的版本已经写入，旧事件直接丢弃（返回 nil，不触发 MQ 重试）。
// archive 只在事件版本不旧于现存文档时删除。
func (g *MerchantGeo) Apply(ctx context.Context, event merchant.ProjectionEvent) error {
	merchantID := strings.TrimSpace(event.MerchantID)
	if merchantID == "" {
		return fmt.Errorf("merchant projection event is missing merchant_id")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch event.Action {
	case merchant.ProjectionActionArchive:
		filter := bson.D{
			{Key: "_id", Value: merchantID},
			{Key: "source_version", Value: bson.D{{Key: "$lte", Value: event.SourceVersion}}},
		}
		_, err := g.coll.DeleteOne(ctx, filter)
		return err
	case merchant.ProjectionActionUpsert, "":
		doc, err := documentFromProjection(event)
		if err != nil {
			return err
		}
		filter := bson.D{
			{Key: "_id", Value: doc.ID},
			{Key: "source_version", Value: bson.D{{Key: "$lt", Value: doc.SourceVersion}}},
		}
		_, err = g.coll.ReplaceOne(ctx, filter, doc, options.Replace().SetUpsert(true))
		if driver.IsDuplicateKeyError(err) {
			// 新版本已在集合里，这次是乱序到达的旧事件。
			return nil
		}
		return err
	default:
		return fmt.Errorf("unknown merchant projection action %q", event.Action)
	}
}

// documentFromProjection 校验并构造 merchant_geo 文档。校验放在驱动写入
// 之前，避免把缺字段的坏事件留给服务端 $jsonSchema 报错。
func documentFromProjection(event merchant.ProjectionEvent) (merchantGeoDoc, error) {
	if strings.TrimSpace(event.MerchantID) == "" {
		return merchantGeoDoc{}, fmt.Errorf("merchant projection event is missing merchant_id")
	}
	if event.SourceVersion <= 0 {
		return merchantGeoDoc{}, fmt.Errorf("merchant %s projection event has invalid source_version %d", event.MerchantID, event.SourceVersion)
	}
	if strings.TrimSpace(event.Name) == "" || strings.TrimSpace(event.Address) == "" {
		return merchantGeoDoc{}, fmt.Errorf("merchant %s projection event is missing name or address", event.MerchantID)
	}
	if strings.TrimSpace(event.BusinessStatus) == "" {
		return merchantGeoDoc{}, fmt.Errorf("merchant %s projection event is missing business_status", event.MerchantID)
	}
	loc := location.Point{Latitude: event.Latitude, Longitude: event.Longitude}
	if !loc.Valid() {
		return merchantGeoDoc{}, fmt.Errorf("merchant %s projection event has invalid coordinates", event.MerchantID)
	}
	if event.UpdatedAt.IsZero() {
		return merchantGeoDoc{}, fmt.Errorf("merchant %s projection event is missing updated_at", event.MerchantID)
	}
	category := strings.TrimSpace(event.Category)
	if category == "" && len(event.ServiceTypes) > 0 {
		category = strings.ToUpper(strings.TrimSpace(event.ServiceTypes[0]))
	}
	return merchantGeoDoc{
		ID:             event.MerchantID,
		SourceVersion:  event.SourceVersion,
		Name:           event.Name,
		Address:        event.Address,
		Category:       category,
		ServiceTypes:   append([]string(nil), event.ServiceTypes...),
		BusinessStatus: event.BusinessStatus,
		AMAPPOIID:      event.AMAPPOIID,
		Location:       newGeoPoint(event.Latitude, event.Longitude),
		UpdatedAt:      event.UpdatedAt.UTC(),
	}, nil
}

// ReplaceProjectionDocument 是后台重建命令专用：直接按 _id 覆盖写入目标
// 集合（通常是 merchant_geo_rebuild），不做 source_version 判断，因为目标
// 集合是空的且尚未对外提供查询。
func ReplaceProjectionDocument(ctx context.Context, coll *driver.Collection, event merchant.ProjectionEvent) error {
	doc, err := documentFromProjection(event)
	if err != nil {
		return err
	}
	_, err = coll.ReplaceOne(ctx, bson.D{{Key: "_id", Value: doc.ID}}, doc, options.Replace().SetUpsert(true))
	return err
}
