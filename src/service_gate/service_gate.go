package service_gate

import (
	"fmt"
	"io"
	"net"
	"strconv"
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

// M1 只路由到一个示例 Game；不从客户端消息中接受服务名。
const demoGame = "game_1"

type ServiceGate struct {
	*service_common.ServerCommon
	proxyConn   net.Conn
	toProxy     chan []byte
	proxyDone   chan struct{}
	nextSession atomic.Uint64
	sessionsMu  sync.RWMutex
	sessions    map[uint64]gnet.Conn
	stopOnce    sync.Once
	listener    service_common.Listener
	*gnet.BuiltinEventEngine
}

func NewServiceGate(_name string, id int) *ServiceGate {
	return &ServiceGate{
		ServerCommon:       service_common.NewServerCommon(_name, id),
		toProxy:            make(chan []byte, 64),
		proxyDone:          make(chan struct{}),
		sessions:           make(map[uint64]gnet.Conn),
		BuiltinEventEngine: new(gnet.BuiltinEventEngine),
	}
}

func (s *ServiceGate) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	lib.SugarLogger.Info("Service Gate Start: ", s.Name)
	if err = s.ServerCommon.Start(); err != nil {
		return err
	}
	if err = s.connectToProxy(); err != nil {
		return fmt.Errorf("连接 Proxy: %w", err)
	}
	defer func() {
		if err != nil {
			_ = s.proxyConn.Close()
			s.proxyConn = nil
		}
	}()
	if err = s.registerService(); err != nil {
		return err
	}
	// 主动连接 Proxy 后发送握手，Proxy 才能把该连接绑定到 gate 名称。
	if err = s.syncProxyConnection(); err != nil {
		return fmt.Errorf("连接 Proxy 后发送握手: %w", err)
	}

	addr := "tcp://" + net.JoinHostPort(config.GameGateAddr, config.GameGatePort)
	if err = s.listener.Start(s, addr, gnet.WithMulticore(true),
		gnet.WithSocketRecvBuffer(lib.MaxReceiveBufCap), gnet.WithLogger(lib.SugarLogger)); err != nil {
		return err
	}
	go s.Run()
	go s.readProxy()
	return
}

func (s *ServiceGate) connectToProxy() error {
	conn, err := net.DialTimeout("tcp", config.ProxyAddr, 5*time.Second)
	if err != nil {
		return err
	}
	s.proxyConn = conn
	return nil
}

// registerService 注册 Gate 的对外服务地址；db/login 当前不走该注册路径。
func (s *ServiceGate) registerService() error {
	port, err := strconv.Atoi(config.GameGatePort)
	if err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(s.Id), s.Name, "gate", lib.GetLocalIP(lib.IPv4), int32(port))
	return service_common.RegisterService(config.EtcdUrl, info)
}

// syncProxyConnection 发送 InternalProxySync 握手，让 Proxy 记录 gateName -> conn。
func (s *ServiceGate) syncProxyConnection() error {
	if s.proxyConn == nil {
		return net.ErrClosed
	}
	msg := &pb.ProtoInternal{
		Cmd: pb.InternalProxySync,
		Dst: s.Name,
	}
	packet, err := codec.EncodeMessage(msg)
	if err != nil {
		return err
	}
	return s.writeProxy(packet)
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
		// 编码时复制消息体，不能把 gnet 接收缓冲区交给写入协程。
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
		select {
		case <-s.proxyDone:
			return gnet.Close
		default:
		}
		select {
		case s.toProxy <- packet:
		default:
			// 队列满时关闭来源连接，不阻塞网络事件循环。
			return gnet.Close
		}
	}
	return gnet.None
}

func (s *ServiceGate) Stop() {
	s.stopOnce.Do(func() {
		s.ServerCommon.Stop()
		lib.LogIfError(s.listener.Stop(), "ServiceGate stop listener")
		if s.proxyConn != nil {
			if err := s.proxyConn.Close(); err != nil {
				lib.LogIfError(err, "ServiceGate close proxy connection error")
			}
		}
	})
}

// Run 在握手写完后启动，是业务帧唯一的写入者。
func (s *ServiceGate) Run() {
	for {
		select {
		case packet := <-s.toProxy:
			if err := s.writeProxy(packet); err != nil {
				lib.LogIfError(err, "Gate 写入 Proxy 失败")
				_ = s.proxyConn.Close()
				return
			}
		case <-s.proxyDone:
			return
		case <-s.CloseChan:
			return
		}
	}
}

func (s *ServiceGate) writeProxy(packet []byte) error {
	if err := s.proxyConn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	n, err := s.proxyConn.Write(packet)
	if err == nil && n != len(packet) {
		return io.ErrShortWrite
	}
	return err
}

func (s *ServiceGate) readProxy() {
	defer close(s.proxyDone)
	defer s.proxyConn.Close()
	for {
		body, err := codec.ReadFrameBody(s.proxyConn)
		if err != nil {
			return
		}
		msg := &pb.ProtoInternal{}
		if err := codec.Unmarshal(body, msg); err != nil {
			continue
		}
		s.handleMessage(msg)
	}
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
