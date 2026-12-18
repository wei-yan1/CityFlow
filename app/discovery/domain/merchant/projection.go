package merchant

import "time"

// ProjectionEventType 是 Discovery 写入 outbox 的商家地图投影事件类型。
// 它同时是 Kafka topic（或 RabbitMQ 路由键），Discovery 的 merchant-geo
// 消费组把它投影到 MongoDB 的 merchant_geo 集合。
const ProjectionEventType = "merchant.changed.v1"

const (
	ProjectionActionUpsert  = "upsert"
	ProjectionActionArchive = "archive"
)

// ProjectionEvent 是 merchant_geo 文档的唯一来源。Discovery 在修改
// merchant_profiles 的同一个 MySQL 事务里把它写进 discovery_outbox，因此
// 事件里的 SourceVersion（merchant_profiles.revision）单调递增；消费者按
// 版本保护写入，乱序到达的旧事件不会覆盖更新的状态。
type ProjectionEvent struct {
	MerchantID     string    `json:"merchant_id"`
	Action         string    `json:"action"`
	SourceVersion  int64     `json:"source_version"`
	Name           string    `json:"name"`
	Address        string    `json:"address"`
	Category       string    `json:"category"`
	ServiceTypes   []string  `json:"service_types,omitempty"`
	BusinessStatus string    `json:"business_status"`
	AMAPPOIID      string    `json:"amap_poi_id,omitempty"`
	Latitude       float64   `json:"latitude"`
	Longitude      float64   `json:"longitude"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// NewProjectionUpsert 从商家档案生成一次 upsert 事件。
func NewProjectionUpsert(p Profile) ProjectionEvent {
	return ProjectionEvent{
		MerchantID:     p.ID,
		Action:         ProjectionActionUpsert,
		SourceVersion:  p.Revision,
		Name:           p.Name,
		Address:        p.Address,
		Category:       p.Category(),
		ServiceTypes:   append([]string(nil), p.ServiceTypes...),
		BusinessStatus: p.BusinessStatus,
		AMAPPOIID:      p.AMAPPOIID,
		Latitude:       p.Latitude,
		Longitude:      p.Longitude,
		UpdatedAt:      p.UpdatedAt,
	}
}

// NewProjectionArchive 生成归档事件；归档后商家资料可能已经不再携带最新
// 名称，所以只要求 id、版本和动作。
func NewProjectionArchive(id string, revision int64, updatedAt time.Time) ProjectionEvent {
	return ProjectionEvent{
		MerchantID:    id,
		Action:        ProjectionActionArchive,
		SourceVersion: revision,
		UpdatedAt:     updatedAt,
	}
}
