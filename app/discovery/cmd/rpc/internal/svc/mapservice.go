package svc

import (
	"context"

	"cityflow/app/discovery/domain/merchant"
	"cityflow/internal/common/location"
	"cityflow/internal/platform/maps"
)

// MerchantGeoProjection 是 MongoDB merchant_geo 的读写接口：地图视野查询
// 走 MapMerchants，outbox 消费者走 Apply。抽成接口让 logic 的视野逻辑可以
// 用测试替身验证，生产实现是 discovery 的 mongo 适配器。
type MerchantGeoProjection interface {
	MapMerchants(ctx context.Context, bounds location.Bounds, limit int) ([]location.Place, bool, error)
	Apply(ctx context.Context, event merchant.ProjectionEvent) error
}

// MapService 是 Discovery 对外提供地图能力的统一接口。三种装配都实现它：
//   - TrustedSearch（amap 在线 + 可信地点快照）
//   - *maps.Local（读取 MongoDB 的桂林本地 POI/路网/行政区）
//   - *maps.Hybrid（优先高德，失败或空结果时退回本地）
//
// logic 层只依赖这个接口，不关心底层是高德还是 MongoDB。
type MapService interface {
	Search(ctx context.Context, keywords, city string) (*maps.SearchResult, error)
	Nearby(ctx context.Context, p location.Point) (*maps.SearchResult, error)
	RidingMode(ctx context.Context, mode string, origin, destination location.Point) (*maps.RidingRoute, error)
	City(ctx context.Context, p location.Point) (*maps.City, error)
	District(ctx context.Context, adcode string) (*maps.District, error)
	ReverseAddress(ctx context.Context, p location.Point) (string, error)
	VerifyPlace(ctx context.Context, id string) error
}
