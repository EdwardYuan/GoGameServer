package service_gate

import (
	"errors"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/protocol"
	"GoGameServer/src/service_common"

	gnet "github.com/panjf2000/gnet/v2"
)

// 只路由到示例 Game，客户端不能指定目标服务。
const demoGame = "game_1"

const maxClientOutput = 2 * (protocol.MaxTCPMessageSize + protocol.TCPPrefixSize)

type clientConnection struct {
	conn    gnet.Conn
	opened  time.Time
	pending atomic.Int64
	closing atomic.Bool
}

type ServiceGate struct {
	*service_common.ServerCommon
	proxy        *service_common.ProxyLink
	nextSession  atomic.Uint64
	sessionsMu   sync.RWMutex
	sessions     map[uint64]*clientConnection
	stopOnce     sync.Once
	listener     service_common.Listener
	registration *service_common.Registration
	*gnet.BuiltinEventEngine
}

func NewServiceGate(_name string, id int) *ServiceGate {
	s := &ServiceGate{
		ServerCommon:       service_common.NewServerCommon(_name, id),
		sessions:           make(map[uint64]*clientConnection),
		BuiltinEventEngine: new(gnet.BuiltinEventEngine),
	}
	s.nextSession.Store(rand.Uint64())
	s.proxy = service_common.NewProxyLink(s.Name, func(msg *pb.ProtoInternal, _ func([]byte) error) {
		s.handleMessage(msg)
	})
	return s
}

func (s *ServiceGate) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	lib.SugarLogger.Info("Service Gate Start: ", s.Name)
	if err = s.ServerCommon.Start(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			s.Stop()
		}
	}()
	bind := net.JoinHostPort(config.GameGateAddr, config.GameGatePort)
	host, port, err := service_common.AdvertisedTCPAddress(bind)
	if err != nil {
		return err
	}
	if err = s.proxy.Start(config.ProxyAddr); err != nil {
		return err
	}
	if err = s.listener.Start(s, "tcp://"+bind, gnet.WithMulticore(true),
		gnet.WithSocketRecvBuffer(lib.MaxReceiveBufCap), gnet.WithSocketSendBuffer(64*1024),
		gnet.WithTicker(true), gnet.WithLogger(lib.SugarLogger)); err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(s.Id), s.Name, "gate", host, port)
	if s.registration, err = service_common.RegisterService(config.EtcdUrl, info); err != nil {
		return err
	}
	go s.Run()
	return
}

func (s *ServiceGate) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if len(s.sessions) >= lib.MaxOnlineClientCount {
		return nil, gnet.Close
	}
	id := s.nextSession.Add(1)
	c.SetContext(id)
	s.sessions[id] = &clientConnection{conn: c, opened: time.Now()}
	return nil, gnet.None
}

func (s *ServiceGate) OnClose(c gnet.Conn, _ error) gnet.Action {
	if id, ok := c.Context().(uint64); ok {
		s.sessionsMu.Lock()
		delete(s.sessions, id)
		s.sessionsMu.Unlock()
		packet, err := codec.EncodeMessage(&pb.ProtoInternal{
			Cmd: pb.InternalClientDisconnected, Dst: demoGame, SessionId: id,
		})
		if err == nil {
			err = s.proxy.Send(packet)
		}
		// Game also expires idle bindings if the notification cannot be delivered.
		if !errors.Is(err, service_common.ErrProxyUnavailable) {
			lib.LogIfError(err, "Gate notify client disconnect")
		}
	}
	return gnet.None
}

func (s *ServiceGate) OnTick() (time.Duration, gnet.Action) {
	cutoff := time.Now().Add(-lib.MaxClientConnectionAge)
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for _, client := range s.sessions {
		if client.opened.Before(cutoff) {
			client.close()
		}
	}
	return time.Minute, gnet.None
}

func (s *ServiceGate) OnTraffic(c gnet.Conn) gnet.Action {
	return s.forwardTraffic(c, s.proxy.Send)
}

func (s *ServiceGate) forwardTraffic(c gnet.Conn, send func([]byte) error) gnet.Action {
	id := c.Context().(uint64)
	for c.InboundBuffered() >= protocol.TCPPrefixSize {
		prefix, err := c.Peek(protocol.TCPPrefixSize)
		if err != nil {
			return gnet.Close
		}
		n, err := protocol.TCPMessageLength(prefix)
		if err != nil {
			return gnet.Close
		}
		size := protocol.TCPPrefixSize + n
		if c.InboundBuffered() < size {
			return gnet.None
		}
		frame, err := c.Peek(size)
		if err != nil {
			return gnet.Close
		}
		// 编码时复制消息体，避免写协程持有 gnet 的接收缓冲区。
		packet, err := codec.EncodeMessage(&pb.ProtoInternal{
			Cmd: pb.InternalGateToProxy, Dst: demoGame, SessionId: id,
			Data: frame[protocol.TCPPrefixSize:],
		})
		if err != nil {
			return gnet.Close
		}
		if _, err := c.Discard(size); err != nil {
			return gnet.Close
		}
		if err := send(packet); errors.Is(err, service_common.ErrProxyQueueFull) {
			// 队列满时关闭来源连接，避免阻塞事件循环。
			return gnet.Close
		}
		// Proxy 不可用时丢弃请求，不发送回包，也不关闭客户端连接。
	}
	return gnet.None
}

func (s *ServiceGate) Stop() {
	s.stopOnce.Do(func() {
		s.ServerCommon.Stop()
		s.registration.Stop()
		lib.LogIfError(s.listener.Stop(), "ServiceGate stop listener")
		s.proxy.Stop()
	})
}

func (s *ServiceGate) Run() {
	<-s.CloseChan
}

func (s *ServiceGate) handleMessage(msg *pb.ProtoInternal) {
	if (msg.Cmd != pb.InternalProxyToGate && msg.Cmd != pb.InternalCloseClient) || msg.Dst != s.Name {
		return
	}
	s.sessionsMu.RLock()
	client := s.sessions[msg.SessionId]
	s.sessionsMu.RUnlock()
	if client == nil {
		return
	}
	if msg.Cmd == pb.InternalCloseClient {
		client.close()
		return
	}
	if client.closing.Load() {
		return
	}
	packet, err := protocol.EncodeTCPFrame(msg.Data)
	if err != nil {
		return
	}
	size := int64(len(packet))
	if client.pending.Add(size) > maxClientOutput {
		client.pending.Add(-size)
		client.close()
		return
	}
	if err := client.conn.AsyncWrite(packet, func(conn gnet.Conn, err error) error {
		client.pending.Add(-size)
		if err != nil || conn.OutboundBuffered() >= maxClientOutput {
			client.close()
		}
		return nil
	}); err != nil {
		client.pending.Add(-size)
		client.close()
		lib.LogIfError(err, "Gate 写入客户端失败")
	}
}

func (c *clientConnection) close() {
	if c.closing.CompareAndSwap(false, true) {
		lib.LogIfError(c.conn.Close(), "Gate close client")
	}
}

func (s *ServiceGate) LoadConfig(path string) error {
	return s.ServerCommon.LoadConfig(path)
}
