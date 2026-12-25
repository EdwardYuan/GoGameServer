package service_common

import (
	"context"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type discoveryTestKV struct{ clientv3.KV }

func (discoveryTestKV) Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return &clientv3.GetResponse{Header: &etcdserverpb.ResponseHeader{Revision: 10}}, nil
}

type discoveryTestWatch struct {
	clientv3.Watcher
	attempts chan discoveryAttempt
}

type discoveryAttempt struct {
	ctx     context.Context
	start   int64
	replies chan clientv3.WatchResponse
}

func (w discoveryTestWatch) Watch(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
	attempt := discoveryAttempt{ctx: ctx, start: clientv3.OpGet(key, opts...).Rev(), replies: make(chan clientv3.WatchResponse, 4)}
	w.attempts <- attempt
	return attempt.replies
}

func (discoveryTestWatch) RequestProgress(context.Context) error { return nil }
func (discoveryTestWatch) Close() error                          { return nil }

func TestDiscoveryResumesFromLastEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := make(chan DiscoverySnapshot, 8)
	attempts := make(chan discoveryAttempt, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchServices(ctx, discoveryTestKV{}, func() clientv3.Watcher { return discoveryTestWatch{attempts: attempts} },
			func(s DiscoverySnapshot) { updates <- s })
	}()
	initial := receiveDiscoveryTest(t, updates)
	if initial.Current || initial.Revision != 10 {
		t.Fatalf("initial snapshot: %+v", initial)
	}
	a := receiveDiscoveryTest(t, attempts)
	if a.start != 10 {
		t.Fatalf("initial watch: %d", a.start)
	}
	a.replies <- clientv3.WatchResponse{Header: etcdserverpb.ResponseHeader{Revision: 10}}
	if snapshot := receiveDiscoveryTest(t, updates); !snapshot.Current {
		t.Fatalf("progress should confirm an unchanged snapshot: %+v", snapshot)
	}

	const name = "gate_1"
	value := []byte(`{"name":"gate_1","type":"gate","ip":"127.0.0.1","port":8890}`)
	a.replies <- clientv3.WatchResponse{
		Header: etcdserverpb.ResponseHeader{Revision: 20},
		Events: []*clientv3.Event{{Kv: &mvccpb.KeyValue{Key: []byte(ServiceKey(name)), Value: value, Lease: 1, ModRevision: 11}}},
	}
	snapshot := receiveDiscoveryTest(t, updates)
	if snapshot.Revision != 11 || snapshot.Services[name].Port != 8890 {
		t.Fatalf("batch should advance only to its event revision: %+v", snapshot)
	}
	delete(snapshot.Services, name)
	close(a.replies)
	stale := receiveDiscoveryTest(t, updates)
	if stale.Current || stale.Services[name].Port != 8890 {
		t.Fatalf("interruption must retain unmodified cache and mark it stale: %+v", stale)
	}

	b := receiveDiscoveryTest(t, attempts)
	if b.start != 11 {
		t.Fatalf("resume revision: %d", b.start)
	}
	b.replies <- clientv3.WatchResponse{
		Header: etcdserverpb.ResponseHeader{Revision: 20},
		Events: []*clientv3.Event{
			{Kv: &mvccpb.KeyValue{Key: []byte(ServiceKey("gate_replayed")), ModRevision: 11, Lease: 1,
				Value: []byte(`{"name":"gate_replayed","type":"gate","ip":"127.0.0.1","port":8890}`)}},
			{Type: mvccpb.DELETE, Kv: &mvccpb.KeyValue{Key: []byte(ServiceKey(name)), ModRevision: 12}},
		},
	}
	if snapshot := receiveDiscoveryTest(t, updates); snapshot.Current || len(snapshot.Services) != 0 {
		t.Fatalf("replayed delete must stay stale until progress: %+v", snapshot)
	}
	b.replies <- clientv3.WatchResponse{Header: etcdserverpb.ResponseHeader{Revision: 20}}
	if snapshot := receiveDiscoveryTest(t, updates); !snapshot.Current || snapshot.Revision != 20 {
		t.Fatalf("catch-up not confirmed: %+v", snapshot)
	}
	cancel()
	receiveDiscoveryTest(t, done)
	if b.ctx.Err() == nil || len(attempts) != 0 {
		t.Fatal("cancel did not stop the active watch without retry")
	}
}

func receiveDiscoveryTest[T any](t *testing.T, updates <-chan T) T {
	t.Helper()
	select {
	case value := <-updates:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for discovery")
		var zero T
		return zero
	}
}
