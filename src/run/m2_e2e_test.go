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

// Each restart gets a distinct log file, so readiness cannot match an old process.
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
				proxy.stop(t, false)
				proxy = env.startService(t, "proxy", "proxy_restarted")
				proxy.waitLog(t, "service proxy_1 started")
				proxy.waitLog(t, "Proxy bound service game_1")
				proxy.waitLog(t, "Proxy bound service gate_1")
			case "game_restart":
				game.stop(t, false)
				proxy.waitLog(t, "Proxy unbound service game_1")
				// Only events after this checkpoint can prove the new binding.
				logs, err := os.ReadFile(proxy.log)
				if err != nil {
					t.Fatal(err)
				}
				offset := len(logs)
				game = env.startService(t, "game", "game_restarted")
				proxy.waitReady(t, func() bool {
					logs, _ := os.ReadFile(proxy.log)
					return len(logs) >= offset && bytes.Contains(logs[offset:], []byte("Proxy bound service game_1"))
				})
				game.waitLog(t, "service game_1 started")
			case "stop_without_proxy":
				proxy.stop(t, false)
				gate.stop(t, false)
				game.stop(t, false)
				env.store.stop(t, true)
				return
			}

			// Reuse both original client sockets and distinguish this request
			// from the pre-restart request by both payload and sequence.
			checkSessions(t, clients, 43)
			gate.stop(t, false)
			game.stop(t, false)
			proxy.stop(t, false)
			env.store.stop(t, true)
		})
	}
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
