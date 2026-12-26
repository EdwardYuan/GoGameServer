// 生成本地验收用的临时登录配置，输出包含密钥和明文令牌。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
)

func main() {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	alice, bob := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	fmt.Printf("Game 配置：\n[auth]\nmode=\"login\"\npublic_key=\"%x\"\n\n", pub)
	fmt.Printf("Login 环境变量：\nGGS_LOGIN_SEED=%x\n", key.Seed())
	fmt.Printf("GGS_LOGIN_ACCOUNTS='{\"alice\":\"%x\",\"bob\":\"%x\"}'\n\n",
		sha256.Sum256([]byte(alice)), sha256.Sum256([]byte(bob)))
	fmt.Printf("客户端令牌：\nalice: %s\nbob: %s\n", alice, bob)
}
