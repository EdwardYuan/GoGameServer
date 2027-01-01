package service_common

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Directory 原子发布只读快照。启动后由调用方负责停止。
type Directory struct {
	atomic.Pointer[DiscoverySnapshot]
	cancel context.CancelFunc
	done   chan struct{}
	client *clientv3.Client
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
	d.client = cli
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
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	return d.gameForPartition(ctx, partition)
}

func (d *Directory) gameForPartition(ctx context.Context, partition string) string {
	if d.client != nil && partition != "" {
		state, rev, err := ReadHandoff(ctx, d.client, HandoffKey(partition))
		if err != nil {
			return ""
		}
		if rev != 0 {
			if state.Partition != partition || state.Phase != HandoffPublished {
				return ""
			}
			checks, err := ReadyWriter(ctx, d.client, state)
			if err != nil || len(checks) == 0 {
				return ""
			}
			checks = append(checks, clientv3.Compare(clientv3.ModRevision(HandoffKey(partition)), "=", rev))
			res, err := d.client.Txn(ctx).If(checks...).Then(clientv3.OpGet(ServiceKey(state.Target.Instance))).Commit()
			if err == nil && res.Succeeded {
				return state.Target.Instance
			}
			return ""
		}
	}
	view := d.Load()
	if view == nil || !view.Current || partition == "" {
		return ""
	}
	var candidate string
	for name, info := range view.Services {
		if info.Type != "game" || info.Partition != partition || info.Standby {
			continue
		}
		if candidate != "" {
			return ""
		}
		candidate = name
	}
	return candidate
}

// GameEntry chooses an authentication entry point. The authenticated player's
// own partition is resolved separately before any session is attached.
func (d *Directory) GameEntry(sequence uint64) string {
	view := d.Load()
	if view == nil || !view.Current {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	seen := make(map[string]bool)
	var names []string
	for name, info := range view.Services {
		if info.Type != "game" {
			continue
		}
		if info.Partition != "" {
			if seen[info.Partition] {
				continue
			}
			seen[info.Partition] = true
			name = d.gameForPartition(ctx, info.Partition)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	var total uint64
	for _, name := range names {
		total += uint64(max(1, view.Services[name].Weight))
	}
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
