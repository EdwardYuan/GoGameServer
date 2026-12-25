package pb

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
)
