package service_login

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"GoGameServer/src/pb"
	"google.golang.org/protobuf/proto"
)

func TestSignedAuthentication(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	token := rand.Text() + rand.Text()
	digest := sha256.Sum256([]byte(token))
	t.Setenv("GGS_LOGIN_SEED", fmt.Sprintf("%x", key.Seed()))
	t.Setenv("GGS_LOGIN_ACCOUNTS", fmt.Sprintf(`{"alice":"%x"}`, digest))
	s := &Server{}
	if err := s.loadCredentials(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	nonce := make([]byte, 32)
	rand.Read(nonce)
	for _, tc := range []struct {
		credential, player string
	}{
		{token, "alice"},
		{rand.Text() + rand.Text(), ""},
		{"local-alice", ""},
	} {
		data, err := proto.Marshal(&pb.AuthRequest{Credential: tc.credential, Nonce: nonce})
		if err != nil {
			t.Fatal(err)
		}
		raw, denied, err := s.issue(&pb.ProtoInternal{Src: "game_7", Data: data}, now)
		if err != nil {
			t.Fatal(err)
		}
		var ticket pb.AuthTicket
		if proto.Unmarshal(raw, &ticket) != nil || !ed25519.Verify(pub, ticket.Claims, ticket.Signature) {
			t.Fatal("票据验签失败")
		}
		var claims pb.AuthClaims
		if proto.Unmarshal(ticket.Claims, &claims) != nil || claims.PlayerId != tc.player ||
			denied != (tc.player == "") || claims.Denied != denied || claims.Game != "game_7" || !bytes.Equal(claims.Nonce, nonce) ||
			claims.ExpiresUnixMilli != now.Add(10*time.Second).UnixMilli() {
			t.Fatal("票据内容错误")
		}
	}
	t.Setenv("GGS_LOGIN_ACCOUNTS", fmt.Sprintf(`{"alice":"%x","bob":"%x"}`, digest, digest))
	if err := s.loadCredentials(); err == nil {
		t.Fatal("不应允许两个玩家共用令牌")
	}
}
