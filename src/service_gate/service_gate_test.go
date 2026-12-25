package service_gate

import (
	"bytes"
	"testing"

	"GoGameServer/src/codec"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	gnet "github.com/panjf2000/gnet/v2"
)

type testConn struct {
	gnet.Conn
	ctx any
	in  []byte
	out [][]byte
}

func (c *testConn) Context() any               { return c.ctx }
func (c *testConn) SetContext(ctx any)         { c.ctx = ctx }
func (c *testConn) InboundBuffered() int       { return len(c.in) }
func (c *testConn) Peek(n int) ([]byte, error) { return c.in[:n], nil }
func (c *testConn) Discard(n int) (int, error) { c.in = c.in[n:]; return n, nil }
func (c *testConn) AsyncWrite(p []byte, _ gnet.AsyncCallback) error {
	c.out = append(c.out, bytes.Clone(p))
	return nil
}

func TestGateClientFramingAndSessionRouting(t *testing.T) {
	s := NewServiceGate("gate_1", 1)
	a, b := new(testConn), new(testConn)
	s.OnOpen(a)
	s.OnOpen(b)
	inner := []byte{8, 0, 0xa2, 0x0f, 0, 0, 7, 0, 0, 0}
	wire, err := protocol.EncodeTCPFrame(inner)
	if err != nil {
		t.Fatal(err)
	}
	a.in = bytes.Clone(wire[:len(wire)-1])
	if action := s.OnTraffic(a); action != gnet.None || len(s.toProxy) != 0 || len(a.in) != len(wire)-1 {
		t.Fatal("收到半包时不应消费数据或转发")
	}
	a.in = append(a.in, wire[len(wire)-1:]...)
	b.in = bytes.Clone(wire)
	s.OnTraffic(a)
	s.OnTraffic(b)
	for _, conn := range []*testConn{a, b} {
		select {
		case packet := <-s.toProxy:
			body, err := codec.ReadFrameBody(bytes.NewReader(packet))
			if err != nil {
				t.Fatal(err)
			}
			msg := &pb.ProtoInternal{}
			if err := codec.Unmarshal(body, msg); err != nil {
				t.Fatal(err)
			}
			if msg.Cmd != pb.InternalGateToProxy || msg.Dst != demoGame ||
				msg.SessionId != conn.ctx.(uint64) || !bytes.Equal(msg.Data, inner) {
				t.Fatalf("错误的上行信封：%v", msg)
			}
		default:
			t.Fatal("没有转发完整帧")
		}
	}
	reply := &pb.ProtoInternal{
		Cmd: pb.InternalProxyToGate, Dst: s.Name, SessionId: a.ctx.(uint64), Data: inner,
	}
	s.handleMessage(reply)
	if len(a.out) != 1 || !bytes.Equal(a.out[0], wire) || len(b.out) != 0 {
		t.Fatal("回包没有只写回来源连接")
	}
	s.OnClose(a, nil)
	c := new(testConn)
	s.OnOpen(c)
	s.handleMessage(reply)
	if len(a.out) != 1 || len(b.out) != 0 || len(c.out) != 0 {
		t.Fatal("迟到回包不应投递到任何连接")
	}
}
