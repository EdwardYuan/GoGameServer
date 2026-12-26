package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"time"

	"GoGameServer/src/lib"
)

type healthProbe struct {
	started atomic.Bool
	server  *http.Server
}

func startProbe(ctx context.Context, addr string, ready func() bool, metrics func(io.Writer)) (*healthProbe, error) {
	probe := &healthProbe{}
	if addr == "" {
		return probe, nil
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("启动 HTTP 探针: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		// 先确认完整启动，避免读取仍在初始化的服务依赖。
		switch {
		case ctx.Err() != nil:
			http.Error(w, "draining", http.StatusServiceUnavailable)
		case !probe.started.Load():
			http.Error(w, "starting", http.StatusServiceUnavailable)
		case !ready():
			http.Error(w, "not ready", http.StatusServiceUnavailable)
		default:
			fmt.Fprintln(w, "ok")
		}
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		isReady := 0
		if ctx.Err() == nil && probe.started.Load() && ready() {
			isReady = 1
		}
		fmt.Fprintf(w, "# TYPE ggs_ready gauge\nggs_ready %d\n", isReady)
		fmt.Fprintf(w, "# TYPE ggs_go_goroutines gauge\nggs_go_goroutines %d\n", runtime.NumGoroutine())
		metrics(w)
	})
	probe.server = &http.Server{
		Handler: mux, ReadHeaderTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second,
		IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 * 1024,
	}
	go func() {
		if err := probe.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			lib.LogIfError(err, "HTTP 探针停止")
		}
	}()
	return probe, nil
}

func (p *healthProbe) stop() {
	if p.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.server.Shutdown(ctx); err != nil {
		lib.LogIfError(p.server.Close(), "关闭 HTTP 探针")
	}
}
