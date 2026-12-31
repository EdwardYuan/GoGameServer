package service_game

import (
	"context"
	"errors"
	"sync/atomic"

	"GoGameServer/src/pb"
	"google.golang.org/protobuf/proto"
)

// EnableBusinessRPC 在 Game 启动前启用业务 RPC。
func (gs *GameServer) EnableBusinessRPC() {
	gs.businessRPC = true
}

// CallBusiness 通过逻辑服务名发起一次有界 RPC，应从工作协程调用。
func (gs *GameServer) CallBusiness(ctx context.Context, service, operation string, req, res proto.Message) error {
	if !gs.businessRPC || gs.Draining() {
		return ErrBusinessNotDelivered
	}
	return gs.rpc.callBusiness(ctx, service, operation, req, res)
}

func (c *serviceRPC) callBusiness(ctx context.Context, service, operation string, req, res proto.Message) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.Join(ErrBusinessNotDelivered, context.DeadlineExceeded)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrBusinessNotDelivered, err)
	}
	if service == "" || operation == "" {
		return ErrBusinessNotDelivered
	}
	sequence, ok := c.balance.Load(service)
	if !ok {
		sequence, _ = c.balance.LoadOrStore(service, new(atomic.Uint64))
	}
	target := c.directory.RoundRobin(service, sequence.(*atomic.Uint64).Add(1)-1)
	if target == "" {
		return ErrBusinessNotDelivered
	}
	data, err := proto.Marshal(req)
	if err != nil {
		return errors.Join(ErrBusinessNotDelivered, err)
	}
	data, err = c.callOperation(ctx, target, pb.InternalBusinessRequest, pb.InternalBusinessResponse, data, false, operation)
	if err != nil {
		if errors.Is(err, ErrDownstreamBusy) || (errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrBusinessResultUnknown)) {
			return errors.Join(ErrBusinessNotDelivered, err)
		}
		return err
	}
	if err := proto.Unmarshal(data, res); err != nil {
		return errors.Join(ErrBusinessResultUnknown, err)
	}
	return nil
}
