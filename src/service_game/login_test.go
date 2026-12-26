package service_game

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_game/sessionpb"
	"google.golang.org/protobuf/proto"
)

func TestLoginTicket(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &loginClient{game: "game_7", key: pub}
	now := time.Now()
	nonce := make([]byte, 32)
	rand.Read(nonce)
	for _, tc := range []struct {
		name   string
		change func(*pb.AuthClaims)
		want   error
	}{
		{"valid", nil, nil},
		{"expired", func(c *pb.AuthClaims) { c.ExpiresUnixMilli = now.UnixMilli() }, errInvalidTicket},
		{"wrong_game", func(c *pb.AuthClaims) { c.Game = "game_8" }, errInvalidTicket},
		{"replayed", func(c *pb.AuthClaims) { c.Nonce = []byte("other") }, errInvalidTicket},
		{"tampered", nil, errInvalidTicket},
		{"denied", func(c *pb.AuthClaims) { c.Denied = true; c.PlayerId = "" }, ErrInvalidCredentials},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := &pb.AuthClaims{Game: client.game, Nonce: nonce, PlayerId: "alice", ExpiresUnixMilli: now.Add(10 * time.Second).UnixMilli()}
			if tc.change != nil {
				tc.change(claims)
			}
			raw, err := proto.Marshal(claims)
			if err != nil {
				t.Fatal(err)
			}
			signature := ed25519.Sign(key, raw)
			if tc.name == "tampered" {
				signature[0] ^= 1
			}
			data, err := proto.Marshal(&pb.AuthTicket{Claims: raw, Signature: signature})
			if err != nil {
				t.Fatal(err)
			}
			player, err := client.checkTicket(data, nonce, now)
			if !errors.Is(err, tc.want) || (err == nil && player != "alice") || (err != nil && player != "") {
				t.Fatalf("player=%q err=%v", player, err)
			}
		})
	}
}

func TestLoginCompletionOrder(t *testing.T) {
	gs := &GameServer{ctx: t.Context(), recvChan: make(chan proxyRequest, 3)}
	release := make(chan struct{})
	if err := gs.EnableSessions(func(ctx context.Context, credential string) (string, error) {
		if credential == "slow" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return "alice", nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	old, current := connectionID{"gate_1", 1}, connectionID{"gate_1", 2}
	var replies []proto.Message
	send := func(packet []byte) error {
		msg := decodeSessionPacket(t, packet)
		reply, err := protocol.Decode(msg.Data)
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply.Body)
		return nil
	}
	finish := func() {
		t.Helper()
		select {
		case r := <-gs.recvChan:
			if err := gs.finishLogin(r.login); err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("认证结果未按时到达")
		}
	}
	gs.beginLogin(old, "slow", 1, 11, send)
	gs.beginLogin(current, "fast", 2, 12, send)
	finish()
	close(release)
	finish()
	if len(replies) != 2 || !proto.Equal(replies[1], &sessionpb.Rejection{Code: "connection_replaced"}) || gs.sessions.connected[current] == nil {
		t.Fatalf("较早的认证结果覆盖了新连接: %v", replies)
	}
	gs.beginLogin(old, "fast", 3, 13, send)
	gs.sessions.disconnect(old, time.Now())
	finish()
	if len(replies) != 2 || gs.sessions.connected[current] == nil || len(gs.sessions.pending) != 0 {
		t.Fatal("已断开的连接提交了认证结果")
	}
	gs.authWorkers.Wait()
}

func TestFailedLoginDoesNotBind(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{errInvalidTicket, "auth_unavailable"},
		{errAuthUnavailable, "auth_unavailable"},
		{ErrInvalidCredentials, "invalid_credentials"},
		{context.DeadlineExceeded, "auth_timeout"},
	} {
		gs := &GameServer{ctx: t.Context(), recvChan: make(chan proxyRequest, 1)}
		if err := gs.EnableSessions(func(context.Context, string) (string, error) {
			return "alice", tc.err
		}, nil); err != nil {
			t.Fatal(err)
		}
		var got proto.Message
		gs.beginLogin(connectionID{"gate_1", 1}, "token", 9, 42, func(packet []byte) error {
			msg := decodeSessionPacket(t, packet)
			reply, err := protocol.Decode(msg.Data)
			if err != nil {
				return err
			}
			if msg.RequestId != 42 || reply.Seq != 9 {
				t.Fatal("错误响应未关联原请求")
			}
			got = reply.Body
			return nil
		})
		gs.authWorkers.Wait()
		if err := gs.finishLogin((<-gs.recvChan).login); err != nil {
			t.Fatal(err)
		}
		_, exists := gs.sessions.agents.GetAgent("alice")
		if exists || len(gs.sessions.players) != 0 || len(gs.sessions.connected) != 0 ||
			!proto.Equal(got, &sessionpb.Rejection{Code: tc.code}) {
			t.Fatalf("认证失败后出现错误绑定或响应：%v", got)
		}
	}
}
