package logic

import (
	"context"

	"cityflow/app/task/cmd/rpc/internal/svc"
	taskpb "cityflow/app/task/cmd/rpc/pb"
	"cityflow/internal/common/auth"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ClaimLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewClaimLogic(ctx context.Context, svcCtx *svc.ServiceContext) *ClaimLogic {
	return &ClaimLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

// 【抢单链路 3/5 · RPC】
// 到这一层，抢单还只是“确认你是骑手 + 把任务 id 往下传”，没有加锁、没有事务。
// claims.Subject 来自 context 里的 JWT，前端没法伪造 worker_id。
// 真正的并发判定在下一站 Store.Claim 的 CAS UPDATE；这层只把领域错误翻成 gRPC 码。
// Claim 这一层很薄：只确认“调用者是骑手”，然后把服务端解出的用户 id 传下去。
// claims.Subject 来自 context 里的 JWT，前端传什么都改不了它，伪造 worker_id 在这里就断了。
// 并发判定不在这里，在 Store.Claim 那条 CAS UPDATE；这里只负责把领域错误翻成 gRPC 码
// （ErrConflict -> FailedPrecondition，网关再翻成 409）。
func (l *ClaimLogic) Claim(in *taskpb.ClaimRequest) (*taskpb.TaskReply, error) {
	claims, err := claims(l.ctx)
	if err != nil {
		return nil, err
	}
	if err := requireRole(auth.RoleRider, claims.Role); err != nil {
		return nil, err
	}
	item, err := l.svcCtx.Tasks.Claim(l.ctx, in.GetId(), claims.Subject)
	if err != nil {
		return nil, grpcTaskError(err)
	}
	body, err := encodeBody(item)
	if err != nil {
		return nil, status.Error(codes.Internal, "could not encode task")
	}
	return &taskpb.TaskReply{BodyJson: body}, nil
}
