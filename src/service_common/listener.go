package service_common

import (
	"context"
	"sync/atomic"
	"time"

	gnet "github.com/panjf2000/gnet/v2"
)

// Listener 管理一个 gnet 监听器。Start 等到监听就绪或返回启动错误。
type Listener struct {
	engine gnet.Engine  // gnet 引擎
	done   <-chan error // 监听完成的通道
	ready  atomic.Bool  // 监听就绪状态
}

type listenerEvents struct {
	gnet.EventHandler                  // gnet 事件处理器
	ready             chan gnet.Engine // 就绪通道
	active            *atomic.Bool     // 活动状态
}

func (e listenerEvents) OnBoot(engine gnet.Engine) gnet.Action {
	e.active.Store(true)
	e.ready <- engine
	return gnet.None
}

func (l *Listener) Ready() bool { return l.ready.Load() }

func (l *Listener) Start(events gnet.EventHandler, addr string, options ...gnet.Option) error {
	ready := make(chan gnet.Engine, 1)
	done := make(chan error, 1)
	go func() {
		err := gnet.Run(listenerEvents{EventHandler: events, ready: ready, active: &l.ready}, addr, options...)
		l.ready.Store(false)
		done <- err
	}()
	select {
	case l.engine = <-ready:
		l.done = done
		return nil
	case err := <-done:
		return err
	}
}

func (l *Listener) Stop() error {
	if l.done == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.engine.Stop(ctx); err != nil {
		return err
	}
	select {
	case err := <-l.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
