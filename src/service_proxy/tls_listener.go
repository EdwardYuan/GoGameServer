package service_proxy

import (
	"context"
	"crypto/tls"
	"sync"
	"sync/atomic"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/service_common"

	gnet "github.com/panjf2000/gnet/v2"
)

type proxyTLSListener struct {
	cancel context.CancelFunc // 取消函数
	done   chan struct{}      // 完成通道
	ready  atomic.Bool        // 就绪状态
}

func (l *proxyTLSListener) start(proxy *ServiceProxy, addr string, cfg *tls.Config) error {
	listener, err := tls.Listen("tcp", addr, cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel, l.done = cancel, make(chan struct{})
	l.ready.Store(true)
	go func() {
		var clients sync.WaitGroup
		slots := make(chan struct{}, lib.MaxGameServerCount)
		stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
		defer func() {
			l.ready.Store(false)
			cancel()
			stop()
			_ = listener.Close()
			clients.Wait()
			close(l.done)
		}()
		for {
			conn, err := listener.Accept()
			if err != nil {
				if ctx.Err() == nil {
					lib.LogIfError(err, "Proxy TLS 监听停止")
				}
				return
			}
			tlsConn := conn.(*tls.Conn)
			select {
			case slots <- struct{}{}:
				clients.Go(func() {
					defer func() { <-slots }()
					proxy.serveTLS(ctx, tlsConn)
				})
			default:
				_ = tlsConn.NetConn().Close()
			}
		}
	}()
	return nil
}

func (l *proxyTLSListener) stop() {
	if l.cancel != nil {
		l.cancel()
		<-l.done
	}
}

type proxyTLSConn struct {
	conn    *tls.Conn
	ctx     context.Context
	out     chan []byte
	pending atomic.Int64
	// 只有读取协程设置和读取实例绑定。
	binding any
}

func (c *proxyTLSConn) Context() any          { return c.binding }
func (c *proxyTLSConn) SetContext(value any)  { c.binding = value }
func (c *proxyTLSConn) OutboundBuffered() int { return int(c.pending.Load()) }

func (c *proxyTLSConn) matchesService(name string) bool {
	chains := c.conn.ConnectionState().VerifiedChains
	if len(chains) == 0 {
		return false
	}
	uris := chains[0][0].URIs
	return len(uris) == 1 && uris[0].String() == "spiffe://gogameserver/service/"+name
}

func (c *proxyTLSConn) Write(packet []byte) (int, error) {
	if err := c.AsyncWrite(packet, nil); err != nil {
		return 0, err
	}
	return len(packet), nil
}

func (c *proxyTLSConn) AsyncWrite(packet []byte, _ gnet.AsyncCallback) error {
	if c.ctx.Err() != nil {
		return service_common.ErrProxyUnavailable
	}
	c.pending.Add(int64(len(packet)))
	select {
	case c.out <- packet:
		return nil
	default:
		c.pending.Add(-int64(len(packet)))
		return service_common.ErrProxyQueueFull
	}
}

func (p *ServiceProxy) serveTLS(parent context.Context, conn *tls.Conn) {
	ctx, cancel := context.WithCancel(parent)
	// 直接关闭底层连接，立即唤醒握手以及阻塞中的读写。
	stop := context.AfterFunc(ctx, func() { _ = conn.NetConn().Close() })
	defer stop()
	defer conn.NetConn().Close()
	defer cancel()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := conn.HandshakeContext(ctx); err != nil {
		return
	}
	peer := &proxyTLSConn{conn: conn, ctx: ctx, out: make(chan []byte, 16)}
	defer p.unbind(peer)
	written := make(chan struct{})
	go func() {
		defer close(written)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case packet := <-peer.out:
				_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				n, err := conn.Write(packet)
				peer.pending.Add(-int64(len(packet)))
				if err != nil || n != len(packet) {
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-written
	}()
	for {
		frame, err := codec.ReadFrameBody(conn)
		if err != nil || p.handleFrame(frame, peer) != gnet.None {
			return
		}
		// 常规读超时覆盖多个心跳周期，并限制半包占用连接的时间。
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	}
}
