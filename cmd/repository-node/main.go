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
	"crypto/subtle"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	listen := flag.String("listen", ":19090", "listen address")
	root := flag.String("root", "/data/repositories", "repository data root")
	token := flag.String("token", os.Getenv("REPOSITORY_NODE_TOKEN"), "node access token")
	flag.Parse()
	if strings.TrimSpace(*token) == "" {
		log.Fatal("missing -token or REPOSITORY_NODE_TOKEN")
	}
	if err := os.MkdirAll(*root, 0o755); err != nil {
		log.Fatalf("create root: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/v1/repository-node/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Repository-Node-Token")), []byte(*token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
	log.Printf("repository-node listening on %s, root=%s", *listen, *root)
	if err := http.ListenAndServe(*listen, mux); err != nil {
		log.Fatal(err)
	}
}
