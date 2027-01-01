package service_common

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
)

type requestOriginKey struct{}

type requestOrigin struct {
	gate string // 网关
	id   uint64 // 请求 ID
}

// WithRequestOrigin 只传播关联信息，不参与身份认证、路由或请求匹配。
func WithRequestOrigin(ctx context.Context, gate string, id uint64) context.Context {
	return context.WithValue(ctx, requestOriginKey{}, requestOrigin{gate, id})
}

func SetRequestOrigin(ctx context.Context, msg *pb.ProtoInternal) {
	if origin, ok := ctx.Value(requestOriginKey{}).(requestOrigin); ok {
		msg.OriginGate, msg.OriginRequestId = origin.gate, origin.id
	}
}

type metricKey struct{ operation, outcome string }
type metricTotal struct {
	count   uint64
	elapsed time.Duration
}
type requestMetrics struct {
	sync.Mutex
	totals map[metricKey]metricTotal
}

// Observe 只接受代码定义的操作和结果作为指标标签。请求标识只进入日志。
func (s *ServerCommon) Observe(msg *pb.ProtoInternal, operation, outcome string, started time.Time) {
	if s == nil {
		return
	}
	elapsed := time.Since(started)
	key := metricKey{operation, outcome}
	s.metrics.Lock()
	if s.metrics.totals == nil {
		s.metrics.totals = make(map[metricKey]metricTotal)
	}
	total := s.metrics.totals[key]
	total.count++
	total.elapsed += elapsed
	s.metrics.totals[key] = total
	s.metrics.Unlock()
	if msg == nil || msg.RequestId == 0 || lib.SugarLogger == nil {
		return
	}
	gate, id := msg.OriginGate, msg.OriginRequestId
	if gate == "" {
		switch msg.Cmd {
		case pb.InternalGateToProxy, pb.InternalProxyToGame:
			gate, id = msg.Src, msg.RequestId
		case pb.InternalGameToProxy, pb.InternalProxyToGate, pb.InternalRouteFailure:
			if msg.SessionId != 0 {
				gate, id = msg.Dst, msg.RequestId
			}
		}
	}
	lib.SugarLogger.Debugw("请求阶段", "service", s.Name, "operation", operation, "outcome", outcome,
		"src", msg.Src, "dst", msg.Dst, "gate", gate, "gate_request_id", id,
		"request_id", msg.RequestId, "client_seq", msg.ClientSeq, "duration_ms", elapsed.Seconds()*1000)
}

// RouteOutcome 根据路由状态返回结果
func RouteOutcome(status pb.RouteStatus) string {
	switch status {
	case pb.RouteStatus_ROUTE_OK:
		return "ok"
	case pb.RouteStatus_ROUTE_OVERLOADED:
		return "overloaded"
	case pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED:
		return "deadline"
	case pb.RouteStatus_ROUTE_RESULT_UNKNOWN:
		return "result_unknown"
	case pb.RouteStatus_ROUTE_WRITE_AUTHORITY_LOST:
		return "write_authority_lost"
	case pb.RouteStatus_ROUTE_STORAGE_CONFLICT:
		return "conflict"
	default:
		return "unavailable"
	}
}

// WriteRequestMetrics 输出当前进程的累计值；抓取期间不持有业务锁。
func (s *ServerCommon) WriteRequestMetrics(w io.Writer) {
	s.metrics.Lock()
	totals := maps.Clone(s.metrics.totals)
	s.metrics.Unlock()
	keys := slices.SortedFunc(maps.Keys(totals), func(a, b metricKey) int {
		if a.operation == b.operation {
			return cmp.Compare(a.outcome, b.outcome)
		}
		return cmp.Compare(a.operation, b.operation)
	})
	fmt.Fprintln(w, "# TYPE ggs_request_stages_total counter")
	for _, k := range keys {
		fmt.Fprintf(w, "ggs_request_stages_total{operation=%q,outcome=%q} %d\n", k.operation, k.outcome, totals[k].count)
	}
	fmt.Fprintln(w, "# TYPE ggs_request_stage_duration_seconds_total counter")
	for _, k := range keys {
		fmt.Fprintf(w, "ggs_request_stage_duration_seconds_total{operation=%q,outcome=%q} %g\n", k.operation, k.outcome, totals[k].elapsed.Seconds())
	}
}
