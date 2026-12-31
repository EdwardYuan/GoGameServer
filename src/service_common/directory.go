package service_common

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// Directory 原子发布只读快照。启动后由调用方负责停止。
type Directory struct {
	atomic.Pointer[DiscoverySnapshot]
	cancel context.CancelFunc
	done   chan struct{}
}

// RoundRobin selects one leased endpoint. A stale directory admits no calls.
func (d *Directory) RoundRobin(role string, sequence uint64) string {
	view := d.Load()
	if view == nil || !view.Current {
		return ""
	}
	var names []string
	var total uint64
	for name, info := range view.Services {
		if info.Type == role {
			names = append(names, name)
			total += uint64(max(1, info.Weight))
		}
	}
	if total == 0 {
		return ""
	}
	slices.Sort(names)
	slot := sequence % total
	for _, name := range names {
		weight := uint64(max(1, view.Services[name].Weight))
		if slot < weight {
			return name
		}
		slot -= weight
	}
	return ""
}

func (d *Directory) Start(endpoint string) error {
	const startupTimeout = 8 * time.Second
	cli, err := newEtcdClient(endpoint, startupTimeout)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel, d.done = cancel, make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(d.done)
		defer cli.Close()
		first := true
		WatchServices(ctx, cli, func(snapshot DiscoverySnapshot) {
			d.Store(&snapshot)
			if first && snapshot.Current {
				first = false
				close(ready)
			}
		})
	}()
	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-timer.C:
		d.Stop()
		return fmt.Errorf("service discovery did not catch up within %s", startupTimeout)
	}
}

func (d *Directory) Stop() {
	if d.cancel != nil {
		d.cancel()
		<-d.done
	}
}

// Candidate 仅从已同步的目录返回指定实例或该角色的唯一实例。
func (d *Directory) Candidate(role, target string) string {
	view := d.Load()
	if view == nil || !view.Current {
		return ""
	}
	if target != "" {
		if view.Services[target].Type == role {
			return target
		}
		return ""
	}
	var candidate string
	for name, info := range view.Services {
		if info.Type == role {
			if candidate != "" {
				return ""
			}
			candidate = name
		}
	}
	return candidate
}

// GameForPartition 仅返回当前目录中唯一承载该分区的 Game。
func (d *Directory) GameForPartition(partition string) string {
	view := d.Load()
	if view == nil || !view.Current || partition == "" {
		return ""
	}
	var candidate string
	for name, info := range view.Services {
		if info.Type != "game" || info.Partition != partition {
			continue
		}
		if candidate != "" {
			return ""
		}
		candidate = name
	}
	return candidate
}
