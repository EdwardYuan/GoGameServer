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
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
)

// 同一 Game 的 Login 和 DB 调用共用请求编号与服务目录。
type serviceRPC struct {
	game      string
	send      func([]byte) error
	directory service_common.Directory
	next      atomic.Uint64
	calls     sync.Map
	observer  *service_common.ServerCommon
}

type pendingCall struct {
	target   string
	response int32
	reply    chan *pb.ProtoInternal
}

func (c *serviceRPC) start(game, endpoint string, send func([]byte) error) error {
	c.game, c.send = game, send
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
	if msg.Dst != c.game || msg.Src != call.target || (msg.Cmd != call.response && msg.Cmd != pb.InternalRouteFailure) {
		return
	}
	select {
	case call.reply <- msg:
	default:
	}
}

func (c *serviceRPC) call(ctx context.Context, target string, cmd, response int32, data []byte) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return nil, context.DeadlineExceeded
	}
	id := c.next.Add(1)
	msg := &pb.ProtoInternal{Cmd: cmd, Src: c.game, Dst: target, RequestId: id, DeadlineUnixMilli: deadline.UnixMilli(), Data: data}
	service_common.SetRequestOrigin(ctx, msg)
	started := time.Now()
	outcome := "encode_error"
	defer func() { c.observer.Observe(msg, "game_rpc", outcome, started) }()
	packet, err := codec.EncodeMessage(msg)
	if err != nil {
		return nil, err
	}
	call := &pendingCall{target, response, make(chan *pb.ProtoInternal, 1)}
	c.calls.Store(id, call)
	defer c.calls.Delete(id)
	if err = c.send(packet); err != nil {
		outcome = "send_error"
		return nil, err
	}
	select {
	case <-ctx.Done():
		outcome = "canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			outcome = "deadline"
		}
		return nil, ctx.Err()
	case reply := <-call.reply:
		outcome = service_common.RouteOutcome(reply.Status)
		if reply.Status == pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED {
			return nil, context.DeadlineExceeded
		}
		if reply.Cmd != response || reply.Status != pb.RouteStatus_ROUTE_OK {
			return nil, errors.New("内部服务不可用")
		}
		return reply.Data, nil
	}
}
