package service_proxy

import (
	"bytes"
	"testing"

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
}

func (c *routingConn) Context() any         { return c.ctx }
func (c *routingConn) SetContext(v any)     { c.ctx = v }
func (c *routingConn) InboundBuffered() int { return len(c.in) }
func (c *routingConn) Peek(n int) ([]byte, error) {
	if n > len(c.in) {
		return nil, codec.ErrIncompletePacket
	}
	return c.in[:n], nil
}
func (c *routingConn) Discard(n int) (int, error) { c.in = c.in[n:]; return n, nil }

func TestProxyRouting(t *testing.T) {
	logger := lib.SugarLogger
	lib.SugarLogger = zap.NewNop().Sugar()
	t.Cleanup(func() { lib.SugarLogger = logger })
	p := &ServiceProxy{
		ServiceConnections: make(map[string]gnet.Conn),
		forward:            make(chan routedMessage, 1),
	}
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
				route.msg.Dst != dst || route.msg.SessionId != 42 || !bytes.Equal(route.msg.Data, []byte("payload")) {
				t.Fatalf("转发目标或信封错误：%v", route.msg)
			}
		default:
			t.Fatal("没有转发消息")
		}
	}
	syncMsg := func(name string) *pb.ProtoInternal {
		return &pb.ProtoInternal{Cmd: pb.InternalProxySync, Dst: name}
	}
	request := &pb.ProtoInternal{Cmd: pb.InternalGateToProxy, Src: "gate_9", Dst: "game_1", SessionId: 42, Data: []byte("payload")}
	if feed(game, syncMsg("game_1")) != gnet.None || feed(new(routingConn), request) != gnet.Close ||
		feed(game, request) != gnet.Close || len(p.forward) != 0 {
		t.Fatal("未握手或角色不符的来源不应转发")
	}
	if feed(gate, syncMsg("gate_1"), request) != gnet.None {
		t.Fatal("握手和业务帧应按顺序处理")
	}
	check(game, pb.InternalProxyToGame, "gate_1", "game_1")

	reply := &pb.ProtoInternal{Cmd: pb.InternalGameToProxy, Dst: "gate_1", SessionId: 42, Data: request.Data}
	if feed(game, reply) != gnet.None {
		t.Fatal("合法回包不应关闭连接")
	}
	check(gate, pb.InternalProxyToGate, "game_1", "gate_1")
	if feed(gate, request, request) != gnet.Close {
		t.Fatal("队列已满时应关闭来源连接")
	}
	check(game, pb.InternalProxyToGame, "gate_1", "game_1")

	replacement := new(routingConn)
	feed(replacement, syncMsg("gate_1"))
	p.OnClose(gate, nil)
	feed(game, reply)
	check(replacement, pb.InternalProxyToGate, "game_1", "gate_1")
	p.OnClose(replacement, nil)
	if feed(game, reply) != gnet.None || len(p.forward) != 0 {
		t.Fatal("目标断开后不应转发回包")
	}
}
