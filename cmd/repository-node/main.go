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
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	repoapp "github.com/yi-nology/manage-service/internal/app/repository"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

func main() {
	listen := flag.String("listen", ":19090", "listen address")
	root := flag.String("root", "/data/repositories", "repository data root")
	token := flag.String("token", os.Getenv("REPOSITORY_NODE_TOKEN"), "node access token")
	signingKey := flag.String("signing-key", os.Getenv("REPOSITORY_SIGNING_KEY_FILE"), "optional OpenPGP signing key")
	signingPass := flag.String("signing-passphrase", os.Getenv("REPOSITORY_SIGNING_KEY_PASSPHRASE"), "signing key passphrase")
	signingName := flag.String("signing-name", "repository-node", "signing key name")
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
	log.Printf("repository-node listening on %s, root=%s", *listen, *root)
	if err := http.ListenAndServe(*listen, mux); err != nil {
		log.Fatal(err)
	}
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
