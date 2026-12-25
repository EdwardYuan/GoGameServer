//go:build unix

package run_test

import (
	"context"
	"testing"
	"time"

	"GoGameServer/src/service_common"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func testM3Discovery(t *testing.T, cli *clientv3.Client) {
	for _, scenario := range []string{"snapshot_watch_gap", "compacted_gap"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			lease := grantDiscoveryLease(t, ctx, cli)
			replacement := grantDiscoveryLease(t, ctx, cli)
			const oldName, newName = "gate_discovery_old", "gate_discovery_new"
			oldKey, newKey := service_common.ServiceKey(oldName), service_common.ServiceKey(newName)
			const legacyKey = "services/gate_discovery_legacy"
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
				defer stop()
				for _, id := range []clientv3.LeaseID{lease, replacement} {
					if _, err := cli.Revoke(cleanup, id); err != nil {
						t.Error(err)
					}
				}
				if _, err := cli.Delete(cleanup, legacyKey); err != nil {
					t.Error(err)
				}
			})
			put := func(name string, port int32, id clientv3.LeaseID) clientv3.Op {
				info := service_common.NewServerInfo(1, name, "gate", "127.0.0.1", port)
				value, err := service_common.MarshalServerInfo(&info)
				if err != nil {
					t.Fatal(err)
				}
				if id == 0 {
					return clientv3.OpPut(service_common.ServiceKey(name), value)
				}
				return clientv3.OpPut(service_common.ServiceKey(name), value, clientv3.WithLease(id))
			}
			if _, err := cli.Txn(ctx).Then(put(oldName, 8890, lease), put("gate_discovery_legacy", 8890, 0)).Commit(); err != nil {
				t.Fatal(err)
			}

			updates := make(chan service_common.DiscoverySnapshot)
			beginWatch := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				first := true
				service_common.WatchServices(ctx, cli, func(snapshot service_common.DiscoverySnapshot) {
					select {
					case updates <- snapshot:
					case <-ctx.Done():
					}
					if first {
						first = false
						select {
						case <-beginWatch:
						case <-ctx.Done():
						}
					}
				})
			}()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("discovery did not stop after cancellation")
				}
			}()
			next := func() service_common.DiscoverySnapshot {
				t.Helper()
				select {
				case snapshot := <-updates:
					return snapshot
				case <-ctx.Done():
					t.Fatal("timed out waiting for discovery")
					return service_common.DiscoverySnapshot{}
				}
			}
			initial := next()
			if initial.Current || len(initial.Services) != 1 || initial.Services[oldName].Port != 8890 {
				t.Fatalf("initial snapshot: %+v", initial)
			}
			// Changes occur after the snapshot Get and before Watch starts.
			txn, err := cli.Txn(ctx).Then(clientv3.OpDelete(oldKey), put(newName, 8891, lease)).Commit()
			if err != nil {
				t.Fatal(err)
			}
			wantRevision := txn.Header.Revision
			if scenario == "compacted_gap" {
				resp, err := cli.Txn(ctx).Then(put(newName, 8892, replacement)).Commit()
				if err != nil {
					t.Fatal(err)
				}
				wantRevision = resp.Header.Revision
				if _, err = cli.Compact(ctx, wantRevision); err != nil {
					t.Fatal(err)
				}
			}
			close(beginWatch)
			changed := next()
			wantPort := int32(8891)
			if scenario == "compacted_gap" {
				wantPort = 8892
			}
			if changed.Current || changed.Revision != wantRevision || len(changed.Services) != 1 || changed.Services[newName].Port != wantPort {
				t.Fatalf("gap did not converge in one batch/replacement: %+v", changed)
			}
			if live := next(); !live.Current || live.Revision < wantRevision {
				t.Fatalf("watch progress did not confirm catch-up: %+v", live)
			}

			// An invalid replacement removes an address; a valid new owner can republish it.
			if _, err := cli.Put(ctx, newKey, `{"name":"wrong"}`, clientv3.WithLease(replacement)); err != nil {
				t.Fatal(err)
			}
			if invalidated := next(); len(invalidated.Services) != 0 {
				t.Fatalf("invalid replacement remained discoverable: %+v", invalidated)
			}
			if _, err := cli.Txn(ctx).Then(put(newName, 8893, replacement)).Commit(); err != nil {
				t.Fatal(err)
			}
			if registered := next(); registered.Services[newName].Port != 8893 {
				t.Fatalf("same-name registration did not update the address: %+v", registered)
			}
		})
	}
}

func grantDiscoveryLease(t *testing.T, ctx context.Context, cli *clientv3.Client) clientv3.LeaseID {
	t.Helper()
	resp, err := cli.Grant(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	return resp.ID
}
