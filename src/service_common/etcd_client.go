package service_common

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// newEtcdClient 统一注册与发现的传输配置，避免凭证经明文连接发送。
func newEtcdClient(endpoint string, timeout time.Duration) (*clientv3.Client, error) {
	endpoint = NormalizeEtcdEndpoint(endpoint)
	username := os.Getenv("GGS_ETCD_USERNAME")
	password := os.Getenv("GGS_ETCD_PASSWORD")
	caFile := os.Getenv("GGS_ETCD_CA_FILE")
	if (username == "") != (password == "") {
		return nil, errors.New("GGS_ETCD_USERNAME 和 GGS_ETCD_PASSWORD 必须同时设置")
	}

	cfg := clientv3.Config{
		Endpoints: []string{endpoint}, DialTimeout: timeout,
		Username: username, Password: password,
	}
	if strings.HasPrefix(endpoint, "https://") {
		cfg.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, err
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pem) {
				return nil, errors.New("GGS_ETCD_CA_FILE 不包含有效的 PEM CA 证书")
			}
			cfg.TLS.RootCAs = roots
		}
	} else if username != "" || caFile != "" {
		return nil, errors.New("etcd 凭证或 CA 配置要求使用 HTTPS endpoint")
	}
	return clientv3.New(cfg)
}
