package service_common

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	discoveryTimeout  = 5 * time.Second
	discoveryProgress = time.Second
	discoveryRetry    = 200 * time.Millisecond
	discoveryRetryMax = 2 * time.Second
)

// DiscoverySnapshot 是调用方持有的已观测注册表副本。
// Current 表示 watch 进度已确认追平，并不表示某个服务已建立连接。
type DiscoverySnapshot struct {
	Services map[string]ServerInfo // 服务信息
	Revision int64                 // 修订号
	Current  bool                  // 当前状态
}

// WatchServices 发布初始快照、完整 watch 批次以及新鲜度变化，
// 直到 ctx 被取消。publish 是同步调用，必须尽快返回。
// 调用方保留 cli 的所有权，并必须在其返回前保持 cli 打开。
func WatchServices(ctx context.Context, cli *clientv3.Client, publish func(DiscoverySnapshot)) {
	watchServices(ctx, cli.KV, func() clientv3.Watcher { return clientv3.NewWatcher(cli) }, publish)
}

func watchServices(ctx context.Context, kv clientv3.KV, newWatcher func() clientv3.Watcher, publish func(DiscoverySnapshot)) {
	state := DiscoverySnapshot{}
	emit := func() {
		copy := make(map[string]ServerInfo, len(state.Services))
		for name, info := range state.Services {
			copy[name] = info
		}
		publish(DiscoverySnapshot{Services: copy, Revision: state.Revision, Current: state.Current})
	}
	resnapshot := true
	for delay := discoveryRetry; ctx.Err() == nil; {
		if resnapshot {
			request, cancel := context.WithTimeout(ctx, discoveryTimeout)
			resp, err := kv.Get(request, ServiceKeyPrefix, clientv3.WithPrefix())
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("etcd discovery snapshot failed", "error", err)
				}
				if !waitDiscoveryRetry(ctx, delay) {
					return
				}
				delay = min(delay*2, discoveryRetryMax)
				continue
			}
			state = DiscoverySnapshot{Services: make(map[string]ServerInfo), Revision: resp.Header.Revision}
			for _, kv := range resp.Kvs {
				applyDiscoveryRecord(state.Services, kv, false)
			}
			emit()
			resnapshot = false
		}

		// 隔离每次尝试的流：只要该流上还有任意 watch 未同步
		// （包括最近被压缩的 watch），就抑制进度广播。
		watcher := newWatcher()
		err := watchDiscovery(ctx, watcher, &state, emit)
		_ = watcher.Close()
		if ctx.Err() != nil {
			return
		}
		if state.Current {
			delay = discoveryRetry
			state.Current = false
			emit()
		}
		resnapshot = errors.Is(err, rpctypes.ErrCompacted)
		slog.Warn("etcd discovery watch interrupted", "revision", state.Revision, "error", err)
		if !waitDiscoveryRetry(ctx, delay) {
			return
		}
		delay = min(delay*2, discoveryRetryMax)
	}
}

func waitDiscoveryRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func watchDiscovery(ctx context.Context, watcher clientv3.Watcher, state *DiscoverySnapshot, emit func()) error {
	stream, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
	defer cancel()
	openDeadline := time.AfterFunc(discoveryTimeout, cancel)
	// etcd 可能会抑制进度通知，直到存储达到请求的起始 revision。
	// 将已应用的边界包含在请求中并丢弃其对应事件，
	// 这样即使存储空闲，也能无需额外写入就确认已追平。
	replies := watcher.Watch(stream, ServiceKeyPrefix, clientv3.WithPrefix(), clientv3.WithRev(state.Revision))
	if !openDeadline.Stop() {
		return errors.New("opening watch timed out")
	}
	progress := time.NewTicker(discoveryProgress)
	defer progress.Stop()
	silence := time.NewTimer(discoveryTimeout)
	defer silence.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-silence.C:
			// etcd 客户端可能会在内部重连而不关闭 replies。
			return errors.New("watch progress timed out")
		case <-progress.C:
			// 使用相同的流元数据，但限制发送请求可能阻塞的时长。
			request, finish := context.WithTimeout(stream, discoveryProgress)
			err := watcher.RequestProgress(request)
			finish()
			if err != nil {
				return err
			}
		case response, ok := <-replies:
			if !ok {
				return errors.New("watch closed")
			}
			if err := response.Err(); err != nil {
				return err
			}
			if response.IsProgressNotify() && response.Header.Revision >= state.Revision {
				silence.Reset(discoveryTimeout)
				state.Revision = response.Header.Revision
				if !state.Current {
					state.Current = true
					emit()
				}
			}
			applied := state.Revision
			for _, event := range response.Events {
				if event.Kv.ModRevision <= applied {
					continue
				}
				applyDiscoveryRecord(state.Services, event.Kv, event.Type == mvccpb.DELETE)
				// 历史批次的 header 可能领先于其最后一个事件。
				state.Revision = max(state.Revision, event.Kv.ModRevision)
			}
			if state.Revision > applied {
				emit()
			}
		}
	}
}

func applyDiscoveryRecord(services map[string]ServerInfo, kv *mvccpb.KeyValue, removed bool) {
	key := string(kv.Key)
	name, scoped := strings.CutPrefix(key, ServiceKeyPrefix)
	if removed {
		delete(services, name)
		return
	}
	info, err := decodeDiscoveryRecord(kv, name, scoped)
	if err != nil {
		// 无效的替换也会让之前已接受的记录失效。
		delete(services, name)
		slog.Warn("invalid etcd service record", "key", key, "error", err)
		return
	}
	services[name] = *info
}

func decodeDiscoveryRecord(kv *mvccpb.KeyValue, name string, scoped bool) (*ServerInfo, error) {
	if kv.Lease == 0 {
		return nil, errors.New("missing lease")
	}
	info, err := UnmarshalServerInfo(string(kv.Value))
	if err != nil {
		return nil, err
	}
	if !scoped || name == "" || strings.Contains(name, "/") || info.Name != name {
		return nil, errors.New("service name does not match key")
	}
	switch info.Type {
	case "game", "login", "dbserver":
		if suffix, ok := strings.CutPrefix(name, info.Type+"_"); !ok || suffix == "" {
			return nil, errors.New("service name does not match routing role")
		}
		if info.Port == 0 {
			return info, nil // 已注册，但不是拨号目标。
		}
		return nil, fmt.Errorf("%s must not advertise a listening port", info.Type)
	case "proxy", "gate":
		if _, _, err := AdvertisedTCPAddress(net.JoinHostPort(info.IP, strconv.Itoa(int(info.Port)))); err != nil {
			return nil, err
		}
		return info, nil
	default:
		if info.Business && info.Type != "" && info.Port == 0 && info.Weight >= 0 && info.Weight <= 100 {
			if suffix, ok := strings.CutPrefix(name, info.Type+"_"); ok && suffix != "" {
				return info, nil
			}
		}
		return nil, fmt.Errorf("unknown service type %q", info.Type)
	}
}
