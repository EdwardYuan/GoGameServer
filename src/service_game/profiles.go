package service_game

import (
	"context"
	"errors"
	"log/slog"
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
	player    string
	session   *playerSession
	conn      connectionID
	seq       int32
	requestID uint64
	send      func([]byte) error
	change    *sessionpb.SetName
	result    game.Profile
	err       error
	started   time.Time
}

func storageRejection(err error, expired bool) *sessionpb.Rejection {
	code := "storage_unavailable"
	if expired || errors.Is(err, context.DeadlineExceeded) {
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
		return &sessionpb.Rejection{Code: "storage_busy"}
	}
	change, _ := body.(*sessionpb.SetName)
	if change != nil {
		name := change.Name
		if name == "" || name != strings.TrimSpace(name) || utf8.RuneCountInString(name) > 24 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return &sessionpb.Rejection{Code: "invalid_name"}
		}
	}
	j := &profileJob{player: s.player, session: s, conn: s.conn, seq: seq, requestID: id, send: send, change: change, started: time.Now()}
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
		if ctx.Err() != nil {
			j.err = ctx.Err()
		}
		// 每个未完成任务只投递一次，结果通道容量覆盖所有已受理任务。
		gs.profileResults <- j
	}()
	return nil
}

func (gs *GameServer) finishProfile(j *profileJob) {
	delete(gs.pendingProfiles, j.player)
	var reply proto.Message
	if j.err != nil {
		reply = storageRejection(j.err, false)
		if !errors.Is(j.err, game.ErrConflict) {
			slog.Error("玩家存档操作失败", "player", j.player, "request", j.requestID, "save", j.change != nil, "shutdown", gs.ctx.Err() != nil, "error", j.err)
		}
	} else {
		if s := gs.sessions.players[j.player]; s != nil {
			p := s.agent.Player()
			if j.result.Revision >= p.Revision {
				p.Name, p.Revision = j.result.Name, j.result.Revision
			}
		}
		reply = &sessionpb.Profile{Name: j.result.Name, Revision: j.result.Revision}
	}
	outcome := "ok"
	if rejection, ok := reply.(*sessionpb.Rejection); ok {
		outcome = rejection.Code
	}
	if gs.sessions.connected[j.conn] == j.session {
		if err := sendClientMessage(j.conn, j.seq, reply, j.requestID, j.send); err != nil {
			outcome = "send_error"
			lib.LogIfError(err, "发送存档结果失败")
		}
	}
	gs.observeProfile(j, outcome)
}

func (gs *GameServer) observeProfile(j *profileJob, outcome string) {
	gs.Observe(&pb.ProtoInternal{Cmd: pb.InternalGameToProxy, Src: gs.serviceName(), Dst: j.conn.gate,
		SessionId: j.conn.id, RequestId: j.requestID, ClientSeq: j.seq}, "game_profile", outcome, j.started)
}

func (gs *GameServer) drainProfiles() {
	timer := time.NewTimer(storageTimeout + 250*time.Millisecond)
	defer timer.Stop()
	for len(gs.pendingProfiles) > 0 {
		select {
		case j := <-gs.profileResults:
			gs.finishProfile(j)
		case <-timer.C:
			for _, j := range gs.pendingProfiles {
				gs.observeProfile(j, "drain_timeout")
				slog.Error("停机等待存档超时", "player", j.player, "request", j.requestID, "save", j.change != nil)
			}
			return
		}
	}
}
