// handoff-probe is a client fixture for scripts/drill-handoff.sh.
// 这是 scripts/drill-handoff.sh 使用的测试客户端，用来验证分区交接的结果
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

func main() {
	mode := flag.String("mode", "read", "read, write or stale")
	addr := flag.String("addr", "", "Gate or Proxy address")
	process := flag.String("process", "", "old Game process ID for stale requests")
	count := flag.Uint64("count", 1, "write or stale request count; expected revision in read mode")
	flag.Parse()
	if *count == 0 {
		log.Fatal("count must be positive")
	}
	log.SetFlags(0)
	lib.SugarLogger = zap.NewNop().Sugar()
	var err error
	switch *mode {
	case "read", "write":
		err = runClient(*addr, *mode == "write", *count)
	case "stale":
		err = stale(*addr, *process, *count)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runClient(addr string, write bool, count uint64) error {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	exchange := func(seq int32, request proto.Message) (proto.Message, error) {
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return nil, err
		}
		data, err := protocol.NewMessageProto(seq, request).Encode()
		if err != nil {
			return nil, err
		}
		frame, err := protocol.EncodeTCPFrame(data)
		if err != nil {
			return nil, err
		}
		if _, err = conn.Write(frame); err != nil {
			return nil, err
		}
		var prefix [protocol.TCPPrefixSize]byte
		if _, err = io.ReadFull(conn, prefix[:]); err != nil {
			return nil, err
		}
		n, err := protocol.TCPMessageLength(prefix[:])
		if err != nil {
			return nil, err
		}
		data = make([]byte, n)
		if _, err = io.ReadFull(conn, data); err != nil {
			return nil, err
		}
		reply, err := protocol.Decode(data)
		if err != nil {
			return nil, err
		}
		if reply.Seq != seq {
			return nil, fmt.Errorf("unexpected response sequence %d", reply.Seq)
		}
		return reply.Body, nil
	}
	auth, err := exchange(1, &sessionpb.Login{Credential: "local-alice"})
	if err != nil {
		return err
	}
	if login, ok := auth.(*sessionpb.LoginResult); !ok || login.PlayerId != "alice" {
		return fmt.Errorf("login failed: %v", auth)
	}
	check := func(seq int32, request proto.Message, revision uint64) error {
		reply, err := exchange(seq, request)
		if err != nil {
			return err
		}
		if profile, ok := reply.(*sessionpb.Profile); !ok || profile.Revision != revision || profile.Name != profileName(revision) {
			return fmt.Errorf("unexpected profile at revision %d: %v", revision, reply)
		}
		return nil
	}
	if !write {
		return check(2, &sessionpb.GetProfile{}, count)
	}
	for revision := uint64(1); revision <= count; revision++ {
		request := &sessionpb.SetName{ExpectedRevision: revision - 1, Name: profileName(revision)}
		if err := check(int32(revision)+1, request, revision); err != nil {
			return err
		}
	}
	// Retrying the last committed request must not increment its revision.
	return check(int32(count)+2, &sessionpb.SetName{ExpectedRevision: count - 1, Name: profileName(count)}, count)
}

func profileName(revision uint64) string { return fmt.Sprintf("Before-%d", revision) }

func stale(addr, process string, count uint64) error {
	id, err := hex.DecodeString(process)
	if err != nil || len(id) != 16 {
		return fmt.Errorf("invalid old process ID")
	}
	replies := make(chan *pb.ProtoInternal, 1)
	link := service_common.NewProxyLink("game_1", func(msg *pb.ProtoInternal, _ func([]byte) error) {
		select {
		case replies <- msg:
		default:
		}
	})
	link.SetGameProcessID(id)
	if err := link.Start(addr); err != nil {
		return err
	}
	defer link.Stop()
	data, err := proto.Marshal(&pb.ProfileRequest{
		PlayerId: "alice", Save: true, ExpectedRevision: count, Name: "Stale",
		WriteAuthority: &pb.WriteAuthorityCheck{Partition: "west", Generation: 1},
	})
	if err != nil {
		return err
	}
	for id := uint64(1); id <= 3; id++ {
		frame, err := codec.EncodeMessage(&pb.ProtoInternal{
			Cmd: pb.InternalProfileRequest, Dst: "dbserver_1", RequestId: id, Data: data,
			DeadlineUnixMilli: time.Now().Add(2 * time.Second).UnixMilli(),
		})
		if err != nil {
			return err
		}
		if err := link.Send(frame); err != nil {
			return err
		}
		select {
		case msg := <-replies:
			if msg.Cmd != pb.InternalProfileResponse || msg.RequestId != id || msg.Status != pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST {
				return fmt.Errorf("stale write was not rejected by DB: %v", msg)
			}
		case <-time.After(3 * time.Second):
			return fmt.Errorf("timed out waiting for DB rejection")
		}
	}
	return nil
}
