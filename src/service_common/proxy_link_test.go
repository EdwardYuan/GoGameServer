package service_common

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"go.uber.org/zap"
)

func testProxyLink(t *testing.T) *ProxyLink {
	t.Helper()
	logger := lib.SugarLogger
	lib.SugarLogger = zap.NewNop().Sugar()
	t.Cleanup(func() { lib.SugarLogger = logger })
	link := NewProxyLink("gate_1", nil)
	link.jitter = func(d time.Duration) time.Duration { return d }
	link.queueSize = 1
	return link
}

func readLinkMessage(t *testing.T, conn net.Conn, cmd int32) *pb.ProtoInternal {
	t.Helper()
	msg, err := readProxyMessage(conn)
	if err != nil || msg.Cmd != cmd {
		t.Fatalf("want command %d, got %v (%v)", cmd, msg, err)
	}
	return msg
}

func linkPacket(t *testing.T, msg *pb.ProtoInternal) []byte {
	t.Helper()
	packet, err := codec.EncodeMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	return packet
}

func ackLink(t *testing.T, peer net.Conn, name string) {
	t.Helper()
	msg := readLinkMessage(t, peer, pb.InternalProxySync)
	if msg.Dst != name {
		t.Fatalf("wrong handshake destination: %v", msg)
	}
	if err := writeProxyPacket(peer, linkPacket(t, &pb.ProtoInternal{Cmd: pb.InternalProxySyncAck, Dst: name})); err != nil {
		t.Fatal(err)
	}
}

func usePipeDialer(link *ProxyLink) <-chan net.Conn {
	dials := make(chan net.Conn)
	link.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, peer := net.Pipe()
		select {
		case dials <- peer:
			return conn, nil
		case <-ctx.Done():
			conn.Close()
			peer.Close()
			return nil, ctx.Err()
		}
	}
	return dials
}

func TestProxyLinkQueueAndReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := testProxyLink(t)
		dials := usePipeDialer(link)
		senders := make(chan func([]byte) error, 1)
		link.receive = func(_ *pb.ProtoInternal, send func([]byte) error) { senders <- send }
		started := make(chan error, 1)
		go func() { started <- link.Start("proxy") }()
		defer link.Stop()
		first := <-dials
		defer first.Close()
		packet := linkPacket(t, &pb.ProtoInternal{Cmd: pb.InternalGateToProxy, SessionId: 1})
		if err := link.Send(packet); !errors.Is(err, ErrProxyUnavailable) {
			t.Fatalf("send before handshake: %v", err)
		}
		ackLink(t, first, link.name)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		if err := writeProxyPacket(first, linkPacket(t, &pb.ProtoInternal{Cmd: pb.InternalProxyToGate})); err != nil {
			t.Fatal(err)
		}
		oldSend := <-senders
		if err := link.Send(packet); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // 写协程正在等待第一帧写入完成。
		if err := link.Send(packet); err != nil {
			t.Fatal(err)
		}
		if err := link.Send(packet); !errors.Is(err, ErrProxyQueueFull) {
			t.Fatalf("send on a full queue: %v", err)
		}
		first.Close()
		second := <-dials
		defer second.Close()
		ackLink(t, second, link.name)
		synctest.Wait()
		if err := oldSend(packet); !errors.Is(err, ErrProxyUnavailable) {
			t.Fatalf("old sender reached replacement: %v", err)
		}
		if err := link.Send(linkPacket(t, &pb.ProtoInternal{Cmd: pb.InternalGateToProxy, SessionId: 2})); err != nil {
			t.Fatal(err)
		}
		if got := readLinkMessage(t, second, pb.InternalGateToProxy); got.SessionId != 2 {
			t.Fatalf("old queue replayed on replacement: %v", got)
		}
		// Stop 必须解除读阻塞和 Write 中的写阻塞。
		if err := link.Send(packet); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		before := time.Now()
		link.Stop()
		if time.Since(before) != 0 {
			t.Fatal("Stop waited for an I/O deadline")
		}
	})
}

func TestProxyLinkHeartbeatAndHandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := testProxyLink(t)
		dials := usePipeDialer(link)
		started := make(chan error, 1)
		go func() { started <- link.Start("proxy") }()
		defer link.Stop()
		first := <-dials
		defer first.Close()
		ackLink(t, first, link.name)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		ping := readLinkMessage(t, first, pb.InternalProxyPing)
		pong := &pb.ProtoInternal{Cmd: pb.InternalProxyPong, Dst: link.name, SessionId: ping.SessionId}
		if err := writeProxyPacket(first, linkPacket(t, pong)); err != nil {
			t.Fatal(err)
		}
		if next := readLinkMessage(t, first, pb.InternalProxyPing); next.SessionId == ping.SessionId {
			t.Fatal("heartbeat sequence was reused")
		}
		if err := writeProxyPacket(first, linkPacket(t, pong)); err != nil {
			t.Fatal(err)
		}
		before := time.Now()
		second := <-dials
		defer second.Close()
		if got := time.Since(before); got != link.timeout+link.minBackoff {
			t.Fatalf("heartbeat timeout/backoff: %v", got)
		}
		readLinkMessage(t, second, pb.InternalProxySync) // 不回握手确认。
		before = time.Now()
		third := <-dials
		defer third.Close()
		if got := time.Since(before); got != link.timeout+2*link.minBackoff {
			t.Fatalf("handshake timeout/backoff: %v", got)
		}
		// Stop 会中断仍在等待写入握手帧的连接。
		before = time.Now()
		link.Stop()
		if time.Since(before) != 0 {
			t.Fatal("Stop waited for the handshake deadline")
		}
	})
}

func TestProxyLinkStopCancelsDialAndBackoff(t *testing.T) {
	t.Run("dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			link := testProxyLink(t)
			entered := make(chan struct{})
			link.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			started := make(chan error, 1)
			go func() { started <- link.Start("proxy") }()
			<-entered
			link.Stop()
			if err := <-started; !errors.Is(err, context.Canceled) {
				t.Fatalf("initial dial not cancelled: %v", err)
			}
		})
	})
	t.Run("backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			link := testProxyLink(t)
			conn, peer := net.Pipe()
			defer peer.Close()
			link.dial = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
			inBackoff := make(chan struct{}, 1)
			link.jitter = func(d time.Duration) time.Duration {
				inBackoff <- struct{}{}
				return d
			}
			started := make(chan error, 1)
			go func() { started <- link.Start("proxy") }()
			defer link.Stop()
			ackLink(t, peer, link.name)
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			peer.Close()
			<-inBackoff
			before := time.Now()
			link.Stop()
			if time.Since(before) != 0 {
				t.Fatal("Stop waited for the backoff timer")
			}
		})
	})
}
