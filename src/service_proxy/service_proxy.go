package service_proxy

import (
	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"context"
	"errors"
	gnet "github.com/panjf2000/gnet/v2"
	client "go.etcd.io/etcd/client/v3"
	"strings"
	"sync"
	"time"
)

// 代理服务，主要用于服务注册与发现, 消息分发
type ServiceProxy struct {
	ProcessId int        // 进程ID ， 单机调试时用来标志每一个服务
	info      ServerInfo // 服务端信息
	*service_common.ServerCommon
	Servers map[string]*ServerInfo
	Agent   *EtcdAgent
	gnet.BuiltinEventEngine
	// ServiceConnections 保存已经通过 InternalProxySync 握手的服务连接。
	// key 使用 serviceName，例如 game_1、gate_1。
	ServiceConnections map[string]gnet.Conn
	forward            chan routedMessage
	mu                 sync.RWMutex
	stopOnce           sync.Once
	listener           service_common.Listener
}

type routedMessage struct {
	conn gnet.Conn
	msg  *pb.ProtoInternal
}

type EtcdAgent struct {
	Proxy *ServiceProxy
	// RegisteredSvr 接收需要写入 etcd 的服务信息。
	RegisteredSvr chan ServerInfo
	// QueryChan 使用 serviceName 查询 services/{serviceName}，不再按 id 查询。
	QueryChan chan string
	Client    *client.Client
	ticker    time.Ticker
	CloseChan chan bool
}

func NewEtcdAgent() *EtcdAgent {
	return &EtcdAgent{
		RegisteredSvr: make(chan ServerInfo, 100),
		QueryChan:     make(chan string, 100),
		ticker:        *time.NewTicker(20 * time.Second),
		CloseChan:     make(chan bool, 1),
	}
}

func (c *EtcdAgent) Start(endpoint string) error {
	if endpoint == "" {
		endpoint = "127.0.0.1:2379"
	}
	cli, err := client.New(client.Config{
		Endpoints:   []string{service_common.NormalizeEtcdEndpoint(endpoint)},
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		return err
	}
	c.Client = cli
	return nil
}

func NewServiceProxy(_name string, id int) *ServiceProxy {
	return &ServiceProxy{
		ProcessId:          0, // 自己的ProcessId为0
		info:               NewServerInfo(int32(id), lib.GetLocalIP(lib.IPv4), _name, "proxy", 0),
		ServerCommon:       service_common.NewServerCommon(_name, id),
		Servers:            make(map[string]*ServerInfo, 1),
		Agent:              NewEtcdAgent(),
		forward:            make(chan routedMessage, lib.MaxMessageCount),
		ServiceConnections: make(map[string]gnet.Conn, lib.MaxGameServerCount),
	}
}

func (c *EtcdAgent) GetServerInfo(name string) *ServerInfo {
	if c.Client == nil {
		return nil
	}
	resp, err := c.Client.Get(context.TODO(), service_common.ServiceKey(name))
	if lib.LogErrorAndReturn(err, "Etcd Agent GetServerInfo") {
		return nil
	}
	if len(resp.Kvs) == 0 {
		return nil
	}
	serverInfo := &ServerInfo{}
	for _, v := range resp.Kvs {
		decoded, err := service_common.UnmarshalServerInfo(string(v.Value))
		if err != nil {
			lib.LogIfError(err, "Etcd Agent decode ServerInfo")
			return nil
		}
		*serverInfo = *decoded
	}
	return serverInfo
}

func makeServerInfo(value string) *ServerInfo {
	if info, err := service_common.UnmarshalServerInfo(value); err == nil {
		return info
	}
	return nil
}

func buildServerInfoString(s *ServerInfo) (string, error) {
	return service_common.MarshalServerInfo(s)
}

func (c *EtcdAgent) run(s *ServerInfo) {
	for {
		select {
		case registered := <-c.RegisteredSvr:
			go func() {
				if c.Client == nil {
					return
				}
				value, err := buildServerInfoString(&registered)
				if err != nil {
					lib.LogIfError(err, "encode server info error")
					return
				}
				_, err = c.Client.Put(context.TODO(), service_common.ServiceKey(registered.Name), value)
				lib.LogIfError(err, "Register server error")
			}()
		case serviceName := <-c.QueryChan:
			go func() {
				// 查询路径统一为 services/{serviceName}，和注册路径保持一致。
				key := service_common.ServiceKey(serviceName)
				if c.Client == nil {
					return
				}
				resp, err := c.Client.Get(context.Background(), key)
				lib.LogIfError(err, "server not registered")
				if err != nil || len(resp.Kvs) == 0 {
					return
				}
				// TODO 查询结果返回 处理相应的数据 到这里说明查到了注册的服务
				value := resp.Kvs[0]
				// TODO parse value and return
				lib.SugarLogger.Debugf("serverinfo is %+v", value)
			}()
		case <-c.ticker.C:
			go c.Proxy.HeartBeat()
		case <-c.CloseChan:
			c.ticker.Stop()
			if c.Client != nil {
				c.Client.Close()
			}
			return
		}
	}
}

func (p *ServiceProxy) Start() (err error) {
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	if err = p.ServerCommon.Start(); err != nil {
		return err
	}
	p.Agent.Proxy = p
	if err = p.Agent.Start(config.EtcdUrl); err != nil {
		return err
	}
	// Proxy 自己也注册到 etcd，方便其他服务发现代理入口。
	p.AddrServer(&p.info)
	go p.Run()
	return p.listener.Start(p, config.ProxyAddr, gnet.WithMulticore(true))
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

func (p *ServiceProxy) handleFrame(frame []byte, c gnet.Conn) gnet.Action {
	msg := &pb.ProtoInternal{}
	if err := codec.Unmarshal(frame, msg); err != nil {
		lib.LogIfError(err, "ServiceProxy unmarshal message error")
		return gnet.Close
	}
	name, _ := c.Context().(string)
	if msg.Cmd == pb.InternalProxySync {
		role := serviceTypeFromName(msg.Dst)
		if name != "" || (role != "gate" && role != "game") {
			return gnet.Close
		}
		// 同连接按收帧顺序完成握手，再处理业务帧。
		c.SetContext(msg.Dst)
		p.mu.Lock()
		p.ServiceConnections[msg.Dst] = c
		p.mu.Unlock()
		lib.SugarLogger.Infof("Proxy bound service %s", msg.Dst)
		return gnet.None
	}

	var srcRole, dstRole string
	switch msg.Cmd {
	case pb.InternalGateToProxy:
		srcRole, dstRole, msg.Cmd = "gate", "game", pb.InternalProxyToGame
	case pb.InternalGameToProxy:
		srcRole, dstRole, msg.Cmd = "game", "gate", pb.InternalProxyToGate
	default:
		return gnet.Close
	}
	if serviceTypeFromName(name) != srcRole || serviceTypeFromName(msg.Dst) != dstRole {
		return gnet.Close
	}
	p.mu.RLock()
	active := p.ServiceConnections[name] == c
	dst := p.ServiceConnections[msg.Dst]
	p.mu.RUnlock()
	if !active {
		return gnet.Close
	}
	if dst == nil {
		lib.SugarLogger.Warnf("ServiceProxy target not connected: %s", msg.Dst)
		return gnet.None
	}
	// 来源只取当前有效的连接绑定，不使用对端填写的 Src。
	msg.Src = name
	select {
	case p.forward <- routedMessage{conn: dst, msg: msg}:
		return gnet.None
	default:
		lib.SugarLogger.Warnf("ServiceProxy queue full; closing %s", name)
		return gnet.Close
	}
}

func (p *ServiceProxy) OnClose(c gnet.Conn, _ error) gnet.Action {
	name, _ := c.Context().(string)
	p.mu.Lock()
	if p.ServiceConnections[name] == c {
		delete(p.ServiceConnections, name)
		lib.SugarLogger.Infof("Proxy unbound service %s", name)
	}
	p.mu.Unlock()
	return gnet.None
}

func (p *ServiceProxy) Stop() {
	p.stopOnce.Do(func() {
		p.ServerCommon.Stop()
		lib.LogIfError(p.listener.Stop(), "ServiceProxy stop listener")
		if p.Agent != nil && p.Agent.CloseChan != nil {
			select {
			case p.Agent.CloseChan <- true:
			default:
			}
		}
	})
}

func (p *ServiceProxy) Run() {
	go p.Agent.run(&p.info)
	for {
		select {
		case route := <-p.forward:
			packet, err := codec.EncodeMessage(route.msg)
			if err == nil {
				err = route.conn.AsyncWrite(packet, nil)
			}
			lib.LogIfError(err, "ServiceProxy forward error")
		case <-p.CloseChan:
			p.Stop()
			return
		}
	}
}

func (p *ServiceProxy) LoadConfig(path string) error {
	return p.ServerCommon.LoadConfig(path)
}

func (p *ServiceProxy) AddrServer(s *ServerInfo) {
	// 如果proxy服务的etcd client不存在，直接退出
	if p.Agent == nil {
		err := errors.New("no etcd agent exist")
		lib.FatalOnError(err, "Register new service")
	}
	// 同时写入 etcd 和本地表；本地表供当前 Proxy 立即路由使用。
	p.Agent.RegisteredSvr <- *s
	p.mu.Lock()
	p.Servers[s.Name] = s
	p.mu.Unlock()
}

func (s *ServiceProxy) HeartBeat() {
	// 心跳阶段先刷新当前服务 JSON，不引入 lease 续约复杂逻辑。
	key := service_common.ServiceKey(s.info.Name)
	if s.Agent == nil || s.Agent.Client == nil {
		return
	}
	value, err := buildServerInfoString(&s.info)
	if err != nil {
		lib.LogIfError(err, "Proxy encode heartbeat info error")
		return
	}
	_, err = s.Agent.Client.Put(context.Background(), key, value)
	lib.LogIfError(err, "Error update workerInfo")
}

type ServerInfo = service_common.ServerInfo

func NewServerInfo(id int32, ip string, name string, serviceType string, port int32) ServerInfo {
	return service_common.NewServerInfo(id, name, serviceType, ip, port)
}

func serviceTypeFromName(name string) string {
	switch {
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
