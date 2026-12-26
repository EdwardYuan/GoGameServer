package service_game

import (
	"context"
	"errors"
	"time"

	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

// 只有业务循环能修改 pending 和会话；工作协程只投递认证结果。
type loginAttempt struct {
	conn             connectionID
	order, requestID uint64
	seq              int32
	send             func([]byte) error
	ctx              context.Context
	cancel           context.CancelFunc
}

type loginResult struct {
	attempt *loginAttempt
	player  string
	err     error
}

func (s *playerSessions) cancelLogin(conn connectionID) {
	if attempt := s.pending[conn]; attempt != nil {
		delete(s.pending, conn)
		attempt.cancel()
	}
}

func (gs *GameServer) beginLogin(conn connectionID, credential string, seq int32, requestID uint64, send func([]byte) error) proto.Message {
	s := gs.sessions
	if _, revoked := s.revoked[conn]; revoked {
		return &sessionpb.Rejection{Code: "connection_replaced"}
	}
	if len(credential) == 0 || len(credential) > 512 {
		return &sessionpb.Rejection{Code: "invalid_credentials"}
	}
	if s.pending[conn] != nil {
		return &sessionpb.Rejection{Code: "login_pending"}
	}
	select {
	case s.slots <- struct{}{}:
	default:
		return &sessionpb.Rejection{Code: "auth_unavailable"}
	}
	ctx, cancel := context.WithTimeout(gs.ctx, 2*time.Second)
	s.loginOrder++
	a := &loginAttempt{conn: conn, order: s.loginOrder, seq: seq, requestID: requestID, send: send, ctx: ctx, cancel: cancel}
	s.pending[conn] = a
	gs.authWorkers.Go(func() {
		defer func() { <-s.slots }()
		player, err := s.verify(ctx, credential)
		result := &loginResult{attempt: a, player: player, err: err}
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
	delete(gs.sessions.pending, a.conn)
	defer a.cancel()
	deadline, _ := a.ctx.Deadline()
	var response proto.Message
	switch {
	case !time.Now().Before(deadline) || a.ctx.Err() != nil || errors.Is(result.err, context.DeadlineExceeded):
		response = &sessionpb.Rejection{Code: "auth_timeout"}
	case errors.Is(result.err, ErrInvalidCredentials):
		response = &sessionpb.Rejection{Code: "invalid_credentials"}
	case result.err != nil || result.player == "" || len(result.player) > 128:
		response = &sessionpb.Rejection{Code: "auth_unavailable"}
	default:
		response = gs.bindPlayer(a, result.player)
	}
	return sendClientMessage(a.conn, a.seq, response, a.requestID, a.send)
}
