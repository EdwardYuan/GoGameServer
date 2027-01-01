package service_common

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
)

var (
	ErrProxyUnavailable = errors.New("proxy link not ready")
	ErrProxyQueueFull   = errors.New("proxy send queue full")
)

// ProxyLink 同时只维护一条到 Proxy 的出站连接。收到消息时传给回调的发送函数
// 只绑定当前连接，不会使用重连后的新连接。接收回调不能阻塞。
type ProxyLink struct {
	name          string                                      // 服务器名称
	gameProcessID []byte                                      // 游戏进程 ID
	receive       func(*pb.ProtoInternal, func([]byte) error) // 接收回调
	ctx           context.Context
	cancel        context.CancelFunc // 取消函数
	done          chan struct{}      // 完成通道

	mu      sync.Mutex    // 互斥锁
	started bool          // 是否已启动
	active  *proxySession // 当前连接
	tls     *tls.Config   // TLS 配置

	dial       func(context.Context, string, string) (net.Conn, error) // 拨号函数
	timeout    time.Duration                                           // 超时时间
	heartbeat  time.Duration                                           // 心跳间隔
	minBackoff time.Duration                                           // 最小重试间隔
	maxBackoff time.Duration
	jitter     func(time.Duration) time.Duration // 抖动函数
	queueSize  int                               // 发送队列大小
}

type proxySession struct {
	conn      net.Conn        // 连接
	stopClose func() bool     // 停止关闭函数
	out       chan proxyWrite // 发送队列
}

type proxyWrite struct {
	packet  []byte        // 数据包
	flushed chan struct{} // 已写入通道
}

func (l *ProxyLink) Ready() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active != nil && l.ctx.Err() == nil
}

// flush 等待此前入队的数据写入当前连接，不能证明对端已处理。
func (l *ProxyLink) flush(ctx context.Context) {
	l.mu.Lock()
	session := l.active
	l.mu.Unlock()
	if session == nil {
		return
	}
	flushed := make(chan struct{})
	select {
	case session.out <- proxyWrite{flushed: flushed}:
	case <-ctx.Done():
		return
	}
	select {
	case <-flushed:
	case <-ctx.Done():
	}
}

// FlushAndStop 为停机回复保留短暂的写出时间。
func (l *ProxyLink) FlushAndStop() {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	l.flush(ctx)
	cancel()
	l.Stop()
}

func NewProxyLink(name string, receive func(*pb.ProtoInternal, func([]byte) error)) *ProxyLink {
	ctx, cancel := context.WithCancel(context.Background())
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &ProxyLink{
		name: name, receive: receive, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		dial: dialer.DialContext, timeout: 5 * time.Second, heartbeat: 10 * time.Second,
		minBackoff: 100 * time.Millisecond, maxBackoff: 3 * time.Second, queueSize: 64,
		jitter: func(d time.Duration) time.Duration { return d/2 + rand.N(d-d/2) },
	}
}

// SetGameProcessID 由 Game 在 Start 前调用，断线重连继续使用同一启动标识。
func (l *ProxyLink) SetGameProcessID(id []byte) {
	l.gameProcessID = append([]byte(nil), id...)
}

// Start 要求首次握手成功；只有首次握手成功后的断线才会触发重连。
func (l *ProxyLink) Start(addr string) error {
	l.mu.Lock()
	if l.started || l.ctx.Err() != nil {
		l.mu.Unlock()
		return ErrProxyUnavailable
	}
	tlsConfig, err := ProxyTLSConfig(false)
	if err != nil {
		l.mu.Unlock()
		return err
	}
	if tlsConfig != nil {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			l.mu.Unlock()
			return fmt.Errorf("Proxy TLS 地址: %w", err)
		}
		tlsConfig.ServerName = host
	}
	l.tls = tlsConfig
	l.started = true
	l.mu.Unlock()

	session, err := l.connect(addr)
	if err != nil {
		close(l.done)
		return fmt.Errorf("连接 Proxy: %w", err)
	}
	go l.run(addr, session)
	return nil
}

func (l *ProxyLink) Stop() {
	l.cancel()
	l.mu.Lock()
	started := l.started
	l.mu.Unlock()
	if started {
		<-l.done
	}
}

func (l *ProxyLink) Send(packet []byte) error {
	return l.send(nil, packet)
}

func (l *ProxyLink) QueueDepth() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active == nil {
		return 0
	}
	return len(l.active.out)
}

func (l *ProxyLink) send(session *proxySession, packet []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil || l.active == nil || (session != nil && l.active != session) {
		return ErrProxyUnavailable
	}
	select {
	case l.active.out <- proxyWrite{packet: packet}:
		return nil
	default:
		return ErrProxyQueueFull
	}
}

func (l *ProxyLink) connect(addr string) (*proxySession, error) {
	if err := l.ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := l.dial(l.ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if l.tls != nil {
		conn = tls.Client(conn, l.tls)
	}
	session := &proxySession{
		conn: conn, out: make(chan proxyWrite, l.queueSize),
		stopClose: context.AfterFunc(l.ctx, func() { _ = conn.Close() }),
	}
	if err := l.handshake(conn); err != nil {
		l.disconnect(session)
		return nil, err
	}
	l.mu.Lock()
	if err := l.ctx.Err(); err != nil {
		l.mu.Unlock()
		l.disconnect(session)
		return nil, err
	}
	l.active = session
	l.mu.Unlock()
	lib.SugarLogger.Infof("Proxy link ready for %s", l.name)
	return session, nil
}

func (l *ProxyLink) handshake(conn net.Conn) error {
	if err := conn.SetDeadline(time.Now().Add(l.timeout)); err != nil {
		return err
	}
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{Cmd: pb.InternalProxySync, Dst: l.name, GameProcessId: l.gameProcessID})
	if err != nil {
		return err
	}
	if err := writeProxyPacket(conn, packet); err != nil {
		return err
	}
	msg, err := readProxyMessage(conn)
	if err != nil {
		return fmt.Errorf("handshake confirmation: %w", err)
	}
	if msg.Cmd != pb.InternalProxySyncAck || msg.Dst != l.name {
		return errors.New("invalid Proxy handshake confirmation")
	}
	return conn.SetDeadline(time.Time{})
}

func (l *ProxyLink) disconnect(session *proxySession) {
	l.mu.Lock()
	if l.active == session {
		l.active = nil
	}
	l.mu.Unlock()
	session.stopClose()
	_ = session.conn.Close()
}

func (l *ProxyLink) run(addr string, session *proxySession) {
	defer close(l.done)
	for {
		err := l.serve(session)
		if l.ctx.Err() != nil {
			return
		}
		lib.SugarLogger.Warnf("Proxy link disconnected for %s: %v; discarded %d queued packets",
			l.name, err, len(session.out))
		for delay := l.minBackoff; ; delay = min(delay*2, l.maxBackoff) {
			timer := time.NewTimer(l.jitter(delay))
			select {
			case <-l.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			session, err = l.connect(addr)
			if err == nil {
				break
			}
			if l.ctx.Err() != nil {
				return
			}
			lib.SugarLogger.Warnf("Proxy reconnect failed for %s: %v", l.name, err)
		}
	}
}

func (l *ProxyLink) serve(session *proxySession) error {
	readDone := make(chan struct{})
	var readErr error
	pong := make(chan uint64, 1)
	go func() {
		readErr = l.read(session, pong)
		l.disconnect(session)
		close(readDone)
	}()
	writeErr := l.write(session, pong, readDone)
	l.disconnect(session)
	<-readDone
	if writeErr != nil {
		return writeErr
	}
	return readErr
}

func (l *ProxyLink) read(session *proxySession, pong chan<- uint64) error {
	send := func(packet []byte) error { return l.send(session, packet) }
	for {
		msg, err := readProxyMessage(session.conn)
		if err != nil {
			return err
		}
		if msg.Cmd == pb.InternalProxyPong {
			if msg.Dst == l.name {
				select {
				case pong <- msg.SessionId:
				default:
				}
			}
		} else if l.receive != nil {
			l.receive(msg, send)
		}
	}
}

func (l *ProxyLink) write(session *proxySession, pong <-chan uint64, readDone <-chan struct{}) error {
	ticker := time.NewTicker(l.heartbeat)
	defer ticker.Stop()
	timer := time.NewTimer(l.timeout)
	timer.Stop()
	defer timer.Stop()
	var timeout <-chan time.Time
	var seq uint64
	write := func(packet []byte) error {
		if err := session.conn.SetWriteDeadline(time.Now().Add(l.timeout)); err != nil {
			return err
		}
		return writeProxyPacket(session.conn, packet)
	}
	for {
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-readDone:
			return nil
		case <-timeout:
			return errors.New("Proxy heartbeat timeout")
		case id := <-pong:
			if timeout != nil && id == seq {
				timer.Stop()
				timeout = nil
			}
		case <-ticker.C:
			if timeout != nil {
				continue
			}
			seq++
			packet, err := codec.EncodeMessage(&pb.ProtoInternal{
				Cmd: pb.InternalProxyPing, SessionId: seq,
			})
			if err != nil {
				return err
			}
			if err := write(packet); err != nil {
				return err
			}
			timer.Reset(l.timeout)
			timeout = timer.C
		case packet := <-session.out:
			if packet.flushed != nil {
				close(packet.flushed)
				continue
			}
			if err := write(packet.packet); err != nil {
				return err
			}
		}
	}
}

func readProxyMessage(conn net.Conn) (*pb.ProtoInternal, error) {
	body, err := codec.ReadFrameBody(conn)
	if err != nil {
		return nil, err
	}
	msg := &pb.ProtoInternal{}
	return msg, codec.Unmarshal(body, msg)
}

func writeProxyPacket(conn net.Conn, packet []byte) error {
	n, err := conn.Write(packet)
	if err == nil && n != len(packet) {
		return io.ErrShortWrite
	}
	return err
}
