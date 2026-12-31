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
	"GoGameServer/src/service_game/sessionpb"

	gnet "github.com/panjf2000/gnet/v2"
)

const maxClientOutput = 2 * (protocol.MaxTCPMessageSize + protocol.TCPPrefixSize)
const requestAdmissionTimeout = 5 * time.Second

type clientConnection struct {
	conn    gnet.Conn
	opened  time.Time
	pending atomic.Int64
	closing atomic.Bool
	game    atomic.Pointer[string]
}

type ServiceGate struct {
	*service_common.ServerCommon
	proxy        *service_common.ProxyLink
	nextSession  atomic.Uint64
	nextRequest  atomic.Uint64
	directory    service_common.Directory
	gameTarget   string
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
	s.gameTarget = config.GameGateTarget
	if err = s.directory.Start(config.EtcdUrl); err != nil {
		return err
	}
	// 已关闭连接仍可能处于 TIME_WAIT；允许 Gate 停机后立即重绑原端口。
	if err = s.listener.Start(s, "tcp://"+bind, gnet.WithMulticore(true), gnet.WithReuseAddr(true),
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
	if s.Draining() || len(s.sessions) >= lib.MaxOnlineClientCount {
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
		client := s.sessions[id]
		delete(s.sessions, id)
		s.sessionsMu.Unlock()
		if client == nil {
			return gnet.None
		}
		game := client.game.Load()
		if game == nil {
			return gnet.None
		}
		packet, err := codec.EncodeMessage(&pb.ProtoInternal{
			Cmd: pb.InternalClientDisconnected, Dst: *game, SessionId: id,
		})
		if err == nil {
			err = s.proxy.Send(packet)
		}
		// 如果断线通知未送达，Game 仍会清理空闲超时的绑定。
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
	s.sessionsMu.RLock()
	client := s.sessions[id]
	s.sessionsMu.RUnlock()
	if client == nil {
		return gnet.Close
	}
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
		err = s.forwardRequest(client, id, frame[protocol.TCPPrefixSize:], send)
		if _, err := c.Discard(size); err != nil {
			return gnet.Close
		}
		if err != nil {
			return gnet.Close
		}
	}
	return gnet.None
}

func (s *ServiceGate) forwardRequest(client *clientConnection, id uint64, data []byte, send func([]byte) error) error {
	header, err := protocol.DecodeHeader(data)
	if err != nil {
		return nil
	}
	started := time.Now()
	request := &pb.ProtoInternal{
		Cmd: pb.InternalGateToProxy, Src: s.Name, SessionId: id, Data: data,
		RequestId: s.nextRequest.Add(1), ClientSeq: header.Seq,
		DeadlineUnixMilli: started.Add(requestAdmissionTimeout).UnixMilli(),
	}
	if s.Draining() {
		s.Observe(request, "gate_forward", "draining", started)
		client.reject(header.Seq, "game_unavailable")
		return nil
	}
	target := client.game.Load()
	newRoute := target == nil
	if newRoute {
		candidate := s.gameCandidate()
		if candidate == "" {
			s.Observe(request, "gate_forward", "no_candidate", started)
			client.reject(header.Seq, "game_unavailable")
			return nil
		}
		target = &candidate
		client.game.Store(target)
	}
	request.Dst = *target
	packet, err := codec.EncodeMessage(request)
	if err != nil {
		s.Observe(request, "gate_forward", "encode_error", started)
		return err
	}
	err = send(packet)
	if errors.Is(err, service_common.ErrProxyUnavailable) {
		s.Observe(request, "gate_forward", "proxy_unavailable", started)
		if newRoute {
			client.game.Store(nil)
		}
		client.reject(header.Seq, "game_unavailable")
		return nil
	}
	switch {
	case errors.Is(err, service_common.ErrProxyQueueFull):
		s.Observe(request, "gate_forward", "overloaded", started)
		if newRoute {
			client.game.Store(nil)
		}
		client.reject(header.Seq, "game_overloaded")
		return nil
	case err != nil:
		s.Observe(request, "gate_forward", "send_error", started)
	default:
		s.Observe(request, "gate_forward", "queued", started)
	}
	return err
}

func (s *ServiceGate) Stop() {
	s.stopOnce.Do(func() {
		s.ServerCommon.Stop()
		s.sessionsMu.RLock()
		hasClients := len(s.sessions) != 0
		s.sessionsMu.RUnlock()
		// 保留已连接客户端的回复通道，给已转发工作一个有限的完成窗口。
		deadline := time.Now().Add(2250 * time.Millisecond)
		s.registration.Stop()
		if hasClients {
			time.Sleep(time.Until(deadline))
		}
		lib.LogIfError(s.listener.Stop(), "ServiceGate stop listener")
		s.directory.Stop()
		s.proxy.FlushAndStop()
	})
}

func (s *ServiceGate) Ready() bool {
	return !s.Draining() && s.listener.Ready() && s.registration.Current() && s.proxy.Ready() && s.gameCandidate() != ""
}

func (s *ServiceGate) ConnectionCount() int {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	return len(s.sessions)
}

func (s *ServiceGate) QueueDepth() int { return s.proxy.QueueDepth() }

func (s *ServiceGate) Run() {
	<-s.CloseChan
}

func (s *ServiceGate) handleMessage(msg *pb.ProtoInternal) {
	started := time.Now()
	if msg.Dst != s.Name {
		return
	}
	s.sessionsMu.RLock()
	client := s.sessions[msg.SessionId]
	s.sessionsMu.RUnlock()
	if client == nil {
		return
	}
	target := client.game.Load()
	if target == nil || *target != msg.Src {
		return
	}
	switch msg.Cmd {
	case pb.InternalCloseClient:
		client.close()
	case pb.InternalProxyToGate:
		if msg.RequestId != 0 {
			s.Observe(msg, "gate_reply", "received", started)
		}
		client.write(msg.Data)
	case pb.InternalRouteFailure:
		if msg.RequestId == 0 {
			return
		}
		s.Observe(msg, "gate_reply", service_common.RouteOutcome(msg.Status), started)
		switch msg.Status {
		case pb.RouteStatus_ROUTE_UNAVAILABLE:
			client.reject(msg.ClientSeq, "game_unavailable")
		case pb.RouteStatus_ROUTE_OVERLOADED:
			client.reject(msg.ClientSeq, "game_overloaded")
		case pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED:
			client.reject(msg.ClientSeq, "game_deadline_exceeded")
		}
	}
}

func (client *clientConnection) reject(seq int32, code string) {
	data, err := protocol.NewMessageProto(seq, &sessionpb.Rejection{Code: code}).Encode()
	if err == nil {
		client.write(data)
	}
}

func (client *clientConnection) write(data []byte) {
	if client.closing.Load() {
		return
	}
	packet, err := protocol.EncodeTCPFrame(data)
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
