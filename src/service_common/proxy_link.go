package service_common

import (
	"context"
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
	name    string
	receive func(*pb.ProtoInternal, func([]byte) error)
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}

	mu      sync.Mutex
	started bool
	active  *proxySession

	dial       func(context.Context, string, string) (net.Conn, error)
	timeout    time.Duration
	heartbeat  time.Duration
	minBackoff time.Duration
	maxBackoff time.Duration
	jitter     func(time.Duration) time.Duration
	queueSize  int
}

type proxySession struct {
	conn      net.Conn
	stopClose func() bool
	out       chan []byte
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

// Start 要求首次握手成功；只有首次握手成功后的断线才会触发重连。
func (l *ProxyLink) Start(addr string) error {
	l.mu.Lock()
	if l.started || l.ctx.Err() != nil {
		l.mu.Unlock()
		return ErrProxyUnavailable
	}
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

func (l *ProxyLink) send(session *proxySession, packet []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil || l.active == nil || (session != nil && l.active != session) {
		return ErrProxyUnavailable
	}
	select {
	case l.active.out <- packet:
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
	session := &proxySession{
		conn: conn, out: make(chan []byte, l.queueSize),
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
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{Cmd: pb.InternalProxySync, Dst: l.name})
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
			if err := write(packet); err != nil {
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
