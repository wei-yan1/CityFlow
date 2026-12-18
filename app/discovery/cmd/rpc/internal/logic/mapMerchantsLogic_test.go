package logic

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	merchantservice "cityflow/app/discovery/application/merchant"
	"cityflow/app/discovery/cmd/rpc/internal/svc"
	"cityflow/app/discovery/cmd/rpc/pb"
	"cityflow/app/discovery/domain/merchant"
	"cityflow/app/discovery/repository"
	"cityflow/internal/common/location"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeMerchantGeo struct {
	places    []location.Place
	truncated bool
	err       error
	calls     int
	lastBound location.Bounds
	lastLimit int
	applied   []merchant.ProjectionEvent
}

func (f *fakeMerchantGeo) MapMerchants(_ context.Context, bounds location.Bounds, limit int) ([]location.Place, bool, error) {
	f.calls++
	f.lastBound = bounds
	f.lastLimit = limit
	return f.places, f.truncated, f.err
}

func (f *fakeMerchantGeo) Apply(_ context.Context, event merchant.ProjectionEvent) error {
	f.applied = append(f.applied, event)
	return nil
}

// fakeMerchantRepo 只实现 MapMerchants / ListMerchants；其它方法走嵌入的
// nil 接口，用到时会 panic，正好暴露意外的调用路径。
type fakeMerchantRepo struct {
	repository.MerchantRepository
	mapPlaces   []location.Place
	mapErr      error
	mapCalls    int
	mapBounds   location.Bounds
	mapLimit    int
	listResults []*merchant.Profile
	listStatus  string
	listLimit   int
}

func (f *fakeMerchantRepo) MapMerchants(_ context.Context, bounds location.Bounds, limit int) ([]location.Place, error) {
	f.mapCalls++
	f.mapBounds = bounds
	f.mapLimit = limit
	return f.mapPlaces, f.mapErr
}

func (f *fakeMerchantRepo) ListMerchants(_ context.Context, status string, page repository.Page) ([]*merchant.Profile, error) {
	f.listStatus = status
	f.listLimit = page.Limit
	return f.listResults, nil
}

const guilinViewport = `{"west":110.2,"south":25.2,"east":110.4,"north":25.36,"zoom":13}`

func decodeMerchantMap(t *testing.T, reply *pb.JsonReply) location.MerchantMap {
	t.Helper()
	var out location.MerchantMap
	if err := json.Unmarshal(reply.GetBodyJson(), &out); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return out
}

func TestMapMerchantsReadsMongoProjection(t *testing.T) {
	geo := &fakeMerchantGeo{
		places: []location.Place{{
			ID: "m-1", Name: "桂电便利店", Category: "MERCHANT", Address: "金鸡路1号",
			Location: location.Point{Latitude: 25.2867, Longitude: 110.3322},
		}},
		truncated: true,
	}
	repo := &fakeMerchantRepo{}
	svcCtx := &svc.ServiceContext{MerchantGeo: geo, Merchants: repo}

	reply, err := NewMapMerchantsLogic(context.Background(), svcCtx).MapMerchants(&pb.QueryRequest{QueryJson: []byte(guilinViewport)})
	if err != nil {
		t.Fatalf("MapMerchants: %v", err)
	}
	if repo.mapCalls != 0 {
		t.Fatalf("mysql fallback should not run when mongo projection succeeds, got %d calls", repo.mapCalls)
	}
	if geo.calls != 1 {
		t.Fatalf("mongo projection calls = %d, want 1", geo.calls)
	}
	wantBounds := location.Bounds{West: 110.2, South: 25.2, East: 110.4, North: 25.36}
	if geo.lastBound != wantBounds {
		t.Fatalf("bounds = %+v, want %+v", geo.lastBound, wantBounds)
	}
	if geo.lastLimit != mapMerchantsLimit {
		t.Fatalf("limit = %d, want %d", geo.lastLimit, mapMerchantsLimit)
	}
	body := decodeMerchantMap(t, reply)
	if len(body.Data) != 1 || body.Data[0].ID != "m-1" || body.Data[0].Category != "MERCHANT" {
		t.Fatalf("unexpected data: %+v", body.Data)
	}
	if !body.Truncated || body.CoordinateSystem != "WGS84" {
		t.Fatalf("truncated=%v coordinate_system=%q", body.Truncated, body.CoordinateSystem)
	}
}

func TestMapMerchantsFallsBackToMySQLWithoutMongo(t *testing.T) {
	repo := &fakeMerchantRepo{mapPlaces: []location.Place{{ID: "m-2", Name: "MySQL 商家"}}}
	svcCtx := &svc.ServiceContext{Merchants: repo}

	reply, err := NewMapMerchantsLogic(context.Background(), svcCtx).MapMerchants(&pb.QueryRequest{QueryJson: []byte(guilinViewport)})
	if err != nil {
		t.Fatalf("MapMerchants: %v", err)
	}
	if repo.mapCalls != 1 {
		t.Fatalf("mysql fallback calls = %d, want 1", repo.mapCalls)
	}
	wantBounds := location.Bounds{West: 110.2, South: 25.2, East: 110.4, North: 25.36}
	if repo.mapBounds != wantBounds || repo.mapLimit != mapMerchantsLimit {
		t.Fatalf("fallback args = %+v limit %d", repo.mapBounds, repo.mapLimit)
	}
	body := decodeMerchantMap(t, reply)
	if len(body.Data) != 1 || body.Data[0].ID != "m-2" || body.Truncated {
		t.Fatalf("unexpected fallback payload: %+v", body)
	}
}

func TestMapMerchantsFallsBackToMySQLWhenMongoErrors(t *testing.T) {
	geo := &fakeMerchantGeo{err: errors.New("mongo down")}
	repo := &fakeMerchantRepo{mapPlaces: []location.Place{{ID: "m-3", Name: "回退商家"}}}
	svcCtx := &svc.ServiceContext{MerchantGeo: geo, Merchants: repo}

	reply, err := NewMapMerchantsLogic(context.Background(), svcCtx).MapMerchants(&pb.QueryRequest{QueryJson: []byte(guilinViewport)})
	if err != nil {
		t.Fatalf("MapMerchants: %v", err)
	}
	if geo.calls != 1 || repo.mapCalls != 1 {
		t.Fatalf("calls mongo=%d mysql=%d, want 1/1", geo.calls, repo.mapCalls)
	}
	if body := decodeMerchantMap(t, reply); len(body.Data) != 1 || body.Data[0].ID != "m-3" {
		t.Fatalf("unexpected fallback payload: %+v", body)
	}
}

func TestMapMerchantsRejectsInvalidBounds(t *testing.T) {
	geo := &fakeMerchantGeo{}
	repo := &fakeMerchantRepo{}
	svcCtx := &svc.ServiceContext{MerchantGeo: geo, Merchants: repo}
	// 东西颠倒且跨度过大，bounds.Valid() 必须拒绝。
	bad := `{"west":110.6,"south":25.2,"east":110.1,"north":25.36}`

	_, err := NewMapMerchantsLogic(context.Background(), svcCtx).MapMerchants(&pb.QueryRequest{QueryJson: []byte(bad)})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument (err=%v)", status.Code(err), err)
	}
	if geo.calls != 0 || repo.mapCalls != 0 {
		t.Fatalf("stores must not be queried for invalid bounds: mongo=%d mysql=%d", geo.calls, repo.mapCalls)
	}
}

func TestMapMerchantsLegacyListingWithoutViewport(t *testing.T) {
	repo := &fakeMerchantRepo{listResults: []*merchant.Profile{{
		ID: "m-4", Name: "旧调用商家", Address: "中山路", Latitude: 25.27, Longitude: 110.29,
	}}}
	svcCtx := &svc.ServiceContext{MerchantSvc: merchantservice.NewMerchantService(repo, nil)}

	reply, err := NewMapMerchantsLogic(context.Background(), svcCtx).MapMerchants(&pb.QueryRequest{})
	if err != nil {
		t.Fatalf("MapMerchants: %v", err)
	}
	if repo.listStatus != "OPEN" || repo.listLimit != mapMerchantsLimit {
		t.Fatalf("legacy list status=%q limit=%d", repo.listStatus, repo.listLimit)
	}
	body := decodeMerchantMap(t, reply)
	if len(body.Data) != 1 || body.Data[0].ID != "m-4" || body.Data[0].Location.Latitude != 25.27 {
		t.Fatalf("unexpected legacy payload: %+v", body)
	}
}
