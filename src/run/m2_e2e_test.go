//go:build unix

package run_test

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

// 每次重启使用独立的日志文件，避免把旧进程的日志误判为新进程已就绪。
func TestM2CLI(t *testing.T) {
	for _, scenario := range []string{"proxy_restart", "game_restart", "stop_without_proxy"} {
		t.Run(scenario, func(t *testing.T) {
			env := newCLIEnvironment(t)
			proxy := env.startService(t, "proxy", "proxy_initial")
			proxy.waitLog(t, "service proxy_1 started")
			game := env.startService(t, "game", "game_initial")
			gate := env.startService(t, "gate", "gate_initial")
			proxy.waitLog(t, "Proxy bound service game_1")
			proxy.waitLog(t, "Proxy bound service gate_1")
			game.waitLog(t, "service game_1 started")
			gate.waitLog(t, "service gate_1 started")

			clients := make([]net.Conn, 2)
			for i := range clients {
				c, err := net.DialTimeout("tcp", env.gateAddr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				clients[i] = c
			}
			checkSessions(t, clients, 42)

			switch scenario {
			case "proxy_restart":
				gameOffset, gateOffset := logOffset(t, game), logOffset(t, gate)
				proxy.stop(t, false)
				proxy = env.startService(t, "proxy", "proxy_restarted")
				proxy.waitLog(t, "service proxy_1 started")
				proxy.waitLog(t, "Proxy bound service game_1")
				proxy.waitLog(t, "Proxy bound service gate_1")
				// Proxy 的绑定日志不能证明 Gate 和 Game 已收到确认并可以发送。
				waitLogAfter(t, game, gameOffset, "Proxy link ready for game_1")
				waitLogAfter(t, gate, gateOffset, "Proxy link ready for gate_1")
			case "game_restart":
				game.stop(t, false)
				proxy.waitLog(t, "Proxy unbound service game_1")
				// 只用这个位置之后的日志确认新绑定。
				offset := logOffset(t, proxy)
				game = env.startService(t, "game", "game_restarted")
				waitLogAfter(t, proxy, offset, "Proxy bound service game_1")
				game.waitLog(t, "service game_1 started")
			case "stop_without_proxy":
				proxy.stop(t, false)
				gate.stop(t, false)
				game.stop(t, false)
				env.store.stop(t, true)
				return
			}

			// 复用两个原有客户端连接，用消息内容和序号区分重启前后的请求。
			checkSessions(t, clients, 43)
			gate.stop(t, false)
			game.stop(t, false)
			proxy.stop(t, false)
			env.store.stop(t, true)
		})
	}
}

func logOffset(t *testing.T, p *process) int {
	t.Helper()
	logs, err := os.ReadFile(p.log)
	if err != nil {
		t.Fatal(err)
	}
	return len(logs)
}

func waitLogAfter(t *testing.T, p *process, offset int, line string) {
	t.Helper()
	p.waitReady(t, func() bool {
		logs, _ := os.ReadFile(p.log)
		return len(logs) >= offset && bytes.Contains(logs[offset:], []byte(line))
	})
}

func checkSessions(t *testing.T, clients []net.Conn, seq int32) {
	t.Helper()
	start := make(chan struct{})
	results := make(chan error, len(clients))
	for i, c := range clients {
		go func() {
			<-start
			results <- checkEchoConnection(c, fmt.Sprintf("客户端%d-请求%d", i, seq), seq)
		}()
	}
	close(start)
	for range clients {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}
