package service_game

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/game"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
)

// ErrDownstreamBusy means the request was rejected before execution.
var ErrDownstreamBusy = errors.New("内部服务未受理：容量已满")

// ErrStorageResultUnknown means a write may already have committed.
var ErrStorageResultUnknown = errors.New("存储操作结果未知")

var ErrStorageWriteAuthorityLost = errors.New("存储操作已失去写入权")

var ErrBusinessResultUnknown = errors.New("业务 RPC 结果未知")
var ErrBusinessNotDelivered = errors.New("业务 RPC 未送达")

const maxStorageInFlight = 16

// 同一 Game 的 Login 和 DB 调用共用请求编号与服务目录。
type serviceRPC struct {
	game      string                       // 游戏名称
	send      func([]byte) error           // 发送消息
	directory service_common.Directory     // 服务目录
	next      atomic.Uint64                // 下一个请求编号
	calls     sync.Map                     // 正在进行的调用
	observer  *service_common.ServerCommon // 观察者
	storage   chan struct{}                // 存储通道
	business  chan struct{}                // 业务通道
	balance   sync.Map                     // 逻辑服务名 -> *atomic.Uint64
}

type pendingCall struct {
	target    string                 // 目标服务
	operation string                 // 操作
	response  int32                  // 响应码
	reply     chan *pb.ProtoInternal // 回复通道
}

// 启动服务，初始化 RPC 状态。
func (c *serviceRPC) start(game, endpoint string, send func([]byte) error) error {
	c.game, c.send = game, send
	c.storage = make(chan struct{}, maxStorageInFlight)
	c.business = make(chan struct{}, 16)
	// 新进程从随机编号起步，避免重启前的迟到响应匹配到新请求。
	var seed [8]byte
	rand.Read(seed[:])
	c.next.Store(binary.BigEndian.Uint64(seed[:]) >> 1)
	return c.directory.Start(endpoint)
}

func (c *serviceRPC) receive(msg *pb.ProtoInternal) {
	v, ok := c.calls.Load(msg.RequestId)
	if !ok {
		return
	}
	call := v.(*pendingCall)
	if msg.Dst != c.game || msg.Src != call.target || msg.Operation != call.operation ||
		(msg.Cmd != call.response && msg.Cmd != pb.InternalRouteFailure) {
		return
	}
	select {
	case call.reply <- msg:
	default:
	}
}

func (c *serviceRPC) call(ctx context.Context, target string, cmd, response int32, data []byte, mayWrite bool) ([]byte, error) {
	return c.callOperation(ctx, target, cmd, response, data, mayWrite, "")
}

func (c *serviceRPC) callOperation(ctx context.Context, target string, cmd, response int32, data []byte, mayWrite bool, operation string) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return nil, context.DeadlineExceeded
	}
	id := c.next.Add(1)
	msg := &pb.ProtoInternal{Cmd: cmd, Src: c.game, Dst: target, RequestId: id, DeadlineUnixMilli: deadline.UnixMilli(), Data: data, Operation: operation}
	service_common.SetRequestOrigin(ctx, msg)
	started := time.Now()
	outcome := "encode_error"
	defer func() { c.observer.Observe(msg, "game_rpc", outcome, started) }()
	slots := c.storage
	if operation != "" {
		slots = c.business
	}
	if cmd == pb.InternalProfileRequest || operation != "" {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			outcome = "overloaded"
			return nil, ErrDownstreamBusy
		}
	}
	packet, err := codec.EncodeMessage(msg)
	if err != nil {
		return nil, err
	}
	call := &pendingCall{target, operation, response, make(chan *pb.ProtoInternal, 1)}
	c.calls.Store(id, call)
	defer c.calls.Delete(id)
	if err = c.send(packet); err != nil {
		if errors.Is(err, service_common.ErrProxyQueueFull) {
			outcome = "overloaded"
			return nil, ErrDownstreamBusy
		}
		outcome = "send_error"
		if operation != "" {
			return nil, errors.Join(ErrBusinessNotDelivered, err)
		}
		return nil, err
	}
	select {
	case <-ctx.Done():
		outcome = "canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			outcome = "deadline"
		}
		if operation != "" {
			return nil, errors.Join(ErrBusinessResultUnknown, ctx.Err())
		}
		if mayWrite {
			return nil, errors.Join(ErrStorageResultUnknown, ctx.Err())
		}
		return nil, ctx.Err()
	case reply := <-call.reply:
		outcome = service_common.RouteOutcome(reply.Status)
		if reply.Status == pb.RouteStatus_ROUTE_OVERLOADED {
			return nil, ErrDownstreamBusy
		}
		if reply.Status == pb.RouteStatus_ROUTE_RESULT_UNKNOWN {
			if operation != "" {
				return nil, ErrBusinessResultUnknown
			}
			return nil, ErrStorageResultUnknown
		}
		if cmd == pb.InternalProfileRequest && reply.Cmd == response {
			switch reply.Status {
			case pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST:
				return nil, ErrStorageWriteAuthorityLost
			case pb.RouteStatus_ROUTE_STORAGE_CONFLICT:
				return nil, game.ErrConflict
			}
		}
		if reply.Status == pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED {
			return nil, context.DeadlineExceeded
		}
		if reply.Cmd != response || reply.Status != pb.RouteStatus_ROUTE_OK {
			if operation != "" {
				return nil, ErrBusinessNotDelivered
			}
			return nil, errors.New("内部服务不可用")
		}
		return reply.Data, nil
	}
}
