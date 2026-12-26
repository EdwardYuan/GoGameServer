package service_game

import (
	"bytes"
	"context"
	"testing"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/game"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

func TestSessionReplacementAndExpiry(t *testing.T) {
	gs := &GameServer{ctx: context.Background(), recvChan: make(chan proxyRequest, 1)}
	var expired []string
	if err := gs.EnableSessions(func(_ context.Context, credential string) (string, error) {
		return credential, nil
	}, func(player string) { expired = append(expired, player) }); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var player *game.Player
	if err := gs.RegisterPlayerHandler(gamepb.MsgIDPerson, func(ctx PlayerContext, body proto.Message) (proto.Message, error) {
		calls++
		if ctx.PlayerID != "alice" || ctx.SessionID == 0 {
			t.Fatalf("unexpected player context: %v", ctx)
		}
		agent, ok := ctx.LookupAgent("alice")
		if !ok || agent != ctx.Agent || agent.Player() != player || player.Name != "Alice" {
			t.Fatal("protected handler did not receive the retained player")
		}
		return body, nil
	}); err != nil {
		t.Fatal(err)
	}
	old := connectionID{"gate_1", 1}
	replacement := connectionID{"gate_2", 1}
	var closed []connectionID
	request := func(conn connectionID, body proto.Message) proto.Message {
		t.Helper()
		data, err := protocol.NewMessageProto(1, body).Encode()
		if err != nil {
			t.Fatal(err)
		}
		var result proto.Message
		err = gs.replyToClient(&pb.ProtoInternal{Src: conn.gate, SessionId: conn.id, Data: data}, func(packet []byte) error {
			msg := decodeSessionPacket(t, packet)
			if msg.Cmd == pb.InternalCloseClient {
				closed = append(closed, connectionID{msg.Dst, msg.SessionId})
				return nil
			}
			reply, err := protocol.Decode(msg.Data)
			if err != nil {
				t.Fatal(err)
			}
			result = reply.Body
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if result == nil && gs.sessions.pending[conn] != nil {
			select {
			case work := <-gs.recvChan:
				if err := gs.finishLogin(work.login); err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("认证未按时完成")
			}
		}
		return result
	}
	login := &sessionpb.Login{Credential: "alice"}
	initial := request(old, login)
	var ok bool
	player, ok = gs.sessions.agents.GetPlayer("alice")
	if !ok || player.Identity() != "alice" {
		t.Fatal("login did not create an identified player")
	}
	player.Name = "Alice"
	if got := request(replacement, login); !proto.Equal(got, initial) {
		t.Fatalf("session changed: %v, %v", got, initial)
	}
	if len(closed) != 1 || closed[0] != old {
		t.Fatalf("wrong connection closed: %v", closed)
	}
	if got := request(old, &gamepb.Person{}); !proto.Equal(got, &sessionpb.Rejection{Code: "login_required"}) {
		t.Fatalf("old connection reached protected handler: %v", got)
	}
	if got := request(old, login); !proto.Equal(got, &sessionpb.Rejection{Code: "connection_replaced"}) {
		t.Fatalf("old connection logged in again: %v", got)
	}
	now := time.Now()
	gs.sessions.disconnect(old, now)
	request(replacement, &gamepb.Person{})
	if calls != 1 {
		t.Fatalf("protected handler called %d times", calls)
	}
	gs.sessions.disconnect(replacement, now)
	if got, ok := gs.sessions.agents.GetPlayer("alice"); !ok || got != player {
		t.Fatal("disconnect discarded the retained player")
	}
	gs.sessions.sweep(now.Add(reconnectWindow - time.Second))
	if len(expired) != 0 {
		t.Fatal("session expired before its reconnect window ended")
	}
	gs.sessions.sweep(now.Add(reconnectWindow))
	if len(expired) != 1 || expired[0] != "alice" || len(gs.sessions.players) != 0 || len(gs.sessions.connected) != 0 {
		t.Fatalf("session not cleaned up: %v", expired)
	}
	if _, ok := gs.sessions.agents.GetAgent("alice"); ok {
		t.Fatal("expired Agent was not removed")
	}
	if got := request(replacement, login); proto.Equal(got, initial) {
		t.Fatalf("expired session was reused: %v", got)
	}
}

func TestGameQueueFullClosesOnlySource(t *testing.T) {
	gs := &GameServer{ServerCommon: service_common.NewServerCommon("game_1", 1), recvChan: make(chan proxyRequest, 1)}
	first := &pb.ProtoInternal{Cmd: pb.InternalProxyToGame, Src: "gate_1", SessionId: 1}
	overflow := &pb.ProtoInternal{Cmd: pb.InternalProxyToGame, Src: "gate_2", SessionId: 2}
	gs.enqueue(first, nil)
	sent := false
	gs.enqueue(overflow, func(packet []byte) error {
		sent = true
		cmd := decodeSessionPacket(t, packet)
		if cmd.Cmd != pb.InternalCloseClient || cmd.Dst != overflow.Src || cmd.SessionId != overflow.SessionId {
			t.Fatalf("unexpected overflow command: %v", cmd)
		}
		return nil
	})
	if !sent || len(gs.recvChan) != 1 || (<-gs.recvChan).msg != first {
		t.Fatal("overflow changed the queued request or failed to signal the overflowing client")
	}
}

func TestGameRejectsBeforeAdmission(t *testing.T) {
	gs := &GameServer{ServerCommon: service_common.NewServerCommon("game_1", 1), recvChan: make(chan proxyRequest, 1)}
	request := &pb.ProtoInternal{
		Cmd: pb.InternalProxyToGame, Src: "gate_1", Dst: "game_7", SessionId: 2,
		RequestId: 3, ClientSeq: 4, DeadlineUnixMilli: time.Now().Add(-time.Second).UnixMilli(),
	}
	var failures []*pb.ProtoInternal
	send := func(packet []byte) error {
		failures = append(failures, decodeSessionPacket(t, packet))
		return nil
	}
	gs.enqueue(request, send)
	gs.enqueue(request, send)
	work := <-gs.recvChan
	if err := gs.replyToClient(work.msg, work.send); err != nil {
		t.Fatal(err)
	}
	want := []pb.RouteStatus{pb.RouteStatus_ROUTE_OVERLOADED, pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED}
	if len(failures) != len(want) {
		t.Fatalf("failures = %v, want %v", failures, want)
	}
	for i, got := range failures {
		if got.Cmd != pb.InternalRouteFailure || got.Status != want[i] ||
			got.Dst != request.Src || got.SessionId != request.SessionId ||
			got.RequestId != request.RequestId || got.ClientSeq != request.ClientSeq {
			t.Fatalf("unexpected route failure: %v", got)
		}
	}
}

func decodeSessionPacket(t *testing.T, packet []byte) *pb.ProtoInternal {
	t.Helper()
	body, err := codec.ReadFrameBody(bytes.NewReader(packet))
	if err != nil {
		t.Fatal(err)
	}
	msg := &pb.ProtoInternal{}
	if err := codec.Unmarshal(body, msg); err != nil {
		t.Fatal(err)
	}
	return msg
}
