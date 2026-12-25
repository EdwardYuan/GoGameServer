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

// DiscoverySnapshot is a caller-owned copy of the observed registry.
// Current means watch progress has confirmed catch-up, not that a service is connected.
type DiscoverySnapshot struct {
	Services map[string]ServerInfo
	Revision int64
	Current  bool
}

// WatchServices publishes the initial snapshot, whole watch batches and freshness
// transitions until ctx is canceled. publish is synchronous and must return promptly.
// The caller retains ownership of cli and must keep it open until this call returns.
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

		// Isolate each attempt's stream: progress broadcasts are suppressed while
		// any watch on the stream is unsynced, including a recently compacted watch.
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
	// etcd can suppress progress until the store reaches the requested start
	// revision. Include the applied boundary on the wire and discard its events
	// so an otherwise idle store can confirm catch-up without an extra write.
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
			// The etcd client may reconnect internally without closing replies.
			return errors.New("watch progress timed out")
		case <-progress.C:
			// Use the same stream metadata, but bound how long sending the request can block.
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
				// A historical batch's header can be ahead of its last event.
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
		// A bad replacement invalidates the previously accepted record too.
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
	case "game":
		if info.Port == 0 {
			return info, nil // Registered, but not a dial target.
		}
		return nil, errors.New("game must not advertise a listening port")
	case "proxy", "gate":
		if _, _, err := AdvertisedTCPAddress(net.JoinHostPort(info.IP, strconv.Itoa(int(info.Port)))); err != nil {
			return nil, err
		}
		return info, nil
	default:
		return nil, fmt.Errorf("unknown service type %q", info.Type)
	}
}
