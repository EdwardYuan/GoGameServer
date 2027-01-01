package service_game

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"GoGameServer/src/config"
	"GoGameServer/src/pb"

	"google.golang.org/protobuf/proto"
)

var (
	ErrInvalidCredentials = errors.New("凭证无效")
	errAuthUnavailable    = errors.New("认证服务不可用")
	errInvalidTicket      = errors.New("票据无效或已过期")
)

type loginClient struct {
	game, target string            // 游戏名称和目标
	key          ed25519.PublicKey // 公钥
	rpc          *serviceRPC       // RPC 客户端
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
	c := &loginClient{game: gs.Name, target: config.LoginTarget, key: key, rpc: &gs.rpc}
	gs.loginService = c
	gs.sessions.verify = c.verify
	return nil
}

func (c *loginClient) verify(ctx context.Context, credential string) (string, error) {
	login := c.rpc.directory.Candidate("login", c.target)
	if login == "" {
		return "", errAuthUnavailable
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	data, err := proto.Marshal(&pb.AuthRequest{Credential: credential, Nonce: nonce})
	if err != nil {
		return "", err
	}
	deadline, _ := ctx.Deadline()
	data, err = c.rpc.call(ctx, login, pb.InternalAuthRequest, pb.InternalAuthResponse, data, false)
	if err != nil {
		return "", err
	}
	// 票据必须覆盖本次认证的整个提交窗口。
	return c.checkTicket(data, nonce, deadline)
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
