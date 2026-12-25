//go:build unix

package run_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	gamepb "GoGameServer/src/game/pb"
	"GoGameServer/src/protocol"
)

type process struct {
	cmd  *exec.Cmd
	log  string
	done chan struct{}
	err  error
}

func startProcess(t *testing.T, dir, name, bin string, args ...string) *process {
	t.Helper()
	p := &process{
		cmd: exec.Command(bin, args...), log: filepath.Join(dir, name+".log"),
		done: make(chan struct{}),
	}
	p.cmd.Dir = dir
	f, err := os.Create(p.log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p.cmd.Stdout, p.cmd.Stderr = f, f
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.cmd.Process.Kill()
			<-p.done
		}
		if t.Failed() {
			logs, _ := os.ReadFile(p.log)
			t.Logf("%s 日志:\n%s", name, logs)
		}
	})
	return p
}

func (p *process) waitReady(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			t.Fatalf("%s 就绪前退出: %v", p.log, p.err)
		case <-timer.C:
			t.Fatalf("%s 就绪超时", p.log)
		case <-ticker.C:
			if ready() {
				return
			}
		}
	}
}

func (p *process) waitLog(t *testing.T, marker string) {
	t.Helper()
	p.waitReady(t, func() bool {
		logs, _ := os.ReadFile(p.log)
		return bytes.Contains(logs, []byte(marker))
	})
}

func (p *process) stop(t *testing.T, allowSignalExit bool) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
		if p.err != nil {
			// etcd 清理完成后会重新发送收到的信号，CLI 服务则必须正常返回。
			if err, ok := p.err.(*exec.ExitError); allowSignalExit && ok {
				if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signal() == syscall.SIGTERM {
					return
				}
			}
			t.Fatalf("%s 非正常退出: %v", p.log, p.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("%s 退出超时", p.log)
	}
}

func loopbackAddresses(t *testing.T, count int) []string {
	t.Helper()
	addrs := make([]string, 0, count)
	for range count {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		addrs = append(addrs, ln.Addr().String())
	}
	return addrs
}

type cliEnvironment struct {
	dir, bin, config, proxyAddr, gateAddr, etcdURL string
	etcdBin, peerURL                               string
	store                                          *process
}

func (e *cliEnvironment) startStore(t *testing.T, label string) *process {
	t.Helper()
	store := startProcess(t, e.dir, label, e.etcdBin, "--data-dir", filepath.Join(e.dir, "etcd"),
		"--listen-client-urls", e.etcdURL, "--advertise-client-urls", e.etcdURL,
		"--listen-peer-urls", e.peerURL, "--initial-advertise-peer-urls", e.peerURL,
		"--initial-cluster", "default="+e.peerURL)
	store.waitLog(t, "ready to serve client requests")
	return store
}

func (e *cliEnvironment) startService(t *testing.T, role, label string) *process {
	t.Helper()
	return startProcess(t, e.dir, label, e.bin, "--config", e.config, "--cpuprofile=", "run", role, "1")
}

func newCLIEnvironment(t *testing.T) *cliEnvironment {
	t.Helper()
	if os.Getenv("GOGAMESERVER_M1_E2E") != "1" {
		t.Skip("设置 GOGAMESERVER_M1_E2E=1 并把 etcd 加入 PATH 以运行真实进程验收")
	}
	etcd, err := exec.LookPath("etcd")
	if err != nil {
		t.Fatal(err)
	}
	etcd, err = filepath.Abs(etcd)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "GoGameServer")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../main").CombinedOutput(); err != nil {
		t.Fatalf("构建 CLI: %v\n%s", err, out)
	}
	addrs := loopbackAddresses(t, 4)
	clientURL, peerURL := "http://"+addrs[0], "http://"+addrs[1]
	proxyAddr, gateAddr := addrs[2], addrs[3]
	proxyHost, proxyPort, _ := net.SplitHostPort(proxyAddr)
	host, port, _ := net.SplitHostPort(gateAddr)
	config := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(config, fmt.Appendf(nil, `
[etcd]
endpoints = %q
[proxy]
addr = %q
port = %q
[gamegate]
addr = %q
port = %q
[gameserver]
addr = "127.0.0.1"
port = "0"
`, addrs[0], proxyHost, proxyPort, host, port), 0600); err != nil {
		t.Fatal(err)
	}

	env := &cliEnvironment{dir: dir, bin: bin, config: config, proxyAddr: proxyAddr, gateAddr: gateAddr,
		etcdBin: etcd, etcdURL: clientURL, peerURL: peerURL}
	env.store = env.startStore(t, "etcd")
	return env
}

func TestM1CLI(t *testing.T) {
	env := newCLIEnvironment(t)
	dir, bin, config := env.dir, env.bin, env.config
	proxyAddr, gateAddr, store := env.proxyAddr, env.gateAddr, env.store
	startService := func(name string) *process {
		return env.startService(t, name, name)
	}
	proxy := startService("proxy")
	proxy.waitLog(t, "service proxy_1 started")
	game := startService("game")
	gate := startService("gate")
	proxy.waitLog(t, "Proxy bound service game_1")
	proxy.waitLog(t, "Proxy bound service gate_1")
	gate.waitLog(t, "service gate_1 started")

	const seq = 42
	names := []string{"客户端甲", "客户端乙"}
	start := make(chan struct{})
	results := make(chan error, len(names))
	for _, name := range names {
		go func(name string) {
			<-start
			results <- checkEcho(gateAddr, name, seq)
		}(name)
	}
	close(start)
	for range names {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	gate.stop(t, false)
	game.stop(t, false)
	proxy.stop(t, false)

	failedGate := startProcess(t, dir, "gate_without_proxy", bin,
		"--config", config, "--cpuprofile=", "run", "gate", "1")
	select {
	case <-failedGate.done:
		logs, err := os.ReadFile(failedGate.log)
		if err != nil || failedGate.err == nil || !bytes.Contains(logs, []byte("启动 gate_1: 连接 Proxy")) {
			t.Fatalf("缺少 Proxy 时 Gate 应明确启动失败，退出状态: %v，日志: %s", failedGate.err, logs)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("缺少 Proxy 时 Gate 启动未按时失败")
	}
	for _, addr := range []string{gateAddr, proxyAddr} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("退出后端口应可复用: %v", err)
		}
		ln.Close()
	}
	store.stop(t, true)
}

func checkEcho(addr, name string, seq int32) error {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	return checkEchoConnection(c, name, seq)
}

func checkEchoConnection(c net.Conn, name string, seq int32) error {
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	data, err := protocol.NewMessageProto(seq, &gamepb.Person{Name: name}).Encode()
	if err != nil {
		return err
	}
	wire, err := protocol.EncodeTCPFrame(data)
	if err != nil {
		return err
	}
	if _, err := c.Write(wire); err != nil {
		return err
	}
	reply := make([]byte, len(wire))
	if _, err := io.ReadFull(c, reply); err != nil {
		return fmt.Errorf("%s 读取回包: %w", name, err)
	}
	if !bytes.Equal(reply, wire) {
		return fmt.Errorf("%s 收到不同内容、类型或 Seq 的回包", name)
	}
	return nil
}
