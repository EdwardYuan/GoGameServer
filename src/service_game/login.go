package service_game

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/game"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"

	"google.golang.org/protobuf/proto"
)

// 只有业务循环能修改 pending 和会话；工作协程只投递认证结果。
type loginAttempt struct {
	profile          *game.Profile      // 玩家信息
	conn             connectionID       // 连接 ID
	order, requestID uint64             // 订单和请求 ID
	seq              int32              // 序列编号
	handoff          bool               // 是否移交
	send             func([]byte) error // 发送消息
	ctx              context.Context    // 上下文
	cancel           context.CancelFunc // 取消函数
	started          time.Time          // 开始时间
}

type loginResult struct {
	loaded       *game.Profile // 玩家信息
	attempt      *loginAttempt // 登录尝试
	player       string        // 玩家名称
	err          error         // 错误
	partition    string        // 分区
	ownershipErr error         // 所有权错误
}

func (s *playerSessions) cancelLogin(conn connectionID) {
	if attempt := s.pending[conn]; attempt != nil {
		delete(s.pending, conn)
		attempt.cancel()
	}
}

func (gs *GameServer) beginLogin(conn connectionID, credential string, seq int32, requestID uint64, send func([]byte) error) proto.Message {
	return gs.startLogin(conn, credential, "", seq, requestID, send)
}

func (gs *GameServer) startLogin(conn connectionID, credential, authenticated string, seq int32, requestID uint64, send func([]byte) error) proto.Message {
	s := gs.sessions
	if _, revoked := s.revoked[conn]; revoked {
		return &sessionpb.Rejection{Code: "connection_replaced"}
	}
	if authenticated == "" && (len(credential) == 0 || len(credential) > 512) {
		return &sessionpb.Rejection{Code: "invalid_credentials"}
	}
	if s.pending[conn] != nil {
		return &sessionpb.Rejection{Code: "login_pending"}
	}
	select {
	case s.slots <- struct{}{}:
	default:
		gs.Observe(nil, "game_auth_admission", "overloaded", time.Now())
		return &sessionpb.Rejection{Code: "auth_busy"}
	}
	ctx, cancel := context.WithTimeout(service_common.WithRequestOrigin(gs.ctx, conn.gate, requestID), 2*time.Second)
	s.loginOrder++
	a := &loginAttempt{conn: conn, order: s.loginOrder, seq: seq, requestID: requestID, handoff: authenticated != "",
		send: send, ctx: ctx, cancel: cancel, started: time.Now()}
	s.pending[conn] = a
	gs.authWorkers.Go(func() {
		defer func() { <-s.slots }()
		player := authenticated
		var err error
		if player == "" {
			player, err = s.verify(ctx, credential)
		}
		result := &loginResult{attempt: a, player: player, err: err}
		// 用认证返回的玩家 ID 声明归属，完成前不加载存档或创建会话。
		if gs.ownership != nil && err == nil && player != "" && len(player) <= 128 {
			result.partition, result.ownershipErr = gs.ownership.Resolve(ctx, player, authenticated == "")
			if result.ownershipErr != nil {
				slog.Warn("玩家归属检查失败", "request", requestID, "error", result.ownershipErr)
			}
			err = result.ownershipErr
		}
		gs.observeIO("game_auth_execute", a.started, ctx, err)
		// 与断线事件共用先进先出队列，已处理的断线会使迟到结果失效。
		select {
		case gs.recvChan <- proxyRequest{login: result}:
		case <-gs.ctx.Done():
		}
	})
	return nil
}

func (gs *GameServer) finishLogin(result *loginResult) error {
	a := result.attempt
	if gs.sessions.pending[a.conn] != a || gs.ctx.Err() != nil {
		return nil
	}
	deadline, _ := a.ctx.Deadline()
	expired := !time.Now().Before(deadline) || a.ctx.Err() != nil || errors.Is(result.err, context.DeadlineExceeded)
	var response proto.Message
	switch {
	case gs.ownership != nil && !gs.registration.Current():
		response = &sessionpb.Rejection{Code: "ownership_unavailable"}
	case result.ownershipErr != nil:
		response = &sessionpb.Rejection{Code: "ownership_unavailable"}
	case result.loaded != nil:
		if expired || result.err != nil {
			slog.Warn("登录加载存档失败", "player", result.player, "request", a.requestID, "timeout", expired, "error", result.err)
			response = storageRejection(result.err, expired)
		} else {
			a.profile = result.loaded
			response = gs.bindPlayer(a, result.player)
		}
	case expired:
		response = &sessionpb.Rejection{Code: "auth_timeout"}
	case errors.Is(result.err, ErrInvalidCredentials):
		response = &sessionpb.Rejection{Code: "invalid_credentials"}
	case errors.Is(result.err, ErrDownstreamBusy):
		response = &sessionpb.Rejection{Code: "auth_busy"}
	case result.err != nil || result.player == "" || len(result.player) > 128:
		response = &sessionpb.Rejection{Code: "auth_unavailable"}
	case result.partition != "" && (result.partition != gs.partition || !gs.canAdmitPartition(a.ctx)):
		if a.handoff {
			response = &sessionpb.Rejection{Code: "ownership_unavailable"}
			break
		}
		if gs.sessions.connected[a.conn] != nil {
			response = &sessionpb.Rejection{Code: "connection_already_bound"}
			break
		}
		delete(gs.sessions.pending, a.conn)
		a.cancel()
		packet, err := codec.EncodeMessage(&pb.ProtoInternal{
			Cmd: pb.InternalGameToProxy, Dst: a.conn.gate, SessionId: a.conn.id,
			RequestId: a.requestID, ClientSeq: a.seq,
			LoginPlayer: result.player, LoginPartition: result.partition,
		})
		if err != nil {
			return err
		}
		return a.send(packet)
	default:
		session := gs.sessions.players[result.player]
		if gs.store != nil && (session == nil || !time.Now().Before(session.expires)) {
			if gs.loadProfile(a, result.player) {
				return nil
			}
			response = &sessionpb.Rejection{Code: "storage_busy"}
		} else {
			response = gs.bindPlayer(a, result.player)
		}
	}
	delete(gs.sessions.pending, a.conn)
	a.cancel()
	err := sendClientMessage(a.conn, a.seq, response, a.requestID, a.send)
	outcome := "ok"
	if rejection, ok := response.(*sessionpb.Rejection); ok {
		outcome = rejection.Code
	}
	if err != nil {
		outcome = "send_error"
	}
	gs.Observe(&pb.ProtoInternal{Cmd: pb.InternalGameToProxy, Src: gs.serviceName(), Dst: a.conn.gate,
		SessionId: a.conn.id, RequestId: a.requestID, ClientSeq: a.seq}, "game_login", outcome, a.started)
	return err
}

// 认证成功后单独计时，加载完成前不创建 Agent 或绑定连接。
func (gs *GameServer) loadProfile(a *loginAttempt, id string) bool {
	select {
	case gs.profileSlots <- struct{}{}:
	default:
		gs.Observe(nil, "game_storage_admission", "overloaded", time.Now())
		return false
	}
	a.cancel()
	ctx, cancel := context.WithTimeout(service_common.WithRequestOrigin(gs.ctx, a.conn.gate, a.requestID), storageTimeout)
	a.ctx, a.cancel = ctx, cancel
	gs.authWorkers.Go(func() {
		defer func() { <-gs.profileSlots }()
		started := time.Now()
		p, err := gs.store.Load(ctx, id)
		gs.observeIO("game_storage_execute", started, ctx, err)
		select {
		case gs.recvChan <- proxyRequest{login: &loginResult{attempt: a, player: id, loaded: &p, err: err}}:
		case <-gs.ctx.Done():
		}
	})
	return true
}
