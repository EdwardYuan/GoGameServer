package service_login

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"

	"google.golang.org/protobuf/proto"
)

// Server 仅持有令牌摘要和签名密钥，不维护玩家的在线状态。
type Server struct {
	*service_common.ServerCommon                              // 服务器通用
	key                          ed25519.PrivateKey           // 私钥
	accounts                     map[[sha256.Size]byte]string // 账户
	link                         *service_common.ProxyLink    // 代理链接
	registration                 *service_common.Registration // 注册
	queue                        chan authJob                 // 队列
	workers                      sync.WaitGroup               // 工作线程
	stop                         sync.Once                    // 停止
	admission                    sync.Mutex                   // 准入
}

type authJob struct {
	msg     *pb.ProtoInternal            // 消息
	send    func([]byte) error           // 发送
	server  *service_common.ServerCommon // 服务器通用
	started time.Time                    // 开始时间
}

func NewServer(name string, id int) *Server {
	s := &Server{ServerCommon: service_common.NewServerCommon(name, id), queue: make(chan authJob, 128)}
	s.link = service_common.NewProxyLink(name, s.receive)
	return s
}

func (s *Server) loadCredentials() error {
	seed, err := hex.DecodeString(os.Getenv("GGS_LOGIN_SEED"))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("GGS_LOGIN_SEED 必须是 32 字节的十六进制种子")
	}
	s.key = ed25519.NewKeyFromSeed(seed)
	var entries map[string]string
	if json.Unmarshal([]byte(os.Getenv("GGS_LOGIN_ACCOUNTS")), &entries) != nil || len(entries) == 0 {
		return errors.New("GGS_LOGIN_ACCOUNTS 必须配置玩家 ID 和令牌摘要")
	}
	s.accounts = make(map[[sha256.Size]byte]string, len(entries))
	for player, digest := range entries {
		raw, err := hex.DecodeString(digest)
		if err != nil || len(raw) != sha256.Size || strings.TrimSpace(player) == "" || len(player) > 128 {
			return errors.New("玩家 ID 或令牌摘要无效")
		}
		hash := [sha256.Size]byte(raw)
		if _, exists := s.accounts[hash]; exists {
			return errors.New("多个账号不能共享令牌")
		}
		s.accounts[hash] = player
	}
	return nil
}

func (s *Server) Start() (err error) {
	defer func() {
		if err != nil {
			s.Stop()
		}
	}()
	if err = s.ServerCommon.Start(); err != nil {
		return err
	}
	if err = codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	if err = s.loadCredentials(); err != nil {
		return err
	}
	s.workers.Go(s.Run)
	if err = s.link.Start(config.ProxyAddr); err != nil {
		return err
	}
	info := service_common.NewServerInfo(int32(s.Id), s.Name, "login", "", 0)
	s.registration, err = service_common.RegisterService(config.EtcdUrl, info)
	return err
}

func (s *Server) Stop() {
	s.stop.Do(func() {
		s.ServerCommon.Stop()
		s.admission.Lock()
		close(s.queue)
		s.admission.Unlock()
		s.registration.Stop()
		s.workers.Wait()
		s.link.FlushAndStop()
	})
}

func (s *Server) Ready() bool {
	return !s.Draining() && s.registration.Current() && s.link.Ready()
}

func (s *Server) QueueDepth() int { return len(s.queue) }

func (s *Server) receive(msg *pb.ProtoInternal, send func([]byte) error) {
	if msg.Cmd != pb.InternalAuthRequest || msg.Dst != s.Name || msg.RequestId == 0 {
		return
	}
	job := authJob{msg: msg, send: send, server: s.ServerCommon, started: time.Now()}
	s.admission.Lock()
	defer s.admission.Unlock()
	if s.Draining() {
		job.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil, false)
		return
	}
	select {
	case s.queue <- job:
	default:
		job.reply(pb.RouteStatus_ROUTE_OVERLOADED, nil, false)
	}
}

func (s *Server) Run() {
	for job := range s.queue {
		if job.msg.AdmissionExpired() {
			job.reply(pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, nil, false)
			continue
		}
		data, denied, err := s.issue(job.msg, time.Now())
		if err != nil {
			job.reply(pb.RouteStatus_ROUTE_UNAVAILABLE, nil, false)
			continue
		}
		job.reply(pb.RouteStatus_ROUTE_OK, data, denied)
	}
}

func (s *Server) issue(msg *pb.ProtoInternal, now time.Time) ([]byte, bool, error) {
	var request pb.AuthRequest
	if proto.Unmarshal(msg.Data, &request) != nil || len(request.Nonce) != 32 || len(request.Credential) > 512 {
		return nil, false, errors.New("认证请求格式错误")
	}
	player, ok := s.accounts[sha256.Sum256([]byte(request.Credential))]
	if len(request.Credential) < 32 {
		player, ok = "", false
	}
	// 拒绝结果也签名，避免把伪造响应当作凭证无效。
	claims, err := proto.Marshal(&pb.AuthClaims{
		Game: msg.Src, Nonce: request.Nonce, PlayerId: player, Denied: !ok,
		ExpiresUnixMilli: now.Add(10 * time.Second).UnixMilli(),
	})
	if err != nil {
		return nil, false, err
	}
	data, err := proto.Marshal(&pb.AuthTicket{Claims: claims, Signature: ed25519.Sign(s.key, claims)})
	return data, !ok, err
}

func (j authJob) reply(status pb.RouteStatus, data []byte, denied bool) {
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{
		Cmd: pb.InternalAuthResponse, Dst: j.msg.Src, RequestId: j.msg.RequestId, Status: status, Data: data,
		OriginGate: j.msg.OriginGate, OriginRequestId: j.msg.OriginRequestId,
	})
	if err == nil {
		err = j.send(packet)
	}
	outcome := service_common.RouteOutcome(status)
	if denied {
		outcome = "denied"
	}
	if err != nil {
		outcome = "send_error"
	}
	j.server.Observe(j.msg, "login_auth", outcome, j.started)
	lib.LogIfError(err, "Login 发送认证结果失败")
}
