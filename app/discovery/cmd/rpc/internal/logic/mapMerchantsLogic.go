package logic

import (
	"context"
	"fmt"

	"cityflow/app/discovery/cmd/rpc/internal/svc"
	"cityflow/app/discovery/cmd/rpc/pb"
	"cityflow/app/discovery/repository"
	"cityflow/internal/common/domain"
	"cityflow/internal/common/location"

	"github.com/zeromicro/go-zero/core/logx"
)

type MapMerchantsLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewMapMerchantsLogic(ctx context.Context, svcCtx *svc.ServiceContext) *MapMerchantsLogic {
	return &MapMerchantsLogic{ctx: ctx, svcCtx: svcCtx, Logger: logx.WithContext(ctx)}
}

// mapMerchantsLimit 是单次视野查询最多返回的商家数；超过时 truncated=true，
// 前端提示用户放大地图而不是静默丢点。
const mapMerchantsLimit = 200

// MapMerchants 返回地图视野内营业中的 CityFlow 商家。
// query_json: {"west":..,"south":..,"east":..,"north":..,"zoom":..}，坐标 WGS84。
// 优先读 MongoDB 的 merchant_geo 投影；Mongo 未装配或查询报错时退回 MySQL
// 的同一视野查询，MySQL 仍是商家资料的权威存储。
func (l *MapMerchantsLogic) MapMerchants(in *pb.QueryRequest) (*pb.JsonReply, error) {
	if len(in.GetQueryJson()) == 0 {
		// 旧调用方不带视野参数：返回最新的营业中商家。
		return l.listOpenMerchants()
	}
	var query struct {
		West  float64 `json:"west"`
		South float64 `json:"south"`
		East  float64 `json:"east"`
		North float64 `json:"north"`
		Zoom  float64 `json:"zoom"`
	}
	if err := decodeBody(in.GetQueryJson(), &query); err != nil {
		return nil, grpcError(err)
	}
	bounds := location.Bounds{West: query.West, South: query.South, East: query.East, North: query.North}
	if !bounds.Valid() {
		return nil, grpcError(fmt.Errorf("%w: 地图范围无效", domain.ErrInvalidRequest))
	}
	var (
		places    []location.Place
		truncated bool
		resolved  bool
	)
	if l.svcCtx.MerchantGeo != nil {
		items, cut, err := l.svcCtx.MerchantGeo.MapMerchants(l.ctx, bounds, mapMerchantsLimit)
		if err != nil {
			l.Errorf("mongo merchant_geo viewport query failed, falling back to mysql: %v", err)
		} else {
			places, truncated, resolved = items, cut, true
		}
	}
	if !resolved {
		if l.svcCtx.Merchants == nil {
			return nil, grpcError(domain.ErrNotFound)
		}
		items, err := l.svcCtx.Merchants.MapMerchants(l.ctx, bounds, mapMerchantsLimit)
		if err != nil {
			return nil, grpcError(err)
		}
		places, truncated = items, len(items) >= mapMerchantsLimit
	}
	return jsonReply(location.MerchantMap{Data: wrapMapMerchants(places), Truncated: truncated, CoordinateSystem: "WGS84"})
}

func (l *MapMerchantsLogic) listOpenMerchants() (*pb.JsonReply, error) {
	profiles, err := l.svcCtx.MerchantSvc.List(l.ctx, "OPEN", repository.Page{Limit: mapMerchantsLimit})
	if err != nil {
		return nil, grpcError(err)
	}
	places := make([]location.Place, 0, len(profiles))
	for _, profile := range profiles {
		places = append(places, location.Place{
			ID:               profile.ID,
			Source:           "merchant",
			Name:             profile.Name,
			Category:         "MERCHANT",
			Address:          profile.Address,
			Location:         location.Point{Latitude: profile.Latitude, Longitude: profile.Longitude},
			CoordinateSystem: "WGS84",
			AMAPPOIID:        profile.AMAPPOIID,
		})
	}
	return jsonReply(location.MerchantMap{Data: wrapMapMerchants(places), CoordinateSystem: "WGS84"})
}

func wrapMapMerchants(places []location.Place) []location.MapMerchant {
	data := make([]location.MapMerchant, 0, len(places))
	for _, place := range places {
		data = append(data, location.MapMerchant{Place: place})
	}
	return data
}
