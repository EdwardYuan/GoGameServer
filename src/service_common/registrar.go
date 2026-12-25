package service_common

import (
	"context"
	"errors"
	"fmt"
	"time"

	"GoGameServer/src/lib"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	registrationTTL      = 9 * time.Second
	registrationTimeout  = 5 * time.Second
	registrationRetry    = 200 * time.Millisecond
	registrationRetryMax = 2 * time.Second
)

// Registration owns one service key and its etcd client.
// Stop must be called when the service stops; it is safe to call on nil.
type Registration struct {
	client *clientv3.Client
	key    string
	value  string
	cancel context.CancelFunc
	done   chan struct{}
	// Owned by the startup path, then exclusively by run.
	lease clientv3.LeaseID
}

// RegisterService waits for an exclusive registration and its first lease confirmation.
func RegisterService(endpoint string, info ServerInfo) (*Registration, error) {
	value, err := MarshalServerInfo(&info)
	if err != nil {
		return nil, err
	}
	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{NormalizeEtcdEndpoint(endpoint)},
		DialTimeout: registrationTimeout,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Registration{client: cli, key: ServiceKey(info.Name), value: value, cancel: cancel, done: make(chan struct{})}
	startup, finish := context.WithTimeout(ctx, registrationTimeout)
	replies, stopStream, err := r.connect(startup, ctx)
	finish()
	if err != nil {
		cancel()
		r.close()
		return nil, fmt.Errorf("注册 %s: %w", r.key, err)
	}
	lib.SugarLogger.Infof("etcd registered %s", r.key)
	go r.run(ctx, replies, stopStream)
	return r, nil
}

func (r *Registration) Stop() {
	if r != nil {
		r.cancel()
		<-r.done
	}
}

func (r *Registration) revoke(ctx context.Context) error {
	if r.lease == 0 {
		return nil
	}
	_, err := r.client.Revoke(ctx, r.lease)
	if err == nil || errors.Is(err, rpctypes.ErrLeaseNotFound) {
		r.lease = 0
		return nil
	}
	return err
}

func (r *Registration) close() {
	ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
	defer cancel()
	lib.LogIfError(r.revoke(ctx), "etcd revoke "+r.key)
	lib.LogIfError(r.client.Close(), "etcd close "+r.key)
}

func (r *Registration) connect(request, lifetime context.Context) (<-chan *clientv3.LeaseKeepAliveResponse, context.CancelFunc, error) {
	if err := r.claim(request); err != nil {
		return nil, nil, err
	}
	stream, stop := context.WithCancel(lifetime)
	replies, err := r.client.KeepAlive(stream, r.lease)
	if err == nil {
		select {
		case reply := <-replies:
			if reply != nil && reply.TTL > 0 {
				return replies, stop, nil
			}
			err = errors.New("lease keepalive closed before confirmation")
		case <-request.Done():
			err = request.Err()
		}
	}
	stop()
	return nil, nil, err
}

func (r *Registration) claim(ctx context.Context) error {
	if r.lease != 0 {
		// A timed-out Put may have committed. Reuse only the lease actually on our key.
		resp, err := r.client.Get(ctx, r.key)
		if err != nil {
			return err
		}
		if len(resp.Kvs) != 0 && resp.Kvs[0].Lease == int64(r.lease) {
			return nil
		}
		if err := r.revoke(ctx); err != nil {
			return err
		}
		if len(resp.Kvs) != 0 {
			return errors.New("同名注册已存在")
		}
	}

	lease, err := r.client.Grant(ctx, int64(registrationTTL/time.Second))
	if err != nil {
		return err
	}
	r.lease = lease.ID
	resp, err := r.client.Txn(ctx).
		If(clientv3.Compare(clientv3.Version(r.key), "=", 0)).
		Then(clientv3.OpPut(r.key, r.value, clientv3.WithLease(r.lease))).
		Commit()
	if err != nil {
		return err
	}
	if !resp.Succeeded {
		return errors.New("同名注册已存在")
	}
	return nil
}

func (r *Registration) run(ctx context.Context, replies <-chan *clientv3.LeaseKeepAliveResponse, stopStream context.CancelFunc) {
	defer close(r.done)
	defer r.close()
	for {
		err := waitForLease(ctx, replies)
		stopStream()
		if ctx.Err() != nil {
			return
		}
		lib.SugarLogger.Warnf("etcd registration unknown for %s: %v", r.key, err)
		for delay := registrationRetry; ; delay = min(delay*2, registrationRetryMax) {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			request, cancel := context.WithTimeout(ctx, registrationTimeout)
			replies, stopStream, err = r.connect(request, ctx)
			cancel()
			if err == nil {
				lib.SugarLogger.Infof("etcd registration recovered for %s", r.key)
				break
			}
			lib.SugarLogger.Warnf("etcd registration retry for %s: %v", r.key, err)
		}
	}
}

func waitForLease(ctx context.Context, replies <-chan *clientv3.LeaseKeepAliveResponse) error {
	timer := time.NewTimer(registrationTTL)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("lease keepalive confirmation timed out")
		case reply := <-replies:
			if reply == nil || reply.TTL <= 0 {
				return errors.New("lease keepalive closed")
			}
			timer.Reset(registrationTTL)
		}
	}
}
