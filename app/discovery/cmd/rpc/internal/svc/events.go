package svc

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"cityflow/app/discovery/domain/merchant"
	"cityflow/internal/platform/messaging"
	"cityflow/internal/platform/mq"
)

// StartEvents 启动 Discovery 的后台消费：点赞计数投影、商家地图投影，以及
// 商家 outbox 中继。消费者先启动（各自声明队列），中继再等部署拓扑就绪，
// 避免第一条事件发布会因为没有队列而被 broker 静默丢弃。
func (s *ServiceContext) StartEvents(ctx context.Context) {
	if s == nil {
		return
	}
	if s.Consumer != nil {
		go func() {
			if err := s.Consumer.Consume(ctx, "", nil, s.handleLikeProjection); err != nil && ctx.Err() == nil {
				log.Printf("discovery like count consumer stopped: %v", err)
			}
		}()
	}
	if s.MerchantConsumer != nil {
		go func() {
			if err := s.MerchantConsumer.Consume(ctx, "", nil, s.handleMerchantProjection); err != nil && ctx.Err() == nil {
				log.Printf("discovery merchant projection consumer stopped: %v", err)
			}
		}()
	}
	if s.Relay != nil {
		go func() {
			if err := mq.WaitTopology(ctx, s.MQURL, mq.CityFlowTopology(), 2*time.Second); err != nil {
				if ctx.Err() == nil {
					log.Printf("discovery outbox relay not started: %v", err)
				}
				return
			}
			s.Relay.Run(ctx)
		}()
	}
}

type likeCountItem struct {
	BizID      string `json:"bizId"`
	LikedTimes int64  `json:"likedTimes"`
}

func (s *ServiceContext) handleLikeProjection(ctx context.Context, msg messaging.Message) error {
	targetType := ""
	switch msg.Type {
	case "PLACE_REVIEW.times.changed":
		targetType = "PLACE_REVIEW"
	case "PLACE_COMMENT.times.changed":
		targetType = "PLACE_COMMENT"
	default:
		return nil
	}
	var items []likeCountItem
	if err := json.Unmarshal(msg.Payload, &items); err != nil {
		return fmt.Errorf("decode like count batch: %w", err)
	}
	if len(items) == 0 {
		return nil
	}
	counts := make(map[string]int64, len(items))
	for _, item := range items {
		if item.BizID == "" {
			continue
		}
		counts[item.BizID] = item.LikedTimes
	}
	if s.Likes == nil {
		return fmt.Errorf("like count projection store is unavailable")
	}
	if err := s.Likes.UpdateLikeCounts(ctx, targetType, counts); err != nil {
		return fmt.Errorf("update %s like_count: %w", targetType, err)
	}
	return nil
}

// handleMerchantProjection 把 merchant.changed.v1 事件应用到 MongoDB 的
// merchant_geo。只写自己的集合；商家详情与评价仍读写 MySQL。
func (s *ServiceContext) handleMerchantProjection(ctx context.Context, msg messaging.Message) error {
	if msg.Type != merchant.ProjectionEventType {
		return nil
	}
	if s.MerchantGeo == nil {
		return fmt.Errorf("merchant geo projection is unavailable")
	}
	var event merchant.ProjectionEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		return fmt.Errorf("decode %s: %w", msg.Type, err)
	}
	if event.MerchantID == "" {
		event.MerchantID = msg.AggregateID
	}
	return s.MerchantGeo.Apply(ctx, event)
}
