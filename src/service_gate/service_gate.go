package service_gate

import (
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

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

type ServiceGate struct {
	*service_common.ServerCommon
	proxy       *service_common.ProxyLink
	nextSession atomic.Uint64
	sessionsMu  sync.RWMutex
	sessions    map[uint64]gnet.Conn
	stopOnce    sync.Once
	listener    service_common.Listener
	*gnet.BuiltinEventEngine
}

func NewServiceGate(_name string, id int) *ServiceGate {
	s := &ServiceGate{
		ServerCommon:       service_common.NewServerCommon(_name, id),
		sessions:           make(map[uint64]gnet.Conn),
		BuiltinEventEngine: new(gnet.BuiltinEventEngine),
	}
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
	if err = s.proxy.Start(config.ProxyAddr); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			s.proxy.Stop()
		}
	}()
	if err = s.registerService(); err != nil {
		return err
	}
	addr := "tcp://" + net.JoinHostPort(config.GameGateAddr, config.GameGatePort)
	if err = s.listener.Start(s, addr, gnet.WithMulticore(true),
		gnet.WithSocketRecvBuffer(lib.MaxReceiveBufCap), gnet.WithLogger(lib.SugarLogger)); err != nil {
		return err
	}
	go s.Run()
	return
}

// registerService 将 Gate 的对外地址写入 etcd。
func (s *ServiceGate) registerService() error {
	port, err := strconv.Atoi(config.GameGatePort)
	if err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(s.Id), s.Name, "gate", lib.GetLocalIP(lib.IPv4), int32(port))
	return service_common.RegisterService(config.EtcdUrl, info)
}

func (s *ServiceGate) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	id := s.nextSession.Add(1)
	c.SetContext(id)
	s.sessionsMu.Lock()
	s.sessions[id] = c
	s.sessionsMu.Unlock()
	return nil, gnet.None
}

func (s *ServiceGate) OnClose(c gnet.Conn, _ error) gnet.Action {
	if id, ok := c.Context().(uint64); ok {
		s.sessionsMu.Lock()
		delete(s.sessions, id)
		s.sessionsMu.Unlock()
	}
	return gnet.None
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
		s.proxy.Stop()
		lib.LogIfError(s.listener.Stop(), "ServiceGate stop listener")
	})
}

func (s *ServiceGate) Run() {
	<-s.CloseChan
}

func (s *ServiceGate) handleMessage(msg *pb.ProtoInternal) {
	if msg.Cmd != pb.InternalProxyToGate || msg.Dst != s.Name {
		return
	}
	s.sessionsMu.RLock()
	conn := s.sessions[msg.SessionId]
	s.sessionsMu.RUnlock()
	if conn == nil {
		return
	}
	packet, err := protocol.EncodeTCPFrame(msg.Data)
	if err != nil {
		return
	}
	if err := conn.AsyncWrite(packet, nil); err != nil {
		lib.LogIfError(err, "Gate 写入客户端失败")
	}
}

func (s *ServiceGate) LoadConfig(path string) error {
	return s.ServerCommon.LoadConfig(path)
}
