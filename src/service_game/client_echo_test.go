package service_game

import (
	"bytes"
	"net"
	"testing"
	"time"

	"GoGameServer/src/codec"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
)

func TestPersonEcho(t *testing.T) {
	server, proxy := net.Pipe()
	defer server.Close()
	defer proxy.Close()
	deadline := time.Now().Add(2 * time.Second)
	server.SetDeadline(deadline)
	proxy.SetDeadline(deadline)
	game := &GameServer{proxyConn: server}
	data, err := protocol.NewMessageProto(7, &gamepb.Person{Name: "测试"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	go game.OnMessageReceived(&pb.ProtoInternal{
		Cmd: pb.InternalProxyToGame, Src: "gate_2", SessionId: 42, Data: data,
	})
	body, err := codec.ReadFrameBody(proxy)
	if err != nil {
		t.Fatal(err)
	}
	reply := &pb.ProtoInternal{}
	if err := codec.Unmarshal(body, reply); err != nil {
		t.Fatal(err)
	}
	if reply.Cmd != pb.InternalGameToProxy || reply.Dst != "gate_2" ||
		reply.SessionId != 42 || !bytes.Equal(reply.Data, data) {
		t.Fatalf("回显没有保留来源 Gate、会话或原始消息：%v", reply)
	}
}
