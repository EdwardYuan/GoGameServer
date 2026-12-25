package service_game

import (
	"bytes"
	"errors"
	"testing"

	"GoGameServer/src/codec"
	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"google.golang.org/protobuf/proto"
)

func TestPersonEcho(t *testing.T) {
	game := &GameServer{}
	if err := game.RegisterClientHandler(gamepb.MsgIDPerson, func(body proto.Message) (proto.Message, error) {
		return body, nil
	}); err != nil {
		t.Fatal(err)
	}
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

func TestClientHandlerRegistration(t *testing.T) {
	game := &GameServer{}
	handler := func(proto.Message) (proto.Message, error) { return nil, nil }
	if err := game.RegisterClientHandler(gamepb.MsgIDPerson, nil); err == nil {
		t.Fatal("accepted a nil handler")
	}
	if err := game.RegisterClientHandler(0, handler); err == nil {
		t.Fatal("accepted an unregistered protocol ID")
	}
	if err := game.RegisterClientHandler(gamepb.MsgIDPerson, handler); err != nil {
		t.Fatal(err)
	}
	if err := game.RegisterClientHandler(gamepb.MsgIDPerson, handler); err == nil {
		t.Fatal("accepted a duplicate handler")
	}
	if other := (&GameServer{}).clientHandlers.lookup(gamepb.MsgIDPerson); other != nil {
		t.Fatal("registration leaked to another instance")
	}
}

func TestClientHandlerCanReturnDifferentMessageType(t *testing.T) {
	game := &GameServer{}
	if err := game.RegisterClientHandler(gamepb.MsgIDAddressBook, func(body proto.Message) (proto.Message, error) {
		return body.(*gamepb.AddressBook).GetPeople()[0], nil
	}); err != nil {
		t.Fatal(err)
	}
	person := &gamepb.Person{Name: "甲", Id: 1}
	data, err := protocol.NewMessageProto(42, &gamepb.AddressBook{People: []*gamepb.Person{person}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	var packet []byte
	err = game.replyToClient(&pb.ProtoInternal{Src: "gate_3", SessionId: 56, Data: data}, func(p []byte) error {
		packet = p
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := codec.ReadFrameBody(bytes.NewReader(packet))
	if err != nil {
		t.Fatal(err)
	}
	reply := &pb.ProtoInternal{}
	if err := codec.Unmarshal(body, reply); err != nil {
		t.Fatal(err)
	}
	got, err := protocol.Decode(reply.Data)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Cmd != pb.InternalGameToProxy || reply.Dst != "gate_3" || reply.SessionId != 56 ||
		got.MsgID != gamepb.MsgIDPerson || got.Seq != 42 || !proto.Equal(got.Body, person) {
		t.Fatalf("wrong reply envelope or message: %v, %v", reply, got)
	}
}

func TestClientHandlerDropsWithoutSending(t *testing.T) {
	handlerErr := errors.New("business failure")
	for _, tc := range []struct {
		name    string
		handler ClientHandler
		wantErr bool
	}{
		{"no handler", nil, true},
		{"business failure", func(proto.Message) (proto.Message, error) {
			return &gamepb.Person{}, handlerErr
		}, true},
		{"no response", func(proto.Message) (proto.Message, error) { return nil, nil }, false},
		{"invalid response", func(proto.Message) (proto.Message, error) {
			return (*gamepb.Person)(nil), nil
		}, true},
		{"oversized response", func(proto.Message) (proto.Message, error) {
			return &gamepb.Person{Name: string(make([]byte, protocol.MaxTCPMessageSize))}, nil
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			game := &GameServer{}
			if tc.handler != nil {
				if err := game.RegisterClientHandler(gamepb.MsgIDPerson, tc.handler); err != nil {
					t.Fatal(err)
				}
			}
			data, err := protocol.NewMessageProto(7, &gamepb.Person{}).Encode()
			if err != nil {
				t.Fatal(err)
			}
			err = game.replyToClient(&pb.ProtoInternal{Src: "gate_2", Data: data}, func([]byte) error {
				t.Fatal("unexpected response")
				return nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error: %v", err, tc.wantErr)
			}
		})
	}
}
