// Command repository-node 是远程仓库存储节点上的轻量 worker：
// 接收 manage-service 推送的仓库文件并落到本地根目录。
//
// 用法：
//
//	repository-node -listen :19090 -root /data/repositories -token "$REPOSITORY_NODE_TOKEN"
//
// manage-service 在创建 remote 存储节点时生成 token，并在迁移时通过
// X-Repository-Node-Token 携带。
package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"

	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// fatal 启动期致命错误：记日志后退出（进程尚未进入服务循环，无需优雅关停）。
func fatal(msg string, keysAndValues ...any) {
	logx.Error(msg, keysAndValues...)
	os.Exit(1)
}

func main() {
	logx.SetDefault(logx.NewSlogLogger("repository-node"))
	listen := flag.String("listen", ":19090", "listen address")
	root := flag.String("root", "/data/repositories", "repository data root")
	token := flag.String("token", os.Getenv("REPOSITORY_NODE_TOKEN"), "node access token")
	signingKey := flag.String("signing-key", os.Getenv("REPOSITORY_SIGNING_KEY_FILE"), "optional OpenPGP signing key")
	signingPass := flag.String("signing-passphrase", os.Getenv("REPOSITORY_SIGNING_KEY_PASSPHRASE"), "signing key passphrase")
	signingName := flag.String("signing-name", "repository-node", "signing key name")
	tlsCert := flag.String("tls-cert", os.Getenv("REPOSITORY_NODE_TLS_CERT_FILE"), "TLS certificate file")
	tlsKey := flag.String("tls-key", os.Getenv("REPOSITORY_NODE_TLS_KEY_FILE"), "TLS private key file")
	clientCA := flag.String("client-ca", os.Getenv("REPOSITORY_NODE_CLIENT_CA_FILE"), "optional client CA for mTLS")
	requireClientCert := flag.Bool("require-client-cert", os.Getenv("REPOSITORY_NODE_REQUIRE_CLIENT_CERT") == "1",
		"require and verify client certificates")
	serviceURL := flag.String("service-url", os.Getenv("REPOSITORY_NODE_SERVICE_URL"),
		"manage-service base URL for task polling (optional)")
	nodeID := flag.Uint64("node-id", envUint64("REPOSITORY_NODE_ID"),
		"storage node id registered in manage-service (optional)")
	enrollToken := flag.String("enroll-token", os.Getenv("REPOSITORY_NODE_ENROLL_TOKEN"),
		"one-time enrollment token (auto register with manage-service)")
	stateFile := flag.String("state-file", os.Getenv("REPOSITORY_NODE_STATE_FILE"),
		"persisted node id/token path (default <root>/repository-node-state.json)")
	serviceCA := flag.String("service-ca", os.Getenv("REPOSITORY_NODE_SERVICE_CA"),
		"manage-service CA file for HTTPS")
	serviceCert := flag.String("service-client-cert", os.Getenv("REPOSITORY_NODE_SERVICE_CLIENT_CERT"),
		"manage-service client certificate (mTLS)")
	serviceKey := flag.String("service-client-key", os.Getenv("REPOSITORY_NODE_SERVICE_CLIENT_KEY"),
		"manage-service client key (mTLS)")
	serviceInsecure := flag.Bool("service-insecure-skip-verify",
		os.Getenv("REPOSITORY_NODE_SERVICE_INSECURE") == "1", "skip manage-service TLS verification")
	flag.Parse()
	if err := os.MkdirAll(*root, 0o755); err != nil {
		fatal("create root", logx.ErrKey, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("/repo/", http.StripPrefix("/repo/", http.FileServer(http.Dir(filepath.Join(*root, "repos")))))
	mux.HandleFunc("/api/v1/repository-node/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !authorized(w, r, *token) {
			return
		}
		var spec repoapp.WorkerSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, "invalid spec", http.StatusBadRequest)
			return
		}
		packages, err := repoapp.WorkerSync(r.Context(), *root, spec)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"packages": packages, "count": len(packages)})
	})
	mux.HandleFunc("/api/v1/repository-node/distribute", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !authorized(w, r, *token) {
			return
		}
		var req struct {
			RepositoryID uint64 `json:"repository_id"`
			Revision     string `json:"revision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepositoryID == 0 || req.Revision == "" {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		revisionDir := filepath.Join(*root, "repos", fmt.Sprintf("%d", req.RepositoryID), "revisions", req.Revision)
		if info, err := os.Stat(revisionDir); err != nil || !info.IsDir() {
			http.Error(w, "revision not found", http.StatusNotFound)
			return
		}
		current := filepath.Join(*root, "repos", fmt.Sprintf("%d", req.RepositoryID), "current")
		_ = os.RemoveAll(current)
		if err := os.Symlink(filepath.Join("revisions", req.Revision), current); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/v1/repository-node/publish", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !authorized(w, r, *token) {
			return
		}
		var req struct {
			Spec        repoapp.WorkerSpec `json:"spec"`
			Name        string             `json:"name"`
			Description string             `json:"description"`
			Packages    []json.RawMessage  `json:"packages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		// 重新编码包列表，避免 worker 直接依赖 manage-service 的 model 版本。
		raw, _ := json.Marshal(req.Packages)
		var pkgs []*model.RepositoryPackage
		if err := json.Unmarshal(raw, &pkgs); err != nil {
			http.Error(w, "invalid packages", http.StatusBadRequest)
			return
		}
		var signer *repoapp.Signer
		var err error
		if strings.TrimSpace(*signingKey) != "" {
			signer, err = repoapp.LoadSigner(*signingKey, *signingPass, *signingName)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		revision, count, err := repoapp.WorkerPublish(*root, req.Spec, req.Name, req.Description, pkgs, signer)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"revision": revision, "package_count": count})
	})
	mux.HandleFunc("/api/v1/repository-node/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !authorized(w, r, *token) {
			return
		}
		rel := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("path")), "/")
		if rel == "" || strings.Contains(rel, "..") || filepath.IsAbs(rel) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		target := filepath.Join(*root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		file, err := os.Create(target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer file.Close()
		if _, err := io.Copy(file, r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if strings.TrimSpace(*serviceURL) != "" {
		client, err := newServiceClient(*serviceURL, *serviceCA, *serviceCert, *serviceKey, *serviceInsecure)
		if err != nil {
			fatal("repository-node service client", logx.ErrKey, err)
		}
		statePath := strings.TrimSpace(*stateFile)
		if statePath == "" {
			statePath = filepath.Join(*root, "repository-node-state.json")
		}
		if *nodeID == 0 || strings.TrimSpace(*token) == "" {
			if saved, loadErr := loadNodeState(statePath); loadErr == nil && saved.NodeID > 0 {
				*nodeID, *token = saved.NodeID, saved.NodeToken
				logx.Info("repository-node state restored", "node_id", *nodeID)
			} else if strings.TrimSpace(*enrollToken) != "" {
				enrolled, enrollErr := enrollNode(context.Background(), client, *serviceURL,
					*enrollToken, "1.0.0")
				if enrollErr != nil {
					fatal("repository-node enroll", logx.ErrKey, enrollErr)
				}
				*nodeID, *token = enrolled.NodeID, enrolled.NodeToken
				if err := saveNodeState(statePath, enrolled); err != nil {
					logx.Warn("persist repository-node state failed", logx.ErrKey, err)
				}
				logx.Info("repository-node enrolled", "node_id", *nodeID)
			}
		}
		if *nodeID > 0 && strings.TrimSpace(*token) != "" {
			worker := &taskWorker{
				serviceURL: *serviceURL, nodeID: *nodeID, token: *token, root: *root,
				signingKey: *signingKey, signingPass: *signingPass, signingName: *signingName,
				client: client, version: "1.0.0",
			}
			async.GoSafe(func() {
				worker.run(context.Background())
			})
			logx.Info("repository-node task polling enabled", "service", *serviceURL, "node_id", *nodeID)
		}
	}
	if strings.TrimSpace(*token) == "" {
		fatal("missing -token or REPOSITORY_NODE_TOKEN (or use -enroll-token with -service-url)")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(*clientCA) != "" {
		pem, err := os.ReadFile(*clientCA)
		if err != nil {
			fatal("read client CA", logx.ErrKey, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			fatal("client CA file contains no certificate")
		}
		tlsConfig.ClientCAs = pool
		if *requireClientCert {
			tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	if strings.TrimSpace(*tlsCert) != "" || strings.TrimSpace(*tlsKey) != "" {
		if strings.TrimSpace(*tlsCert) == "" || strings.TrimSpace(*tlsKey) == "" {
			fatal("-tls-cert and -tls-key must both be set")
		}
		server.TLSConfig = tlsConfig
		logx.Info("repository-node listening", "addr", *listen, "network", "https", "root", *root)
		if err := server.ListenAndServeTLS(*tlsCert, *tlsKey); err != nil && err != http.ErrServerClosed {
			fatal("repository-node server exited", logx.ErrKey, err)
		}
		return
	}
	logx.Info("repository-node listening", "addr", *listen, "network", "http", "root", *root)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal("repository-node server exited", logx.ErrKey, err)
	}
}

func envUint64(name string) uint64 {
	value, _ := strconv.ParseUint(strings.TrimSpace(os.Getenv(name)), 10, 64)
	return value
}

func authorized(w http.ResponseWriter, r *http.Request, token string) bool {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Repository-Node-Token")), []byte(token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
