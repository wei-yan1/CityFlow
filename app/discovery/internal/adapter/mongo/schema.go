package mongo

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// namespaceExists is the MongoDB error code returned when a collection already
// exists; EnsureSchema treats it as "update the validator instead of failing".
const namespaceExistsCode = 48

// merchantGeoRebuildCollection is the staging collection for a full rebuild;
// it only becomes visible after SwapMerchantGeoRebuild renames it over
// merchant_geo, so a half-built projection is never served.
const merchantGeoRebuildCollection = "merchant_geo_rebuild"

// EnsureSchema 创建集合（带 $jsonSchema 校验器）和索引。重复调用是幂等的：
// 集合已存在时通过 collMod 同步校验器，索引由 CreateMany 按名字对齐。
func EnsureSchema(ctx context.Context, db *mongo.Database) error {
	if db == nil {
		return fmt.Errorf("mongo database is nil")
	}
	collections := []struct {
		name      string
		validator bson.M
		indexes   []mongo.IndexModel
	}{
		{collectionPOIs, poiValidator(), poiIndexes()},
		{collectionRoads, roadValidator(), roadIndexes()},
		{collectionAdminAreas, adminAreaValidator(), adminAreaIndexes()},
		{collectionMerchantGeo, merchantGeoValidator(), merchantGeoIndexes()},
	}
	for _, c := range collections {
		if err := ensureCollection(ctx, db, c.name, c.validator); err != nil {
			return fmt.Errorf("ensure collection %s: %w", c.name, err)
		}
		if _, err := db.Collection(c.name).Indexes().CreateMany(ctx, c.indexes); err != nil {
			return fmt.Errorf("ensure indexes for %s: %w", c.name, err)
		}
	}
	return nil
}

func ensureCollection(ctx context.Context, db *mongo.Database, name string, validator bson.M) error {
	err := db.CreateCollection(ctx, name, options.CreateCollection().SetValidator(validator).SetValidationLevel("strict"))
	if err == nil {
		return nil
	}
	var cmdErr mongo.CommandError
	if !errors.As(err, &cmdErr) || cmdErr.Code != namespaceExistsCode {
		return err
	}
	res := db.RunCommand(ctx, bson.D{
		{Key: "collMod", Value: name},
		{Key: "validator", Value: validator},
		{Key: "validationLevel", Value: "strict"},
	})
	return res.Err()
}

func pointSchema() bson.M {
	return bson.M{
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
	}
}

func geometrySchema(types ...string) bson.M {
	allowed := make(bson.A, 0, len(types))
	for _, t := range types {
		allowed = append(allowed, t)
	}
	return bson.M{
		"bsonType": "object",
		"required": bson.A{"type", "coordinates"},
		"properties": bson.M{
			"type":        bson.M{"enum": allowed},
			"coordinates": bson.M{"bsonType": "array"},
		},
	}
}

func poiValidator() bson.M {
	return bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"name", "source", "source_id", "origin", "location", "source_version"},
		"properties": bson.M{
			"name":           bson.M{"bsonType": "string"},
			"source":         bson.M{"bsonType": "string"},
			"source_id":      bson.M{"bsonType": "string"},
			"origin":         bson.M{"enum": bson.A{"node", "way"}},
			"category":       bson.M{"bsonType": "string"},
			"aliases":        bson.M{"bsonType": "array"},
			"source_version": bson.M{"bsonType": "string"},
			"location":       pointSchema(),
		},
	}}
}

func roadValidator() bson.M {
	return bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"source", "source_id", "geometry", "source_version"},
		"properties": bson.M{
			"source":         bson.M{"bsonType": "string"},
			"source_id":      bson.M{"bsonType": "string"},
			"highway":        bson.M{"bsonType": "string"},
			"oneway":         bson.M{"bsonType": bson.A{"int", "long", "double"}},
			"source_version": bson.M{"bsonType": "string"},
			"geometry":       geometrySchema("LineString", "MultiLineString"),
		},
	}}
}

func adminAreaValidator() bson.M {
	return bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"adcode", "name", "level", "geometry", "source_version"},
		"properties": bson.M{
			"adcode":         bson.M{"bsonType": "string"},
			"name":           bson.M{"bsonType": "string"},
			"level":          bson.M{"bsonType": "string"},
			"source_version": bson.M{"bsonType": "string"},
			"center":         pointSchema(),
			"geometry":       geometrySchema("Polygon", "MultiPolygon"),
		},
	}}
}

func merchantGeoValidator() bson.M {
	return bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"name", "address", "business_status", "location", "source_version", "updated_at"},
		"properties": bson.M{
			"name":            bson.M{"bsonType": "string"},
			"address":         bson.M{"bsonType": "string"},
			"business_status": bson.M{"bsonType": "string"},
			"category":        bson.M{"bsonType": "string"},
			"service_types":   bson.M{"bsonType": "array"},
			"amap_poi_id":     bson.M{"bsonType": "string"},
			"source_version":  bson.M{"bsonType": bson.A{"long", "int", "double"}},
			"location":        pointSchema(),
		},
	}}
}

func poiIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{Keys: bson.D{{Key: "location", Value: "2dsphere"}}},
		{Keys: bson.D{{Key: "category", Value: 1}, {Key: "name", Value: 1}}},
		{Keys: bson.D{{Key: "source", Value: 1}, {Key: "source_id", Value: 1}}, Options: options.Index().SetUnique(true)},
	}
}

func roadIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{Keys: bson.D{{Key: "geometry", Value: "2dsphere"}}},
		{Keys: bson.D{{Key: "source", Value: 1}, {Key: "source_id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "highway", Value: 1}}},
	}
}

func adminAreaIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{Keys: bson.D{{Key: "geometry", Value: "2dsphere"}}},
		{Keys: bson.D{{Key: "adcode", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "level", Value: 1}, {Key: "name", Value: 1}}},
	}
}

func merchantGeoIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{Keys: bson.D{{Key: "location", Value: "2dsphere"}}},
		{Keys: bson.D{{Key: "business_status", Value: 1}, {Key: "category", Value: 1}, {Key: "name", Value: 1}}},
		{Keys: bson.D{{Key: "amap_poi_id", Value: 1}}, Options: options.Index().SetUnique(true).SetSparse(true)},
	}
}

// PrepareMerchantGeoRebuild 为后台重建准备一个空集合：删除旧的临时集合，
// 按正式集合的校验器与索引重新创建，重建期间正式 merchant_geo 仍可读。
func PrepareMerchantGeoRebuild(ctx context.Context, db *mongo.Database) (*mongo.Collection, error) {
	const rebuildName = merchantGeoRebuildCollection
	_ = db.Collection(rebuildName).Drop(ctx)
	if err := ensureCollection(ctx, db, rebuildName, merchantGeoValidator()); err != nil {
		return nil, err
	}
	coll := db.Collection(rebuildName)
	if _, err := coll.Indexes().CreateMany(ctx, merchantGeoIndexes()); err != nil {
		return nil, err
	}
	return coll, nil
}

// SwapMerchantGeoRebuild 用 renameCollection(dropTarget) 原子替换正式集合。
func SwapMerchantGeoRebuild(ctx context.Context, db *mongo.Database) error {
	res := db.Client().Database("admin").RunCommand(ctx, bson.D{
		{Key: "renameCollection", Value: db.Name() + "." + merchantGeoRebuildCollection},
		{Key: "to", Value: db.Name() + "." + collectionMerchantGeo},
		{Key: "dropTarget", Value: true},
	})
	return res.Err()
}
