package service_proxy

import (
	"bytes"
	"testing"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	gnet "github.com/panjf2000/gnet/v2"
	"go.uber.org/zap"
)

type routingConn struct {
	gnet.Conn
	ctx any
	in  []byte
	out bytes.Buffer
}

func (c *routingConn) Context() any          { return c.ctx }
func (c *routingConn) SetContext(v any)      { c.ctx = v }
func (c *routingConn) InboundBuffered() int  { return len(c.in) }
func (c *routingConn) OutboundBuffered() int { return c.out.Len() }
func (c *routingConn) Peek(n int) ([]byte, error) {
	if n > len(c.in) {
		return nil, codec.ErrIncompletePacket
	}
	return c.in[:n], nil
}
func (c *routingConn) Discard(n int) (int, error)  { c.in = c.in[n:]; return n, nil }
func (c *routingConn) Write(p []byte) (int, error) { return c.out.Write(p) }

func TestProxyRouting(t *testing.T) {
	logger := lib.SugarLogger
	lib.SugarLogger = zap.NewNop().Sugar()
	t.Cleanup(func() { lib.SugarLogger = logger })
	p := NewServiceProxy("proxy_1", 1)
	p.forward = make(chan routedMessage, 1)
	game, gate := new(routingConn), new(routingConn)
	feed := func(c *routingConn, messages ...*pb.ProtoInternal) gnet.Action {
		t.Helper()
		for _, msg := range messages {
			frame, err := codec.EncodeMessage(msg)
			if err != nil {
				t.Fatal(err)
			}
			c.in = append(c.in, frame...)
		}
		return p.OnTraffic(c)
	}
	check := func(conn *routingConn, cmd int32, src, dst string) {
		t.Helper()
		select {
		case route := <-p.forward:
			if route.conn != conn || route.msg.Cmd != cmd || route.msg.Src != src ||
				route.msg.Dst != dst || route.msg.SessionId != 42 || len(route.msg.GameProcessId) != 0 ||
				!bytes.Equal(route.msg.Data, []byte("payload")) {
				t.Fatalf("unexpected forwarding destination or envelope: %v", route.msg)
			}
		default:
			t.Fatal("no message was forwarded")
		}
	}
	syncMsg := func(name string) *pb.ProtoInternal {
		return &pb.ProtoInternal{Cmd: pb.InternalProxySync, Dst: name}
	}
	checkControl := func(c *routingConn, cmd int32, name string, seq uint64) {
		t.Helper()
		body, err := codec.ReadFrameBody(&c.out)
		if err != nil {
			t.Fatal(err)
		}
		msg := &pb.ProtoInternal{}
		if err := codec.Unmarshal(body, msg); err != nil || msg.Cmd != cmd || msg.Dst != name || msg.SessionId != seq {
			t.Fatalf("unexpected control frame: %v (%v)", msg, err)
		}
	}
	request := &pb.ProtoInternal{Cmd: pb.InternalGateToProxy, Src: "gate_9", Dst: "game_1", SessionId: 42, Data: []byte("payload"), GameProcessId: make([]byte, 16)}
	if feed(game, syncMsg("game_1")) != gnet.None || feed(new(routingConn), request) != gnet.Close ||
		feed(game, request) != gnet.Close || len(p.forward) != 0 {
		t.Fatal("Proxy must not forward messages from unbound connections or the wrong service role")
	}
	if feed(gate, syncMsg("gate_1"), request) != gnet.None {
		t.Fatal("Proxy must process the handshake before the business frame")
	}
	checkControl(gate, pb.InternalProxySyncAck, "gate_1", 0)
	ping := &pb.ProtoInternal{Cmd: pb.InternalProxyPing, SessionId: 9}
	if feed(new(routingConn), ping) != gnet.Close || feed(gate, ping) != gnet.None {
		t.Fatal("only the currently bound connection may send heartbeats")
	}
	checkControl(gate, pb.InternalProxyPong, "gate_1", 9)
	check(game, pb.InternalProxyToGame, "gate_1", "game_1")

	reply := &pb.ProtoInternal{Cmd: pb.InternalGameToProxy, Dst: "gate_1", SessionId: 42, Data: request.Data}
	if feed(game, reply) != gnet.None {
		t.Fatal("a valid reply must not close the connection")
	}
	check(gate, pb.InternalProxyToGate, "game_1", "gate_1")
	if feed(gate, request, request) != gnet.Close {
		t.Fatal("a full queue must close the source connection")
	}
	check(game, pb.InternalProxyToGame, "gate_1", "game_1")

	replacement := new(routingConn)
	if feed(replacement, syncMsg("gate_1")) != gnet.Close || replacement.out.Len() != 0 {
		t.Fatal("duplicate handshake must be rejected without acknowledgment")
	}
	p.OnClose(replacement, nil)
	if feed(game, reply) != gnet.None {
		t.Fatal("rejected duplicate must leave the original route usable")
	}
	check(gate, pb.InternalProxyToGate, "game_1", "gate_1")
	p.OnClose(gate, nil)
	replacement = new(routingConn)
	if feed(replacement, syncMsg("gate_1")) != gnet.None {
		t.Fatal("replacement must be accepted after the original connection closes")
	}
	checkControl(replacement, pb.InternalProxySyncAck, "gate_1", 0)
	feed(game, reply)
	check(replacement, pb.InternalProxyToGate, "game_1", "gate_1")
	p.OnClose(replacement, nil)
	if feed(game, reply) != gnet.None || len(p.forward) != 0 {
		t.Fatal("Proxy must not forward replies to a disconnected destination")
	}

	caller := new(routingConn)
	feed(caller, syncMsg("gate_2"))
	checkControl(caller, pb.InternalProxySyncAck, "gate_2", 0)
	request.RequestId, request.ClientSeq = 123, 9
	request.DeadlineUnixMilli = time.Now().Add(time.Minute).UnixMilli()
	checkFailure := func(status pb.RouteStatus) {
		t.Helper()
		body, err := codec.ReadFrameBody(&caller.out)
		if err != nil {
			t.Fatal(err)
		}
		msg := &pb.ProtoInternal{}
		if err := codec.Unmarshal(body, msg); err != nil || msg.Cmd != pb.InternalRouteFailure ||
			msg.Status != status || msg.Src != request.Dst || msg.Dst != "gate_2" ||
			msg.SessionId != 42 || msg.RequestId != 123 || msg.ClientSeq != 9 {
			t.Fatalf("unexpected route failure: %v (%v)", msg, err)
		}
	}
	p.OnClose(game, nil)
	if feed(caller, request) != gnet.None || len(p.forward) != 0 {
		t.Fatal("unreachable target must not consume queue capacity or close the Gate")
	}
	checkFailure(pb.RouteStatus_ROUTE_UNAVAILABLE)
	game = new(routingConn)
	feed(game, syncMsg("game_1"))
	if feed(caller, request, request) != gnet.None {
		t.Fatal("correlated overload must not close the Gate")
	}
	checkFailure(pb.RouteStatus_ROUTE_OVERLOADED)
	check(game, pb.InternalProxyToGame, "gate_2", "game_1")
	request.DeadlineUnixMilli = time.Now().Add(-time.Second).UnixMilli()
	if feed(caller, request) != gnet.None || len(p.forward) != 0 {
		t.Fatal("expired request was forwarded or closed the Gate")
	}
	checkFailure(pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED)

	db := new(routingConn)
	feed(db, syncMsg("dbserver_1"))
	profile := &pb.ProtoInternal{Cmd: pb.InternalProfileRequest, Src: "game_9", Dst: "dbserver_1",
		RequestId: 456, DeadlineUnixMilli: time.Now().Add(time.Minute).UnixMilli(), GameProcessId: make([]byte, 16)}
	if feed(game, profile) != gnet.None || len(p.forward) != 1 {
		t.Fatal("legacy profile routing must still work")
	}
	if route := <-p.forward; route.msg.Src != "game_1" || len(route.msg.GameProcessId) != 0 {
		t.Fatal("a plaintext Game connection cannot provide a trusted process identity")
	}
	// Model the identity installed by a successful mTLS handshake.
	processID := []byte("bound-process-id")
	game.SetContext(proxyIdentity{name: "game_1", gameProcessID: processID})
	if feed(game, profile) != gnet.None || len(p.forward) != 1 {
		t.Fatal("profile request was not forwarded")
	}
	if route := <-p.forward; route.msg.Src != "game_1" || !bytes.Equal(route.msg.GameProcessId, processID) {
		t.Fatal("DB must receive the connection-bound process identity")
	}
}
