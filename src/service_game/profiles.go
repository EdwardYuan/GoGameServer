package service_game

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"GoGameServer/src/game"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"

	"google.golang.org/protobuf/proto"
)

const storageTimeout = 2 * time.Second

type profileJob struct {
	player     string             // 玩家名称
	session    *playerSession     // 玩家会话
	loginOrder uint64             // 登录顺序
	conn       connectionID       // 连接 ID
	seq        int32              // 序列编号
	requestID  uint64             // 请求 ID
	send       func([]byte) error // 发送消息
	change     *sessionpb.SetName // 名称变更
	result     game.Profile       // 结果
	err        error              // 错误
	started    time.Time          // 开始时间
}

func storageRejection(err error, expired bool) *sessionpb.Rejection {
	code := "storage_unavailable"
	if errors.Is(err, ErrStorageResultUnknown) {
		code = "storage_result_unknown"
	} else if errors.Is(err, ErrStorageWriteAuthorityLost) {
		code = "storage_write_authority_lost"
	} else if errors.Is(err, ErrDownstreamBusy) {
		code = "storage_busy"
	} else if expired || errors.Is(err, context.DeadlineExceeded) {
		code = "storage_timeout"
	} else if errors.Is(err, game.ErrConflict) {
		code = "profile_conflict"
	}
	return &sessionpb.Rejection{Code: code}
}

func (gs *GameServer) beginProfile(s *playerSession, body proto.Message, seq int32, id uint64, send func([]byte) error) proto.Message {
	if gs.store == nil {
		return &sessionpb.Rejection{Code: "storage_disabled"}
	}
	if gs.pendingProfiles[s.player] != nil || len(gs.pendingProfiles) >= cap(gs.profileResults) {
		gs.Observe(nil, "game_storage_admission", "overloaded", time.Now())
		return &sessionpb.Rejection{Code: "storage_busy"}
	}
	change, _ := body.(*sessionpb.SetName)
	if change != nil {
		name := change.Name
		if name == "" || name != strings.TrimSpace(name) || utf8.RuneCountInString(name) > 24 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return &sessionpb.Rejection{Code: "invalid_name"}
		}
		if change.ExpectedRevision == math.MaxUint64 {
			return &sessionpb.Rejection{Code: "profile_conflict"}
		}
	}
	select {
	case gs.profileSlots <- struct{}{}:
	default:
		gs.Observe(nil, "game_storage_admission", "overloaded", time.Now())
		return &sessionpb.Rejection{Code: "storage_busy"}
	}
	j := &profileJob{player: s.player, session: s, loginOrder: s.loginOrder, conn: s.conn, seq: seq, requestID: id, send: send, change: change, started: time.Now()}
	gs.pendingProfiles[s.player] = j
	// 已受理的写入独立于连接和 Game 的取消信号，停机时留出有限时间等待确认。
	ctx, cancel := context.WithTimeout(service_common.WithRequestOrigin(context.Background(), j.conn.gate, id), storageTimeout)
	go func() {
		defer cancel()
		if change != nil {
			j.result, j.err = gs.store.Save(ctx, j.player, change.ExpectedRevision, change.Name)
		} else {
			j.result, j.err = gs.store.Load(ctx, j.player)
		}
		gs.observeIO("game_storage_execute", j.started, ctx, j.err)
		<-gs.profileSlots
		// 正常运行时与断线消息保持入队顺序；停机时改投有界排空通道。
		select {
		case gs.recvChan <- proxyRequest{profile: j}:
		case <-gs.ctx.Done():
			gs.profileResults <- j
		}
	}()
	return nil
}

func (gs *GameServer) finishProfile(j *profileJob) {
	delete(gs.pendingProfiles, j.player)
	s := gs.sessions.connected[j.conn]
	if s != j.session || s.loginOrder != j.loginOrder || !time.Now().Before(s.expires) {
		gs.observeProfile(j, "stale_session")
		return
	}
	var reply proto.Message
	if j.err != nil {
		reply = storageRejection(j.err, false)
		if !errors.Is(j.err, game.ErrConflict) {
			slog.Error("玩家存档操作失败", "player", j.player, "request", j.requestID, "save", j.change != nil, "shutdown", gs.ctx.Err() != nil, "error", j.err)
		}
	} else {
		p := s.agent.Player()
		if j.result.Revision >= p.Revision {
			p.Name, p.Revision = j.result.Name, j.result.Revision
		}
		reply = &sessionpb.Profile{Name: j.result.Name, Revision: j.result.Revision}
	}
	outcome := "ok"
	if rejection, ok := reply.(*sessionpb.Rejection); ok {
		outcome = rejection.Code
	}
	if err := sendClientMessage(j.conn, j.seq, reply, j.requestID, j.send); err != nil {
		outcome = "send_error"
		lib.LogIfError(err, "发送存档结果失败")
	}
	gs.observeProfile(j, outcome)
	if errors.Is(j.err, ErrStorageWriteAuthorityLost) && gs.sessions.connected[j.conn] == s {
		lib.LogIfError(closeClient(j.conn, j.send), "关闭失去写入权的连接")
		gs.sessions.expire(s)
	}
}

func (gs *GameServer) observeIO(operation string, started time.Time, ctx context.Context, err error) {
	outcome := "ok"
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		outcome = "deadline"
	case errors.Is(err, ErrDownstreamBusy):
		outcome = "overloaded"
	case err != nil:
		outcome = "error"
	}
	gs.Observe(nil, operation, outcome, started)
}

func (gs *GameServer) observeProfile(j *profileJob, outcome string) {
	gs.Observe(&pb.ProtoInternal{Cmd: pb.InternalGameToProxy, Src: gs.serviceName(), Dst: j.conn.gate,
		SessionId: j.conn.id, RequestId: j.requestID, ClientSeq: j.seq}, "game_profile", outcome, j.started)
}

func (gs *GameServer) drainProfiles() {
	timer := time.NewTimer(storageTimeout + 250*time.Millisecond)
	defer timer.Stop()
	// 停机前已入队的断线通知应先于取消信号触发的完成回投。
	for range len(gs.recvChan) {
		gs.handleDrainRequest(<-gs.recvChan)
	}
	for len(gs.pendingProfiles) > 0 {
		select {
		case j := <-gs.profileResults:
			gs.finishProfile(j)
		case request := <-gs.recvChan:
			gs.handleDrainRequest(request)
		case <-timer.C:
			for _, j := range gs.pendingProfiles {
				gs.observeProfile(j, "drain_timeout")
				slog.Error("停机等待存档超时", "player", j.player, "request", j.requestID, "save", j.change != nil)
			}
			return
		}
	}
}

func (gs *GameServer) handleDrainRequest(request proxyRequest) {
	switch {
	case request.profile != nil:
		gs.finishProfile(request.profile)
	case request.msg != nil && request.msg.Cmd == pb.InternalClientDisconnected:
		gs.onMessageReceived(request.msg, request.send)
	default:
		gs.rejectDuringDrain(request.msg, request.send)
	}
}
