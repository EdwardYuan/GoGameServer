package service_game

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"google.golang.org/protobuf/proto"
)

var (
	ErrInvalidCredentials = errors.New("凭证无效")
	errAuthUnavailable    = errors.New("认证服务不可用")
	errInvalidTicket      = errors.New("票据无效或已过期")
)

type loginClient struct {
	game, target string
	key          ed25519.PublicKey
	directory    service_common.Directory
	send         func([]byte) error
	next         atomic.Uint64
	calls        sync.Map
}

type pendingCall struct {
	login string
	reply chan *pb.ProtoInternal
}

func (gs *GameServer) configureLogin() error {
	switch config.AuthMode {
	case "":
		if config.LoginTarget != "" || config.LoginPublicKey != "" {
			return errors.New("配置 Login 时必须指定 auth.mode")
		}
		return nil
	case "demo":
		return nil
	case "login":
	default:
		return errors.New("auth.mode 必须是 demo 或 login")
	}
	if gs.sessions == nil {
		return errors.New("启用 Login 前必须配置玩家会话")
	}
	key, err := hex.DecodeString(config.LoginPublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("auth.public_key 必须是 32 字节的十六进制公钥")
	}
	c := &loginClient{game: gs.Name, target: config.LoginTarget, key: key, send: gs.proxy.Send}
	if err := c.directory.Start(config.EtcdUrl); err != nil {
		return err
	}
	gs.loginService = c
	gs.sessions.verify = c.verify
	return nil
}

// receive 在网络读循环中只关联响应；验签由发起调用的协程完成。
func (c *loginClient) receive(msg *pb.ProtoInternal) {
	entry, ok := c.calls.Load(msg.RequestId)
	if !ok {
		return
	}
	call := entry.(*pendingCall)
	if msg.Dst != c.game || msg.Src != call.login {
		return
	}
	select {
	case call.reply <- msg:
	default:
	}
}

func (c *loginClient) verify(ctx context.Context, credential string) (string, error) {
	login := c.directory.Candidate("login", c.target)
	if login == "" {
		return "", errAuthUnavailable
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	data, err := proto.Marshal(&pb.AuthRequest{Credential: credential, Nonce: nonce})
	if err != nil {
		return "", err
	}
	id := c.next.Add(1)
	deadline, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return "", context.DeadlineExceeded
	}
	packet, err := codec.EncodeMessage(&pb.ProtoInternal{
		Cmd: pb.InternalAuthRequest, Dst: login, RequestId: id, DeadlineUnixMilli: deadline.UnixMilli(), Data: data,
	})
	if err != nil {
		return "", err
	}
	call := &pendingCall{login: login, reply: make(chan *pb.ProtoInternal, 1)}
	c.calls.Store(id, call)
	defer c.calls.Delete(id)
	if err := c.send(packet); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case reply := <-call.reply:
		if reply.Status == pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED {
			return "", context.DeadlineExceeded
		}
		if reply.Cmd != pb.InternalAuthResponse || reply.Status != pb.RouteStatus_ROUTE_OK {
			return "", errAuthUnavailable
		}
		// 票据必须覆盖本次登录的整个提交窗口。
		return c.checkTicket(reply.Data, nonce, deadline)
	}
}

func (c *loginClient) checkTicket(data, nonce []byte, now time.Time) (string, error) {
	var ticket pb.AuthTicket
	if proto.Unmarshal(data, &ticket) != nil || !ed25519.Verify(c.key, ticket.Claims, ticket.Signature) {
		return "", errInvalidTicket
	}
	var claims pb.AuthClaims
	if proto.Unmarshal(ticket.Claims, &claims) != nil || claims.Game != c.game || !bytes.Equal(claims.Nonce, nonce) ||
		claims.ExpiresUnixMilli <= now.UnixMilli() || claims.ExpiresUnixMilli > now.Add(15*time.Second).UnixMilli() {
		return "", errInvalidTicket
	}
	if claims.Denied {
		return "", ErrInvalidCredentials
	}
	if claims.PlayerId == "" || len(claims.PlayerId) > 128 {
		return "", errInvalidTicket
	}
	return claims.PlayerId, nil
}
