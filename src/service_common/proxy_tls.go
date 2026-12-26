package service_common

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
)

// ProxyTLSConfig 为内部链路加载证书。配置不完整时启动失败，不降级到明文。
func ProxyTLSConfig(server bool) (*tls.Config, error) {
	mode := os.Getenv("GGS_PROXY_TLS")
	caFile := os.Getenv("GGS_PROXY_TLS_CA_FILE")
	certFile := os.Getenv("GGS_PROXY_TLS_CERT_FILE")
	keyFile := os.Getenv("GGS_PROXY_TLS_KEY_FILE")
	if mode == "" && caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	if mode != "mtls" || caFile == "" || certFile == "" || keyFile == "" {
		return nil, errors.New("Proxy mTLS 要求 GGS_PROXY_TLS=mtls 并同时配置 CA、证书和私钥文件")
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("读取 Proxy TLS CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("Proxy TLS CA 文件不包含有效的 PEM 证书")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("加载 Proxy TLS 证书和私钥: %w", err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	if server {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = roots
	} else {
		cfg.RootCAs = roots
	}
	return cfg, nil
}
