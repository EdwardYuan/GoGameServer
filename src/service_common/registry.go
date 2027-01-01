package service_common

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ServiceKeyPrefix 是 etcd 中服务发现 key 的统一前缀。
const ServiceKeyPrefix = "services/"

// ServerInfo 是写入 etcd 的服务注册信息。
// IP 和 Port 是公布的地址，不代表已建立的连接。Port 为 0 表示无监听端口。
type ServerInfo struct {
	Id        int32      `json:"id"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	IP        string     `json:"ip"`
	Port      int32      `json:"port"`
	Weight    int        `json:"weight,omitempty"`    // 0 表示默认权重 1。
	Business  bool       `json:"business,omitempty"`  // 业务端点不公布监听端口。
	Partition string     `json:"partition,omitempty"` // Game 服务承载的逻辑分区。
	Writer    GameWriter `json:"writer,omitzero"`
	Standby   bool       `json:"standby,omitempty"`
}

func NewServerInfo(id int32, name string, serviceType string, ip string, port int32) ServerInfo {
	return ServerInfo{
		Id:   id,
		Name: name,
		Type: serviceType,
		IP:   ip,
		Port: port,
	}
}

// ServiceKey 统一生成 etcd 服务 key，避免出现 name -> type 和 services/name -> JSON 两套格式。
func ServiceKey(name string) string {
	return ServiceKeyPrefix + name
}

// MarshalServerInfo 将服务信息编码成 etcd 中存储的 JSON 字符串。
func MarshalServerInfo(info *ServerInfo) (string, error) {
	data, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// UnmarshalServerInfo 从 etcd 的 JSON 字符串还原服务信息。
func UnmarshalServerInfo(value string) (*ServerInfo, error) {
	info := &ServerInfo{}
	if err := json.Unmarshal([]byte(value), info); err != nil {
		return nil, err
	}
	return info, nil
}

// NormalizeEtcdEndpoint 允许配置只写 host:port，实际连接 etcd 时补齐 scheme。
func NormalizeEtcdEndpoint(endpoint string) string {
	if endpoint == "" {
		endpoint = "127.0.0.1:2379"
	}
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "http://" + endpoint
	}
	return endpoint
}

// AdvertisedTCPAddress 从实际拨号地址提取注册字段，不公布通配地址或临时端口。
func AdvertisedTCPAddress(addr string) (string, int32, error) {
	host, rawPort, err := net.SplitHostPort(addr)
	port, portErr := strconv.ParseUint(rawPort, 10, 16)
	ip, ipErr := netip.ParseAddr(host)
	if err != nil || portErr != nil || port == 0 || host == "" || host == "*" ||
		(ipErr == nil && ip.Unmap().IsUnspecified()) {
		return "", 0, fmt.Errorf("无法公布 TCP 地址 %q：需要具体主机和非零端口", addr)
	}
	return host, int32(port), nil
}
