package service_proxy

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"

	gnet "github.com/panjf2000/gnet/v2"
)

// ServiceProxy 负责服务注册和消息路由。
type ServiceProxy struct {
	*service_common.ServerCommon
	gnet.BuiltinEventEngine
	// ServiceConnections 将 game_1、gate_1 等服务名映射到通过 InternalProxySync 握手绑定的连接。
	ServiceConnections map[string]proxyConn         // 服务连接
	forward            chan routedMessage           // 转发消息
	done               chan struct{}                // 完成信号
	mu                 sync.RWMutex                 // 读写锁
	stopOnce           sync.Once                    // 停止一次
	listener           service_common.Listener      // 监听器
	tlsListener        proxyTLSListener             // TLS 监听器
	registration       *service_common.Registration // 注册信息
	businessOperations map[string]string            // 业务操作
	businessRoles      map[string]struct{}          // 业务角色
}

type routedMessage struct {
	conn proxyConn         // 连接
	msg  *pb.ProtoInternal // 消息
}

type proxyIdentity struct {
	name          string // 名称
	gameProcessID []byte // 游戏进程 ID
}

// proxyConn 让两种监听方式复用相同的握手、路由和过载处理。
type proxyConn interface {
	io.Writer                                    // 写入
	Context() any                                // 获取上下文
	SetContext(any)                              // 设置上下文
	OutboundBuffered() int                       // 出站缓冲
	AsyncWrite([]byte, gnet.AsyncCallback) error // 异步写入
}

func NewServiceProxy(_name string, id int) *ServiceProxy {
	return &ServiceProxy{
		ServerCommon:       service_common.NewServerCommon(_name, id),
		forward:            make(chan routedMessage, lib.MaxMessageCount),
		ServiceConnections: make(map[string]proxyConn, lib.MaxGameServerCount),
		businessOperations: make(map[string]string),
		businessRoles:      make(map[string]struct{}),
	}
}

// RegisterBusinessOperation 在启动前配置允许 Game 调用的操作和目标服务。
func (p *ServiceProxy) RegisterBusinessOperation(role, operation string) error {
	if role == "" || strings.ContainsAny(role, "_/") || serviceTypeFromName(role+"_1") != "" ||
		operation == "" || p.businessOperations[operation] != "" {
		return fmt.Errorf("业务路由无效或重复：%q → %q", operation, role)
	}
	p.businessOperations[operation] = role
	p.businessRoles[role] = struct{}{}
	return nil
}

func (p *ServiceProxy) routingRole(name string) string {
	role, suffix, ok := strings.Cut(name, "_")
	if _, registered := p.businessRoles[role]; ok && registered && suffix != "" {
		return role
	}
	return serviceTypeFromName(name)
}

func (p *ServiceProxy) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	if err = p.ServerCommon.Start(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			p.Stop()
		}
	}()
	host, port, err := service_common.AdvertisedTCPAddress(config.ProxyAddr)
	if err != nil {
		return err
	}
	tlsConfig, err := service_common.ProxyTLSConfig(true)
	if err != nil {
		return err
	}
	if tlsConfig != nil {
		err = p.tlsListener.start(p, config.ProxyAddr, tlsConfig)
	} else {
		// 即使旧 TCP 连接仍处于 TIME_WAIT，也允许立即在原地址重启。
		err = p.listener.Start(p, config.ProxyAddr, gnet.WithMulticore(true), gnet.WithReuseAddr(true))
	}
	if err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(p.Id), p.Name, "proxy", host, port)
	if p.registration, err = service_common.RegisterService(config.EtcdUrl, info); err != nil {
		return err
	}
	p.done = make(chan struct{})
	go p.Run()
	return nil
}

func (p *ServiceProxy) OnTraffic(c gnet.Conn) (action gnet.Action) {
	frameCodec := codec.DefaultFrameCodec()
	for {
		frame, err := frameCodec.Decode(c)
		if err == codec.ErrIncompletePacket {
			return
		}
		if err != nil {
			lib.LogErrorAndReturn(err, "ServiceProxy decode frame error")
			return gnet.Close
		}
		if action := p.handleFrame(frame.Body, c); action != gnet.None {
			return action
		}
	}
}

func (p *ServiceProxy) handleFrame(frame []byte, c proxyConn) gnet.Action {
	started := time.Now()
	msg := &pb.ProtoInternal{}
	if err := codec.Unmarshal(frame, msg); err != nil {
		lib.LogIfError(err, "ServiceProxy unmarshal message error")
		return gnet.Close
	}
	identity, _ := c.Context().(proxyIdentity)
	name := identity.name
	if msg.Cmd == pb.InternalProxySync {
		role := p.routingRole(msg.Dst)
		_, business := p.businessRoles[role]
		if p.Draining() || name != "" || (role != "gate" && role != "game" && role != "login" && role != "dbserver" && !business) {
			return gnet.Close
		}
		if len(msg.GameProcessId) != 0 && (role != "game" || len(msg.GameProcessId) != 16) {
			return gnet.Close
		}
		var gameProcessID []byte
		if peer, ok := c.(*proxyTLSConn); ok {
			if !peer.matchesService(msg.Dst) {
				lib.SugarLogger.Warn("Proxy 拒绝证书身份与握手实例不一致的连接")
				return gnet.Close
			}
			gameProcessID = msg.GameProcessId
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.Draining() || p.ServiceConnections[msg.Dst] != nil {
			// 旧连接解绑前，同名握手不能替换当前路由。
			return gnet.Close
		}
		// 先写入握手确认，再发布绑定，防止其他连接转发的业务帧抢在确认之前。
		if err := writeProxyControl(c, pb.InternalProxySyncAck, msg.Dst, 0); err != nil {
			lib.LogIfError(err, "Proxy handshake confirmation")
			return gnet.Close
		}
		c.SetContext(proxyIdentity{name: msg.Dst, gameProcessID: gameProcessID})
		p.ServiceConnections[msg.Dst] = c
		lib.SugarLogger.Infof("Proxy bound service %s", msg.Dst)
		return gnet.None
	}
	if msg.Cmd == pb.InternalProxyPing {
		p.mu.RLock()
		active := name != "" && p.ServiceConnections[name] == c
		p.mu.RUnlock()
		if !active {
			return gnet.Close
		}
		if err := writeProxyControl(c, pb.InternalProxyPong, name, msg.SessionId); err != nil {
			lib.LogIfError(err, "Proxy heartbeat response")
			return gnet.Close
		}
		return gnet.None
	}

	var srcRole, dstRole string
	switch msg.Cmd {
	case pb.InternalGateToProxy:
		srcRole, dstRole, msg.Cmd = "gate", "game", pb.InternalProxyToGame
	case pb.InternalGameToProxy:
		srcRole, dstRole, msg.Cmd = "game", "gate", pb.InternalProxyToGate
	case pb.InternalClientDisconnected:
		srcRole, dstRole = "gate", "game"
	case pb.InternalAuthRequest:
		if msg.RequestId == 0 {
			return gnet.Close
		}
		srcRole, dstRole = "game", "login"
	case pb.InternalAuthResponse:
		srcRole, dstRole = "login", "game"
	case pb.InternalProfileRequest:
		if msg.RequestId == 0 {
			return gnet.Close
		}
		srcRole, dstRole = "game", "dbserver"
	case pb.InternalProfileResponse:
		srcRole, dstRole = "dbserver", "game"
	case pb.InternalBusinessRequest, pb.InternalBusinessResponse:
		service := p.businessOperations[msg.Operation]
		if service == "" || msg.RequestId == 0 || name == "" {
			return gnet.Close
		}
		srcRole, dstRole = "game", service
		if msg.Cmd == pb.InternalBusinessResponse {
			srcRole, dstRole = service, "game"
		}
	case pb.InternalCloseClient, pb.InternalRouteFailure:
		srcRole, dstRole = "game", "gate"
	default:
		return gnet.Close
	}
	if p.routingRole(name) != srcRole || p.routingRole(msg.Dst) != dstRole {
		return gnet.Close
	}
	p.mu.RLock()
	active := p.ServiceConnections[name] == c
	dst := p.ServiceConnections[msg.Dst]
	p.mu.RUnlock()
	if !active {
		return gnet.Close
	}
	// 以当前有效连接绑定的服务名作为来源，不使用对端填写的 Src。
	msg.Src = name
	msg.GameProcessId = nil
	if msg.Cmd == pb.InternalProfileRequest {
		msg.GameProcessId = identity.gameProcessID
	}
	correlated := (msg.Cmd == pb.InternalProxyToGame || msg.Cmd == pb.InternalAuthRequest ||
		msg.Cmd == pb.InternalProfileRequest || msg.Cmd == pb.InternalBusinessRequest) && msg.RequestId != 0
	if correlated && msg.AdmissionExpired() {
		p.Observe(msg, "proxy_route", "deadline", started)
		return rejectRoute(c, msg, pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED)
	}
	if dst == nil {
		p.Observe(msg, "proxy_route", "target_disconnected", started)
		if correlated {
			return rejectRoute(c, msg, pb.RouteStatus_ROUTE_UNAVAILABLE)
		}
		lib.SugarLogger.Warnf("ServiceProxy target not connected: %s", msg.Dst)
		return gnet.None
	}
	// 停机与入队使用同一把锁，确保排空后没有新的转发帧进入队列。
	p.mu.RLock()
	if p.Draining() {
		p.mu.RUnlock()
		p.Observe(msg, "proxy_route", "draining", started)
		if correlated {
			return rejectRoute(c, msg, pb.RouteStatus_ROUTE_UNAVAILABLE)
		}
		return gnet.None
	}
	select {
	case p.forward <- routedMessage{conn: dst, msg: msg}:
		p.mu.RUnlock()
		if msg.RequestId != 0 {
			p.Observe(msg, "proxy_route", "queued", started)
		}
		return gnet.None
	default:
		p.mu.RUnlock()
		p.Observe(msg, "proxy_route", "overloaded", started)
		if correlated {
			return rejectRoute(c, msg, pb.RouteStatus_ROUTE_OVERLOADED)
		}
		lib.SugarLogger.Warnf("ServiceProxy queue full; closing %s", name)
		return gnet.Close
	}
}

func rejectRoute(c proxyConn, request *pb.ProtoInternal, status pb.RouteStatus) gnet.Action {
	// 对端停止读取时，限制待发送的拒绝响应，避免缓冲区无限增长。
	if c.OutboundBuffered() >= lib.MaxReceiveBufCap {
		return gnet.Close
	}
	if err := writeProxyMessage(c, pb.RouteFailure(request, status)); err != nil {
		lib.LogIfError(err, "Proxy route failure response")
		return gnet.Close
	}
	return gnet.None
}

// 在连接的事件循环中调用，保证写出顺序。
func writeProxyControl(c proxyConn, cmd int32, dst string, seq uint64) error {
	return writeProxyMessage(c, &pb.ProtoInternal{Cmd: cmd, Dst: dst, SessionId: seq})
}

func writeProxyMessage(c proxyConn, msg *pb.ProtoInternal) error {
	packet, err := codec.EncodeMessage(msg)
	if err != nil {
		return err
	}
	n, err := c.Write(packet)
	if err == nil && n != len(packet) {
		return io.ErrShortWrite
	}
	return err
}

func (p *ServiceProxy) OnClose(c gnet.Conn, _ error) gnet.Action {
	p.unbind(c)
	return gnet.None
}

func (p *ServiceProxy) unbind(c proxyConn) {
	identity, _ := c.Context().(proxyIdentity)
	name := identity.name
	p.mu.Lock()
	if p.ServiceConnections[name] == c {
		delete(p.ServiceConnections, name)
		lib.SugarLogger.Infof("Proxy unbound service %s", name)
	}
	p.mu.Unlock()
}

func (p *ServiceProxy) Stop() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.ServerCommon.Stop()
		p.mu.Unlock()
		p.registration.Stop()
		if p.done != nil {
			<-p.done
		}
		lib.LogIfError(p.listener.Stop(), "ServiceProxy stop listener")
		p.tlsListener.stop()
	})
}

func (p *ServiceProxy) Ready() bool {
	return !p.Draining() && (p.listener.Ready() || p.tlsListener.ready.Load()) && p.registration.Current()
}

func (p *ServiceProxy) QueueDepth() int { return len(p.forward) }

func (p *ServiceProxy) ConnectionCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.ServiceConnections)
}

func (p *ServiceProxy) Run() {
	defer close(p.done)
	for {
		select {
		case route := <-p.forward:
			p.writeRoute(route)
		case <-p.CloseChan:
			for {
				select {
				case route := <-p.forward:
					p.writeRoute(route)
				default:
					return
				}
			}
		}
	}
}

func (p *ServiceProxy) writeRoute(route routedMessage) {
	started := time.Now()
	packet, err := codec.EncodeMessage(route.msg)
	if err == nil {
		err = route.conn.AsyncWrite(packet, nil)
	}
	if err != nil {
		p.Observe(route.msg, "proxy_write", "send_error", started)
	}
	lib.LogIfError(err, "ServiceProxy forward error")
}

func (p *ServiceProxy) LoadConfig(path string) error {
	return p.ServerCommon.LoadConfig(path)
}

func serviceTypeFromName(name string) string {
	switch {
	case strings.HasPrefix(name, "dbserver_") && len(name) > len("dbserver_"):
		return "dbserver"
	case strings.HasPrefix(name, "login_") && len(name) > len("login_"):
		return "login"
	case strings.HasPrefix(name, "game_") && len(name) > len("game_"):
		return "game"
	case strings.HasPrefix(name, "gate_") && len(name) > len("gate_"):
		return "gate"
	case strings.HasPrefix(name, "proxy"):
		return "proxy"
	default:
		return ""
	}
}
