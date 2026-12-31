package text

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"GoGameServer/src/codec"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"GoGameServer/src/service_game"
	"GoGameServer/src/service_proxy"
	"go.uber.org/zap"
)

func TestBusinessRPCWithEtcd(t *testing.T) {
	endpoint := os.Getenv("GOGAMESERVER_TEST_ETCD_ENDPOINT")
	if endpoint == "" {
		t.Skip("请通过 GOGAMESERVER_TEST_ETCD_ENDPOINT 指定专用 etcd")
	}
	t.Chdir(t.TempDir())
	oldLogger, oldSugar := lib.Logger, lib.SugarLogger
	lib.Logger = zap.NewNop()
	lib.SugarLogger = lib.Logger.Sugar()
	t.Cleanup(func() { lib.Logger, lib.SugarLogger = oldLogger, oldSugar })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	cfg := fmt.Sprintf("[etcd]\nendpoints = %q\n[proxy]\naddr = %q\n", endpoint, addr)
	if err := os.WriteFile("config.toml", []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	start := func(s service_common.Service) {
		t.Helper()
		t.Cleanup(s.Stop)
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GGS_TEXT_WEIGHT", "1")
	p := service_proxy.NewServiceProxy("proxy_91", 91)
	if err := p.RegisterBusinessOperation(Service, NormalizeOperation); err != nil {
		t.Fatal(err)
	}
	a := NewServer("text_91", 91)
	b := NewServer("text_92", 92)
	g := service_game.NewGameServer("game_91", 91)
	g.EnableBusinessRPC()
	start(p)
	start(a)
	t.Setenv("GGS_TEXT_WEIGHT", "2")
	start(b)
	start(g)

	call := func(text string) (*TextNormalizeResponse, error) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		return NormalizeText(ctx, g, &TextNormalizeRequest{Text: text})
	}
	verify := func() {
		t.Helper()
		res, err := call("  正式服 \n 测试 ")
		if err != nil || res.Text != "正式服 测试" || res.Rejection != "" {
			t.Fatalf("NormalizeText: %v, %v", res, err)
		}
	}
	countIs := func(s *Server, want int) bool {
		var metrics bytes.Buffer
		s.WriteRequestMetrics(&metrics)
		line := fmt.Sprintf("ggs_request_stages_total{operation=\"text_normalize\",outcome=\"ok\"} %d\n", want)
		return strings.Contains(metrics.String(), line)
	}
	for range 6 {
		verify()
	}
	waitForTextDirectory(t, func() bool { return countIs(a, 2) && countIs(b, 4) })
	res, err := call(" \t ")
	if err != nil || res.Rejection != "invalid_text" {
		t.Fatalf("business rejection: %v, %v", res, err)
	}
	a.Stop()
	waitForTextDirectory(t, func() bool {
		res, err := call("  正式服 \n 测试 ")
		return err == nil && res.Text == "正式服 测试"
	})
	waitForTextDirectory(t, func() bool { return countIs(a, 2) && countIs(b, 5) })

	b.Stop()
	disconnected := func() string {
		var metrics bytes.Buffer
		p.WriteRequestMetrics(&metrics)
		for _, line := range strings.Split(metrics.String(), "\n") {
			if strings.HasPrefix(line, `ggs_request_stages_total{operation="proxy_route",outcome="target_disconnected"}`) {
				return line
			}
		}
		return ""
	}
	before := disconnected()
	info := service_common.NewServerInfo(93, "text_93", Service, "", 0)
	info.Business = true
	stale, err := service_common.RegisterService(endpoint, info)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stale.Stop)
	waitForTextDirectory(t, func() bool {
		_, err := call("stale")
		return errors.Is(err, service_game.ErrBusinessNotDelivered) && !errors.Is(err, context.DeadlineExceeded) &&
			disconnected() != before
	})

	// Gate 不能通过填写消息头的 Src 冒用 Game 的调用权限。
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	send := func(msg *pb.ProtoInternal) {
		t.Helper()
		packet, err := codec.EncodeMessage(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	send(&pb.ProtoInternal{Cmd: pb.InternalProxySync, Dst: "gate_91"})
	if _, err := codec.ReadFrameBody(conn); err != nil {
		t.Fatal(err)
	}
	send(&pb.ProtoInternal{Cmd: pb.InternalBusinessRequest, Src: g.Name, Dst: "text_93", Operation: NormalizeOperation,
		RequestId: 1, DeadlineUnixMilli: time.Now().Add(time.Second).UnixMilli()})
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("unauthorized connection should be closed: %v", err)
	}
}

func waitForTextDirectory(t *testing.T, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("condition did not become ready")
		case <-tick.C:
		}
	}
}
