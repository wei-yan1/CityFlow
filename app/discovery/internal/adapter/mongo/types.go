package mongo

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"cityflow/internal/common/location"
)

// Collection names owned by Discovery's MongoDB database (`cityflow_discovery`).
const (
	collectionPOIs        = "map_pois"
	collectionRoads       = "map_roads"
	collectionAdminAreas  = "map_admin_areas"
	collectionMerchantGeo = "merchant_geo"
)

// geoSourceOSM marks rows imported from OpenStreetMap. Every document keeps
// source + source_id + source_version so a re-import can overwrite by source
// id and stale documents from an older batch can be identified.
const geoSourceOSM = "osm"

// geoPoint is a GeoJSON Point. Coordinates are always [longitude, latitude] in
// WGS84; the provider adapter converts GCJ02 at its own boundary.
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
	return g.Type == "Point" && (location.Point{Latitude: g.Coordinates[1], Longitude: g.Coordinates[0]}).Valid()
}

// geoLine stores a GeoJSON LineString/MultiLineString (roads) or
// Polygon/MultiPolygon (administrative areas). Coordinates stays as bson.A:
// the reader only needs the coordinate pairs and does not care about the
// original nesting once parsed.
type geoLine struct {
	Type        string `bson:"type"`
	Coordinates any    `bson:"coordinates"`
}

type poiAddress struct {
	Full        string `bson:"full,omitempty"`
	Street      string `bson:"street,omitempty"`
	Housenumber string `bson:"housenumber,omitempty"`
}

type poiDoc struct {
	ID            string            `bson:"_id"`
	Source        string            `bson:"source"`
	SourceID      string            `bson:"source_id"`
	Origin        string            `bson:"origin"` // node | way
	Name          string            `bson:"name"`
	Aliases       []string          `bson:"aliases,omitempty"`
	Category      string            `bson:"category,omitempty"`
	Tags          map[string]string `bson:"tags,omitempty"`
	Address       poiAddress        `bson:"address"`
	Location      geoPoint          `bson:"location"`
	SourceVersion string            `bson:"source_version"`
	ImportedAt    time.Time         `bson:"imported_at"`
}

func (d poiDoc) place() location.Place {
	return location.Place{
		ID:       placeIDFromSourceID(d.SourceID),
		Name:     d.Name,
		Category: d.Category,
		Address:  strings.TrimSpace(d.Address.Full),
		Location: d.Location.point(),
	}
}

type roadDoc struct {
	ID            string            `bson:"_id"`
	Source        string            `bson:"source"`
	SourceID      string            `bson:"source_id"`
	Name          string            `bson:"name"`
	Highway       string            `bson:"highway,omitempty"`
	OneWay        int32             `bson:"oneway"` // 0 both ways, 1 forward only, -1 backward only
	Tags          map[string]string `bson:"tags,omitempty"`
	Geometry      geoLine           `bson:"geometry"`
	SourceVersion string            `bson:"source_version"`
	ImportedAt    time.Time         `bson:"imported_at"`
}

type adminAreaDoc struct {
	ID            string    `bson:"_id"` // adcode
	Adcode        string    `bson:"adcode"`
	Name          string    `bson:"name"`
	Level         string    `bson:"level"` // 5 prefecture city, 6 district/county
	Center        geoPoint  `bson:"center"`
	Geometry      geoLine   `bson:"geometry"`
	Source        string    `bson:"source"`
	SourceVersion string    `bson:"source_version"`
	ImportedAt    time.Time `bson:"imported_at"`
}

type merchantGeoDoc struct {
	ID             string    `bson:"_id"`
	SourceVersion  int64     `bson:"source_version"`
	Name           string    `bson:"name"`
	Address        string    `bson:"address"`
	Category       string    `bson:"category,omitempty"`
	ServiceTypes   []string  `bson:"service_types,omitempty"`
	BusinessStatus string    `bson:"business_status"`
	AMAPPOIID      string    `bson:"amap_poi_id,omitempty"`
	Location       geoPoint  `bson:"location"`
	UpdatedAt      time.Time `bson:"updated_at"`
}

// placeID builds the public place id used by maps.Local:
// "osm:n<id>" for nodes and "osm:w<id>" for ways.
func placeID(source string, osmID int64) string {
	if source == "way" {
		return "osm:w" + strconv.FormatInt(osmID, 10)
	}
	return "osm:n" + strconv.FormatInt(osmID, 10)
}

func placeIDFromSourceID(sourceID string) string {
	return geoSourceOSM + ":" + sourceID
}

// parseOneWay 统一 oneway/junction 标签到 Local 路网需要的方向枚举。
func parseOneWay(oneway, junction string) int8 {
	switch strings.ToLower(strings.TrimSpace(oneway)) {
	case "yes", "true", "1":
		return 1
	case "-1", "reverse":
		return -1
	}
	if strings.EqualFold(strings.TrimSpace(junction), "roundabout") {
		return 1
	}
	return 0
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

func coordinatePair(v any) (location.Point, bool) {
	pair, ok := v.(bson.A)
	if !ok || len(pair) < 2 {
		return location.Point{}, false
	}
	lon, okLon := toFloat(pair[0])
	lat, okLat := toFloat(pair[1])
	if !okLon || !okLat {
		return location.Point{}, false
	}
	p := location.Point{Latitude: lat, Longitude: lon}
	return p, p.Valid()
}

func parseLine(coords any) []location.Point {
	arr, ok := coords.(bson.A)
	if !ok {
		return nil
	}
	points := make([]location.Point, 0, len(arr))
	for _, item := range arr {
		p, ok := coordinatePair(item)
		if !ok {
			continue
		}
		if len(points) > 0 && points[len(points)-1] == p {
			continue
		}
		points = append(points, p)
	}
	return points
}

// parseLines returns the road geometry as one point list; MultiLineString
// parts are concatenated the same way the PostGIS reader did.
func parseLines(g geoLine) []location.Point {
	switch g.Type {
	case "LineString":
		return parseLine(g.Coordinates)
	case "MultiLineString":
		parts, ok := g.Coordinates.(bson.A)
		if !ok {
			return nil
		}
		var all []location.Point
		for _, part := range parts {
			all = append(all, parseLine(part)...)
		}
		return all
	default:
		return nil
	}
}

// parseOuterRings returns only the outer ring of each polygon. Holes are
// ignored on purpose: callers treat any ring as "inside", so a hole would
// invert its meaning.
func parseOuterRings(g geoLine) [][]location.Point {
	var polygons []bson.A
	switch g.Type {
	case "Polygon":
		poly, ok := g.Coordinates.(bson.A)
		if !ok || len(poly) == 0 {
			return nil
		}
		polygons = []bson.A{poly}
	case "MultiPolygon":
		multi, ok := g.Coordinates.(bson.A)
		if !ok {
			return nil
		}
		for _, item := range multi {
			poly, ok := item.(bson.A)
			if ok && len(poly) > 0 {
				polygons = append(polygons, poly)
			}
		}
	default:
		return nil
	}
	rings := make([][]location.Point, 0, len(polygons))
	for _, poly := range polygons {
		if ring := parseLine(poly[0]); len(ring) >= 3 {
			rings = append(rings, ring)
		}
	}
	return rings
}

func normalizeSourceVersion(version string) string {
	return strings.TrimSpace(version)
}

func validateSourceVersion(version string) error {
	if normalizeSourceVersion(version) == "" {
		return fmt.Errorf("source_version 不能为空")
	}
	return nil
}
