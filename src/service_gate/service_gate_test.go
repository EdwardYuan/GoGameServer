package service_gate

import (
	"bytes"
	"testing"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game/sessionpb"
	gnet "github.com/panjf2000/gnet/v2"
)

type testConn struct {
	gnet.Conn
	ctx         any
	in          []byte
	out         [][]byte
	buffered    int
	closed      bool
	deferWrites bool
}

func (c *testConn) Context() any               { return c.ctx }
func (c *testConn) SetContext(ctx any)         { c.ctx = ctx }
func (c *testConn) InboundBuffered() int       { return len(c.in) }
func (c *testConn) Peek(n int) ([]byte, error) { return c.in[:n], nil }
func (c *testConn) Discard(n int) (int, error) { c.in = c.in[n:]; return n, nil }
func (c *testConn) OutboundBuffered() int      { return c.buffered }
func (c *testConn) Close() error               { c.closed = true; return nil }
func (c *testConn) AsyncWrite(p []byte, callback gnet.AsyncCallback) error {
	c.out = append(c.out, bytes.Clone(p))
	if callback != nil && !c.deferWrites {
		return callback(c, nil)
	}
	return nil
}

func TestGateClosesSlowClient(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
	}{
		{name: "event loop backlog", pending: true},
		{name: "socket backlog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServiceGate("gate_1", 1)
			slow, other := &testConn{deferWrites: tc.pending}, new(testConn)
			s.OnOpen(slow)
			s.OnOpen(other)
			game := "game_7"
			for _, conn := range []*testConn{slow, other} {
				s.sessions[conn.ctx.(uint64)].game.Store(&game)
			}
			if !tc.pending {
				slow.buffered = maxClientOutput
			}
			reply := &pb.ProtoInternal{
				Cmd: pb.InternalProxyToGate, Src: game, Dst: s.Name, SessionId: slow.ctx.(uint64),
				Data: make([]byte, protocol.MaxTCPMessageSize),
			}
			for range 3 {
				s.handleMessage(reply)
			}
			if !slow.closed || len(slow.out) > 2 {
				t.Fatalf("slow client: closed=%v, queued=%d", slow.closed, len(slow.out))
			}
			reply.SessionId = other.ctx.(uint64)
			s.handleMessage(reply)
			if other.closed || len(other.out) != 1 {
				t.Fatal("slow client affected another connection")
			}
		})
	}
}

func TestGateClientFramingAndSessionRouting(t *testing.T) {
	s := NewServiceGate("gate_1", 1)
	const game = "game_7"
	s.directory.Store(&service_common.DiscoverySnapshot{
		Current: true, Services: map[string]service_common.ServerInfo{game: {Type: "game"}},
	})
	toProxy := make(chan []byte, 2)
	send := func(packet []byte) error { toProxy <- packet; return nil }
	a, b := new(testConn), new(testConn)
	s.OnOpen(a)
	s.OnOpen(b)
	inner := []byte{8, 0, 0xa2, 0x0f, 0, 0, 7, 0, 0, 0}
	wire, err := protocol.EncodeTCPFrame(inner)
	if err != nil {
		t.Fatal(err)
	}
	a.in = bytes.Clone(wire[:len(wire)-1])
	if action := s.forwardTraffic(a, send); action != gnet.None || len(toProxy) != 0 || len(a.in) != len(wire)-1 {
		t.Fatal("an incomplete frame must not be consumed or forwarded")
	}
	a.in = append(a.in, wire[len(wire)-1:]...)
	b.in = bytes.Clone(wire)
	s.forwardTraffic(a, send)
	s.forwardTraffic(b, send)
	for _, conn := range []*testConn{a, b} {
		select {
		case packet := <-toProxy:
			body, err := codec.ReadFrameBody(bytes.NewReader(packet))
			if err != nil {
				t.Fatal(err)
			}
			msg := &pb.ProtoInternal{}
			if err := codec.Unmarshal(body, msg); err != nil {
				t.Fatal(err)
			}
			if msg.Cmd != pb.InternalGateToProxy || msg.Dst != game ||
				msg.RequestId == 0 || msg.ClientSeq != 7 || msg.DeadlineUnixMilli <= time.Now().UnixMilli() ||
				msg.SessionId != conn.ctx.(uint64) || !bytes.Equal(msg.Data, inner) {
				t.Fatalf("unexpected outbound envelope: %v", msg)
			}
		default:
			t.Fatal("complete frame was not forwarded")
		}
	}
	// 目录失去同步后暂停分配新路由，已分配路由的客户端仍使用原实例。
	s.directory.Store(&service_common.DiscoverySnapshot{})
	a.in = bytes.Clone(wire)
	if s.forwardTraffic(a, send) != gnet.None || len(toProxy) != 1 {
		t.Fatal("a stale cache must not interrupt an existing route")
	}
	<-toProxy
	a.in = bytes.Clone(wire)
	if s.OnTraffic(a) != gnet.None || len(a.in) != 0 || len(a.out) != 1 {
		t.Fatal("when Proxy is unavailable, Gate must reject the request and keep the client connected")
	}
	a.out = nil
	a.in = bytes.Clone(wire)
	if s.forwardTraffic(a, func([]byte) error { return service_common.ErrProxyQueueFull }) != gnet.None || len(a.in) != 0 || len(a.out) != 1 {
		t.Fatal("a full queue must reject the request and retain the source connection")
	}
	rejected, err := protocol.Decode(a.out[0][protocol.TCPPrefixSize:])
	if err != nil || rejected.Seq != 7 || rejected.Body.(*sessionpb.Rejection).Code != "game_overloaded" {
		t.Fatalf("wrong overload response: %v, %v", rejected, err)
	}
	a.out = nil
	reply := &pb.ProtoInternal{
		Cmd: pb.InternalProxyToGate, Src: game, Dst: s.Name, SessionId: a.ctx.(uint64), Data: inner,
	}
	s.handleMessage(reply)
	if len(a.out) != 1 || !bytes.Equal(a.out[0], wire) || len(b.out) != 0 {
		t.Fatal("the reply must go only to the originating connection")
	}
	s.OnClose(a, nil)
	c := new(testConn)
	s.OnOpen(c)
	s.handleMessage(reply)
	if len(a.out) != 1 || len(b.out) != 0 || len(c.out) != 0 {
		t.Fatal("a late reply must not be delivered to any connection")
	}
}

func TestGateGameCandidate(t *testing.T) {
	s := NewServiceGate("gate_1", 1)
	s.directory.Store(&service_common.DiscoverySnapshot{
		Current: true,
		Services: map[string]service_common.ServerInfo{
			"game_7": {Type: "game"},
			"game_8": {Type: "game"},
			"gate_1": {Type: "gate"},
		},
	})
	if target := s.gameCandidate(); target != "game_7" {
		t.Fatalf("first bootstrap Game: %q", target)
	}
	s.nextRequest.Add(1)
	if target := s.gameCandidate(); target != "game_8" {
		t.Fatalf("second bootstrap Game: %q", target)
	}
	s.gameTarget = "game_8"
	if target := s.gameCandidate(); target != s.gameTarget {
		t.Fatalf("configured target selected %q", target)
	}
	s.gameTarget = "gate_1"
	if target := s.gameCandidate(); target != "" {
		t.Fatalf("non-Game registration selected %q", target)
	}
}

func TestGateLoginHandoff(t *testing.T) {
	s := NewServiceGate("gate_1", 1)
	s.gameTarget = "game_1"
	s.directory.Store(&service_common.DiscoverySnapshot{
		Current: true,
		Services: map[string]service_common.ServerInfo{
			"game_1": {Type: "game", Partition: "east"},
			"game_2": {Type: "game", Partition: "west"},
		},
	})
	conn := new(testConn)
	s.OnOpen(conn)
	t.Cleanup(func() { s.OnClose(conn, nil) })
	id := conn.ctx.(uint64)
	client := s.sessions[id]
	var requests []*pb.ProtoInternal
	send := func(packet []byte) error {
		body, err := codec.ReadFrameBody(bytes.NewReader(packet))
		if err != nil {
			return err
		}
		request := new(pb.ProtoInternal)
		if err := codec.Unmarshal(body, request); err != nil {
			return err
		}
		requests = append(requests, request)
		return nil
	}
	login, err := protocol.NewMessageProto(7, &sessionpb.Login{Credential: "token"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.forwardRequest(client, id, login, send); err != nil {
		t.Fatal(err)
	}
	reply := &pb.ProtoInternal{Cmd: pb.InternalProxyToGate, Dst: s.Name, Src: "game_1", SessionId: id,
		RequestId: requests[0].RequestId + 1, ClientSeq: 7, LoginPlayer: "alice", LoginPartition: "west"}
	s.handleProxyMessage(reply, send)
	if len(requests) != 1 {
		t.Fatal("accepted an uncorrelated redirect")
	}
	reply.RequestId--
	s.handleProxyMessage(reply, send)
	if len(requests) != 2 || requests[1].Dst != "game_2" || requests[1].LoginPlayer != "alice" ||
		requests[1].RequestId != requests[0].RequestId || len(requests[1].Data) != 0 {
		t.Fatalf("unexpected handoff: %v", requests)
	}
	success, err := protocol.NewMessageProto(7, &sessionpb.LoginResult{PlayerId: "alice", SessionId: 1}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	reply.LoginPartition, reply.LoginPlayer, reply.Data = "", "", success
	s.handleProxyMessage(reply, send)
	if len(conn.out) != 0 {
		t.Fatal("bootstrap Game reply passed after handoff")
	}
	reply.Src = "game_2"
	s.handleProxyMessage(reply, send)
	if !client.bound || client.login != nil || len(conn.out) != 1 {
		t.Fatal("target Game did not confirm binding")
	}
	if err := s.forwardRequest(client, id, login, send); err != nil || len(requests) != 3 || requests[2].Dst != "game_2" {
		t.Fatalf("confirmed route did not stay pinned: %v, %v", requests, err)
	}
}
