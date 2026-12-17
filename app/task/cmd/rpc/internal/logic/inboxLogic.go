package logic

import (
	"context"

	"cityflow/app/task/cmd/rpc/internal/svc"
	taskpb "cityflow/app/task/cmd/rpc/pb"

	"github.com/zeromicro/go-zero/core/logx"
)

// InboxListLogic serves GET /api/v1/notifications. The caller identity comes
// from the auth interceptor; the body only carries paging options.
type InboxListLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewInboxListLogic(ctx context.Context, svcCtx *svc.ServiceContext) *InboxListLogic {
	return &InboxListLogic{ctx: ctx, svcCtx: svcCtx, Logger: logx.WithContext(ctx)}
}

type inboxListBody struct {
	UnreadOnly bool   `json:"unread_only"`
	Cursor     string `json:"cursor"`
	Limit      int    `json:"limit"`
}

func (l *InboxListLogic) List(in *taskpb.JsonBody) (*taskpb.JsonReply, error) {
	claims, err := claims(l.ctx)
	if err != nil {
		return nil, err
	}
	var body inboxListBody
	if len(in.GetBodyJson()) > 0 {
		if err := decodeBody(in.GetBodyJson(), &body); err != nil {
			return nil, err
		}
	}
	result, err := l.svcCtx.Inbox.List(l.ctx, claims.Subject, body.UnreadOnly, body.Cursor, body.Limit)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	encoded, err := encodeBody(result)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	return &taskpb.JsonReply{BodyJson: encoded}, nil
}

// InboxUnreadLogic serves GET /api/v1/notifications/unread.
type InboxUnreadLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewInboxUnreadLogic(ctx context.Context, svcCtx *svc.ServiceContext) *InboxUnreadLogic {
	return &InboxUnreadLogic{ctx: ctx, svcCtx: svcCtx, Logger: logx.WithContext(ctx)}
}

func (l *InboxUnreadLogic) Unread(_ *taskpb.Empty) (*taskpb.JsonReply, error) {
	claims, err := claims(l.ctx)
	if err != nil {
		return nil, err
	}
	count, err := l.svcCtx.Inbox.Unread(l.ctx, claims.Subject)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	encoded, err := encodeBody(map[string]int{"unread": count})
	if err != nil {
		return nil, grpcTaskError(err)
	}
	return &taskpb.JsonReply{BodyJson: encoded}, nil
}

// InboxMarkReadLogic serves POST /api/v1/notifications/read.
type InboxMarkReadLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewInboxMarkReadLogic(ctx context.Context, svcCtx *svc.ServiceContext) *InboxMarkReadLogic {
	return &InboxMarkReadLogic{ctx: ctx, svcCtx: svcCtx, Logger: logx.WithContext(ctx)}
}

type inboxMarkBody struct {
	IDs []string `json:"ids"`
	All bool     `json:"all"`
}

func (l *InboxMarkReadLogic) MarkRead(in *taskpb.JsonBody) (*taskpb.JsonReply, error) {
	claims, err := claims(l.ctx)
	if err != nil {
		return nil, err
	}
	var body inboxMarkBody
	if len(in.GetBodyJson()) > 0 {
		if err := decodeBody(in.GetBodyJson(), &body); err != nil {
			return nil, err
		}
	}
	result, err := l.svcCtx.Inbox.MarkRead(l.ctx, claims.Subject, body.IDs, body.All)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	encoded, err := encodeBody(result)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	return &taskpb.JsonReply{BodyJson: encoded}, nil
}
