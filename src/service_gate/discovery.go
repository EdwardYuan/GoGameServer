package service_gate

import (
	"context"
	"fmt"
	"time"

	"GoGameServer/src/service_common"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func (s *ServiceGate) startDiscovery(endpoint string) error {
	const startupTimeout = 8 * time.Second
	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{service_common.NormalizeEtcdEndpoint(endpoint)},
		DialTimeout: startupTimeout,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done, ready := make(chan struct{}), make(chan struct{})
	s.stopDiscovery = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		defer cli.Close()
		first := true
		service_common.WatchServices(ctx, cli, func(snapshot service_common.DiscoverySnapshot) {
			s.directory.Store(&snapshot)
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
		return fmt.Errorf("Gate service discovery did not catch up within %s", startupTimeout)
	}
}

func (s *ServiceGate) gameCandidate() string {
	snapshot := s.directory.Load()
	if snapshot == nil || !snapshot.Current {
		return ""
	}
	if s.gameTarget != "" {
		if snapshot.Services[s.gameTarget].Type == "game" {
			return s.gameTarget
		}
		return ""
	}
	var candidate string
	for name, info := range snapshot.Services {
		if info.Type == "game" {
			if candidate != "" {
				return ""
			}
			candidate = name
		}
	}
	return candidate
}
