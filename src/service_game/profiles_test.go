package service_game

import (
	"context"
	"errors"
	"testing"
	"time"

	"GoGameServer/src/game"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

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
		job := <-gs.profileResults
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
