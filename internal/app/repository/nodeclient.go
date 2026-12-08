package repository

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// repository-node 的配置（CA/客户端证书/跳过校验）在进程内不变，客户端单例：
// 此前每次调用都新建 Transport（含 TLS 配置），到远程节点的每个请求都要重新
// TCP+TLS 握手，且旧连接池无法复用。这里按进程缓存一次构造结果。
var (
	nodeClientMu     sync.Mutex
	nodeClientCached *http.Client
)

func repositoryNodeClient() (*http.Client, error) {
	nodeClientMu.Lock()
	defer nodeClientMu.Unlock()
	if nodeClientCached != nil {
		return nodeClientCached, nil
	}
	client, err := buildRepositoryNodeClient()
	if err != nil {
		return nil, err
	}
	nodeClientCached = client
	return client, nil
}

// repositoryNodeClient 构造访问远程 repository-node 的 HTTP 客户端。
// 支持 HARBOR/自签场景下的自定义 CA 与 mTLS 客户端证书。
func buildRepositoryNodeClient() (*http.Client, error) {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if conf.GlobalConfig == nil {
		return &http.Client{Timeout: 30 * time.Minute, Transport: transport}, nil
	}
	cfg := conf.GlobalConfig.Repository
	needTLS := strings.TrimSpace(cfg.NodeCAFile) != "" ||
		strings.TrimSpace(cfg.NodeClientCertFile) != "" ||
		strings.TrimSpace(cfg.NodeClientKeyFile) != "" ||
		cfg.NodeInsecureSkipVerify
	if needTLS {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.NodeInsecureSkipVerify} //nolint:gosec
		if caFile := strings.TrimSpace(cfg.NodeCAFile); caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("REPOSITORY_NODE_CA_FILE contains no certificate")
			}
			tlsConfig.RootCAs = pool
		}
		certFile := strings.TrimSpace(cfg.NodeClientCertFile)
		keyFile := strings.TrimSpace(cfg.NodeClientKeyFile)
		if certFile != "" || keyFile != "" {
			if certFile == "" || keyFile == "" {
				return nil, errors.New("repository node client cert and key must both be set")
			}
			cert, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return nil, err
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}
		transport.TLSClientConfig = tlsConfig
	}
	return &http.Client{Timeout: 30 * time.Minute, Transport: transport}, nil
}
