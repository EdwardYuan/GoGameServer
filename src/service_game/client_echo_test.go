package service_game

import (
	"bytes"
	"testing"

	"GoGameServer/src/codec"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
)

func TestPersonEcho(t *testing.T) {
	game := &GameServer{}
	data, err := protocol.NewMessageProto(7, &gamepb.Person{Name: "测试"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	var packet []byte
	game.onMessageReceived(&pb.ProtoInternal{
		Cmd: pb.InternalProxyToGame, Src: "gate_2", SessionId: 42, Data: data,
	}, func(p []byte) error {
		packet = p
		return nil
	})
	body, err := codec.ReadFrameBody(bytes.NewReader(packet))
	if err != nil {
		t.Fatal(err)
	}
	reply := &pb.ProtoInternal{}
	if err := codec.Unmarshal(body, reply); err != nil {
		t.Fatal(err)
	}
	if reply.Cmd != pb.InternalGameToProxy || reply.Dst != "gate_2" ||
		reply.SessionId != 42 || !bytes.Equal(reply.Data, data) {
		t.Fatalf("echo did not preserve the source Gate, session, or original message: %v", reply)
	}
}
