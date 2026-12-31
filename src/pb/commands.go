package pb

import "time"

type PbInternalCmd int32

const (
	InternalGateToProxy = iota
	InternalProxyToGate
	InternalProxyToGame
	InternalGameToProxy
	InternalProxySync
	InternalRPC
	InternalGameToService
	InternalServiceToGame
	InternalProxySyncAck
	InternalProxyPing
	InternalProxyPong
	InternalClientDisconnected
	InternalCloseClient
	InternalRouteFailure
	InternalAuthRequest
	InternalAuthResponse
	InternalProfileRequest
	InternalProfileResponse
	InternalBusinessRequest
	InternalBusinessResponse
)

// RouteFailure 构造业务处理开始前的请求拒绝响应。
func RouteFailure(request *ProtoInternal, status RouteStatus) *ProtoInternal {
	return &ProtoInternal{
		Cmd: InternalRouteFailure, Dst: request.Src, Src: request.Dst,
		SessionId: request.SessionId, RequestId: request.RequestId,
		ClientSeq: request.ClientSeq, Status: status,
		OriginGate: request.OriginGate, OriginRequestId: request.OriginRequestId,
		Operation: request.Operation,
	}
}

func (m *ProtoInternal) AdmissionExpired() bool {
	return m.RequestId != 0 && time.Now().UnixMilli() >= m.DeadlineUnixMilli
}
