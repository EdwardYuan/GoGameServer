package service_game

import (
	"context"
	"errors"
	"testing"
	"time"

	"GoGameServer/src/game"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

type slowProfiles struct {
	release <-chan struct{}
}

func (s slowProfiles) Load(ctx context.Context, _ string) (game.Profile, error) {
	select {
	case <-s.release:
		return game.Profile{Name: "已保存", Revision: 1}, nil
	case <-ctx.Done():
		return game.Profile{}, ctx.Err()
	}
}

func (s slowProfiles) Save(ctx context.Context, id string, _ uint64, _ string) (game.Profile, error) {
	return s.Load(ctx, id)
}

func TestSlowStorageAdmissionAndDisconnect(t *testing.T) {
	release := make(chan struct{})
	gs := &GameServer{ctx: t.Context(), store: slowProfiles{release}, recvChan: make(chan proxyRequest, maxStorageInFlight+1)}
	if err := gs.EnableSessions(func(context.Context, string) (string, error) { return "", nil }, nil); err != nil {
		t.Fatal(err)
	}
	if err := gs.RegisterClientHandler(gamepb.MsgIDPerson, func(msg proto.Message) (proto.Message, error) { return msg, nil }); err != nil {
		t.Fatal(err)
	}
	unexpectedReply := func([]byte) error { t.Error("断线后发送了存档结果"); return nil }
	sessions := make([]*playerSession, 0, maxStorageInFlight)
	for i := range maxStorageInFlight + 1 {
		player := time.Unix(int64(i), 0).String()
		conn := connectionID{"gate_1", uint64(i + 1)}
		session := &playerSession{player: player, conn: conn, agent: gs.sessions.agents.CreateAgent(player), expires: time.Now().Add(time.Minute)}
		gs.sessions.connected[conn], gs.sessions.players[player] = session, session
		got := gs.beginProfile(session, &sessionpb.GetProfile{}, 1, 1, unexpectedReply)
		if i == maxStorageInFlight {
			if !proto.Equal(got, &sessionpb.Rejection{Code: "storage_busy"}) {
				t.Fatalf("满载时未拒绝存档请求：%v", got)
			}
		} else {
			if got != nil {
				t.Fatalf("存档请求意外被拒绝：%v", got)
			}
			sessions = append(sessions, session)
		}
	}
	message, err := protocol.NewMessageProto(2, &gamepb.Person{Name: "正常业务"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	echoed := false
	if err := gs.replyToClient(&pb.ProtoInternal{Src: "gate_1", Data: message}, func([]byte) error { echoed = true; return nil }); err != nil || !echoed {
		t.Fatalf("存档满载时普通请求无法立即响应：%v", err)
	}
	for _, session := range sessions[1:] {
		gs.sessions.disconnect(session.conn, time.Now())
	}
	replaced := sessions[0]
	newConn := connectionID{"gate_2", 1}
	gs.bindPlayer(&loginAttempt{conn: newConn, order: 1, send: func([]byte) error { return nil }}, replaced.player)
	if gs.sessions.connected[newConn] != replaced {
		t.Fatal("测试玩家未换绑")
	}
	close(release)
	for range sessions {
		select {
		case work := <-gs.recvChan:
			gs.finishProfile(work.profile)
		case <-time.After(time.Second):
			t.Fatal("未收到存档结果")
		}
	}
	for _, session := range sessions {
		if p := session.agent.Player(); p.Revision != 0 {
			t.Fatalf("迟到结果修改了已断线或换绑会话：%+v", p)
		}
	}
}

func TestStorageRPCOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status pb.RouteStatus
		lost   bool
		want   error
	}{
		{"queue full", pb.RouteStatus_ROUTE_OVERLOADED, false, ErrDownstreamBusy},
		{"expired before execution", pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, false, context.DeadlineExceeded},
		{"DB cannot confirm write", pb.RouteStatus_ROUTE_RESULT_UNKNOWN, false, ErrStorageResultUnknown},
		{"no reply after send", pb.RouteStatus_ROUTE_OK, true, ErrStorageResultUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &serviceRPC{game: "game_1", storage: make(chan struct{}, 1)}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			rpc.send = func([]byte) error {
				if tc.lost {
					cancel()
					return nil
				}
				rpc.receive(&pb.ProtoInternal{Cmd: pb.InternalProfileResponse, Src: "dbserver_1", Dst: rpc.game, RequestId: rpc.next.Load(), Status: tc.status})
				return nil
			}
			_, err := rpc.call(ctx, "dbserver_1", pb.InternalProfileRequest, pb.InternalProfileResponse, nil, true)
			if !errors.Is(err, tc.want) || len(rpc.storage) != 0 {
				t.Fatalf("错误分类或名额释放不正确：%v", err)
			}
		})
	}
}

type testProfiles struct {
	loadErr error
	saveErr error
}

func (s *testProfiles) Load(context.Context, string) (game.Profile, error) {
	return game.Profile{Name: "旧名", Revision: 4}, s.loadErr
}

func (s *testProfiles) Save(_ context.Context, _ string, rev uint64, name string) (game.Profile, error) {
	return game.Profile{Name: name, Revision: rev + 1}, s.saveErr
}

func TestProfileCommit(t *testing.T) {
	store := &testProfiles{loadErr: errors.New("加载失败")}
	gs := &GameServer{ctx: t.Context(), store: store, recvChan: make(chan proxyRequest, 2)}
	if err := gs.EnableSessions(func(context.Context, string) (string, error) { return "alice", nil }, nil); err != nil {
		t.Fatal(err)
	}
	conn := connectionID{"gate_1", 1}
	var reply proto.Message
	send := func(packet []byte) error {
		msg := decodeSessionPacket(t, packet)
		data, err := protocol.Decode(msg.Data)
		if err != nil {
			t.Fatal(err)
		}
		reply = data.Body
		return nil
	}
	finish := func() {
		t.Helper()
		select {
		case result := <-gs.recvChan:
			if err := gs.finishLogin(result.login); err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("登录阶段超时")
		}
	}
	login := func() {
		reply = nil
		gs.beginLogin(conn, "token", 1, 1, send)
		finish()
		if reply != nil || gs.sessions.connected[conn] != nil {
			t.Fatal("加载前已绑定")
		}
		finish()
	}
	login()
	if !proto.Equal(reply, &sessionpb.Rejection{Code: "storage_unavailable"}) || len(gs.sessions.players) != 0 {
		t.Fatal(reply)
	}
	store.loadErr = nil
	login()
	s := gs.sessions.connected[conn]
	if s == nil {
		t.Fatal(reply)
	}
	p := s.agent.Player()
	if p.Name != "旧名" || p.Revision != 4 {
		t.Fatal(p)
	}
	for _, fail := range []bool{true, false} {
		reply = nil
		store.saveErr = nil
		if fail {
			store.saveErr = errors.New("写入失败")
		}
		if got := gs.beginProfile(s, &sessionpb.SetName{ExpectedRevision: 4, Name: "新名"}, 2, 2, send); got != nil {
			t.Fatal(got)
		}
		job := (<-gs.recvChan).profile
		if reply != nil || p.Name != "旧名" || p.Revision != 4 {
			t.Fatal("提交前更新了玩家")
		}
		gs.finishProfile(job)
		if fail {
			if !proto.Equal(reply, &sessionpb.Rejection{Code: "storage_unavailable"}) || p.Name != "旧名" || p.Revision != 4 {
				t.Fatal(reply, p)
			}
		} else if !proto.Equal(reply, &sessionpb.Profile{Name: "新名", Revision: 5}) || p.Name != "新名" || p.Revision != 5 {
			t.Fatal(reply, p)
		}
	}
	gs.authWorkers.Wait()
}
