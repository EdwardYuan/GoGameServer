//go:build unix

package run_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"GoGameServer/src/service_common"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestM3CLI(t *testing.T) {
	env := newCLIEnvironment(t)
	version, err := exec.Command(env.etcdBin, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", version)
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{env.etcdURL}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	t.Run("discovery", func(t *testing.T) { testM3Discovery(t, cli) })

	proxyKey := service_common.ServiceKey("proxy_1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = cli.Put(ctx, proxyKey, "legacy")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	expectStartupFailure(t, env.startService(t, "proxy", "proxy_legacy_conflict"), "同名注册已存在")
	if lease, value, found := readRegistration(t, cli, "proxy_1"); !found || lease != 0 || value != "legacy" {
		t.Fatalf("无 lease 的旧记录被更改: lease=%d value=%q found=%t", lease, value, found)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	_, err = cli.Delete(ctx, proxyKey)
	cancel()
	if err != nil {
		t.Fatal(err)
	}

	proxy := env.startService(t, "proxy", "proxy")
	proxy.waitLog(t, "service proxy_1 started")
	gate := env.startService(t, "gate", "gate")
	gate.waitLog(t, "service gate_1 started")
	game := env.startService(t, "game", "game")
	game.waitLog(t, "service game_1 started")
	// The restarted store must outlive this check: the registration checks below
	// use it too. startStore registers process cleanup on this test.
	testM3EtcdOutage(t, env, cli, proxy)
	leases := make(map[string]clientv3.LeaseID)
	for _, role := range []string{"proxy", "gate", "game"} {
		name := role + "_1"
		lease, value, _ := readRegistration(t, cli, name)
		info, err := service_common.UnmarshalServerInfo(value)
		if lease == 0 || err != nil || info.Name != name || info.Type != role {
			t.Fatalf("%s 未正确注册: lease=%d value=%q err=%v", name, lease, value, err)
		}
		switch role {
		case "proxy", "gate":
			want := env.proxyAddr
			if role == "gate" {
				want = env.gateAddr
			}
			if addr := net.JoinHostPort(info.IP, strconv.Itoa(int(info.Port))); addr != want {
				t.Fatalf("%s 公布 %s，期望 %s", name, addr, want)
			}
		case "game":
			if info.Port != 0 {
				t.Fatalf("Game 不应公布监听端口: %+v", info)
			}
		}
		leases[role] = lease
	}

	// 撤销当前 lease 使 KeepAlive 失效；原进程必须恢复注册，而不是重启。
	gameOffset := logOffset(t, game)
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	_, err = cli.Revoke(ctx, leases["game"])
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	waitLogAfter(t, game, gameOffset, "etcd registration recovered for services/game_1")
	recovered, _, _ := readRegistration(t, cli, "game_1")
	if recovered == 0 || recovered == leases["game"] {
		t.Fatalf("Game 恢复后未使用新 lease: %d", recovered)
	}
	if err := game.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(13 * time.Second) // TTL 9s + etcd 过期扫描和调度余量。
	select {
	case <-game.done:
	case <-time.After(3 * time.Second):
		t.Fatal("Game 未按时退出")
	}
	if lease, _, _ := readRegistration(t, cli, "game_1"); lease != recovered {
		t.Fatalf("SIGKILL 后记录应保留到 lease 到期: %d", lease)
	}
	expectStartupFailure(t, env.startService(t, "game", "game_lease_conflict"), "同名注册已存在")
	if lease, _, _ := readRegistration(t, cli, "game_1"); lease != recovered {
		t.Fatalf("同名启动失败不应改变在用 lease: %d", lease)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
expiry:
	for {
		select {
		case <-deadline:
			t.Fatal("SIGKILL 后 lease 未按时过期")
		case <-ticker.C:
			if _, _, found := readRegistration(t, cli, "game_1"); !found {
				break expiry
			}
		}
	}
	game = env.startService(t, "game", "game_after_expiry")
	game.waitLog(t, "service game_1 started")

	for _, service := range []struct {
		name string
		proc *process
	}{{"game_1", game}, {"gate_1", gate}, {"proxy_1", proxy}} {
		lease, _, _ := readRegistration(t, cli, service.name)
		if lease == 0 {
			t.Fatalf("%s 退出前未注册", service.name)
		}
		service.proc.stop(t, false)
		if _, _, found := readRegistration(t, cli, service.name); found {
			t.Fatalf("SIGTERM 后 %s 的记录未摘除", service.name)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ttl, err := cli.TimeToLive(ctx, lease)
		cancel()
		if err != nil || ttl.TTL != -1 {
			t.Fatalf("SIGTERM 后 %s 的 lease 未撤销: %v, %v", service.name, ttl, err)
		}
	}
	// 模拟记录已被运维交给新 lease，旧进程退出只能撤销自己的 lease。
	proxy = env.startService(t, "proxy", "proxy_after_sigterm")
	proxy.waitLog(t, "service proxy_1 started")
	old, value, _ := readRegistration(t, cli, "proxy_1")
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	replacement, err := cli.Grant(ctx, 30)
	if err == nil {
		_, err = cli.Put(ctx, proxyKey, value, clientv3.WithLease(replacement.ID))
	}
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	proxy.stop(t, false)
	if lease, _, _ := readRegistration(t, cli, "proxy_1"); lease != replacement.ID || lease == old {
		t.Fatalf("旧进程退出改变了新记录: lease=%d, want %d", lease, replacement.ID)
	}
	env.store.stop(t, true)
	expectStartupFailure(t, env.startService(t, "proxy", "proxy_without_etcd"), "注册 services/proxy_1")
}

func testM3EtcdOutage(t *testing.T, env *cliEnvironment, cli *clientv3.Client, proxy *process) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := make(chan service_common.DiscoverySnapshot)
	go service_common.WatchServices(ctx, cli, func(view service_common.DiscoverySnapshot) {
		select {
		case updates <- view:
		case <-ctx.Done():
		}
	})
	waitView := func(current bool) {
		t.Helper()
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case view := <-updates:
				if view.Current == current && len(view.Services) == 3 {
					return
				}
			case <-deadline.C:
				t.Fatalf("未观察到三条服务记录，Current=%t", current)
			}
		}
	}
	conn, err := net.DialTimeout("tcp", env.gateAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	checkSessions(t, []net.Conn{conn}, 100)
	waitView(true)
	env.store.stop(t, true)
	waitView(false)
	proxy.waitLog(t, "etcd registration unknown for services/proxy_1")
	checkSessions(t, []net.Conn{conn}, 101)
	env.store = env.startStore(t, "etcd_restarted")
	waitView(true)
	proxy.waitLog(t, "etcd registration recovered for services/proxy_1")
	checkSessions(t, []net.Conn{conn}, 102)
}

func readRegistration(t *testing.T, cli *clientv3.Client, name string) (clientv3.LeaseID, string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := cli.Get(ctx, service_common.ServiceKey(name))
	if err != nil {
		t.Fatalf("读取 %s: %v", name, err)
	}
	if len(resp.Kvs) == 0 {
		return 0, "", false
	}
	kv := resp.Kvs[0]
	return clientv3.LeaseID(kv.Lease), string(kv.Value), true
}

func expectStartupFailure(t *testing.T, p *process, reason string) {
	t.Helper()
	select {
	case <-p.done:
		logs, err := os.ReadFile(p.log)
		if err != nil || p.err == nil || !strings.Contains(string(logs), reason) || strings.Contains(string(logs), " started\n") {
			t.Fatalf("应在报告启动成功前失败 (%s): %v\n%s", reason, p.err, logs)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("启动失败未按时返回: %s", p.log)
	}
}
