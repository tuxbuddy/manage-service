package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// workerTask 是控制面下发的任务。
type nodeState struct {
	NodeID    uint64 `json:"node_id"`
	NodeToken string `json:"node_token"`
}

func loadNodeState(path string) (*nodeState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state nodeState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func saveNodeState(path string, state *nodeState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func enrollNode(ctx context.Context, client *http.Client, serviceURL, token, version string) (*nodeState, error) {
	body, _ := json.Marshal(map[string]any{"token": token, "version": version})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(serviceURL, "/")+"/api/v1/repository-node/enroll", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var env serviceEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unexpected enroll response: %s", string(raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || env.Code != 0 {
		message := env.Message
		if message == "" {
			message = resp.Status
		}
		return nil, fmt.Errorf("%s", message)
	}
	var result struct {
		NodeID    uint64 `json:"node_id"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(env.Data, &result); err != nil {
		return nil, err
	}
	if result.NodeID == 0 || result.NodeToken == "" {
		return nil, fmt.Errorf("enroll returned empty credentials")
	}
	return &nodeState{NodeID: result.NodeID, NodeToken: result.NodeToken}, nil
}

type workerTask struct {
	ID       uint64          `json:"id"`
	TaskID   uint64          `json:"task_id"`
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Progress int             `json:"progress"`
}

// workerPayload 与 manage-service repository.NodeTaskPayload 对齐。
type workerPayload struct {
	Spec         repoapp.WorkerSpec         `json:"spec"`
	Name         string                     `json:"name"`
	Description  string                     `json:"description"`
	Packages     []*model.RepositoryPackage `json:"packages"`
	RepositoryID uint64                     `json:"repository_id"`
	Revision     string                     `json:"revision"`
	Files        []repoapp.NodeFileSpec     `json:"files"`
}

type workerResult struct {
	Packages       []*model.RepositoryPackage `json:"packages,omitempty"`
	Count          int                        `json:"count,omitempty"`
	Revision       string                     `json:"revision,omitempty"`
	PackageCount   int32                      `json:"package_count,omitempty"`
	Signed         bool                       `json:"signed,omitempty"`
	SigningKeyID   string                     `json:"signing_key_id,omitempty"`
	SigningKeyName string                     `json:"signing_key_name,omitempty"`
	OK             bool                       `json:"ok,omitempty"`
}

type taskWorker struct {
	serviceURL  string
	nodeID      uint64
	token       string
	root        string
	signingKey  string
	signingPass string
	signingName string
	client      *http.Client
	version     string
}

func (w *taskWorker) run(ctx context.Context) {
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	w.sendHeartbeat(ctx)
	w.claimOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			w.sendHeartbeat(ctx)
		case <-poll.C:
			w.claimOnce(ctx)
		}
	}
}

func (w *taskWorker) sendHeartbeat(ctx context.Context) {
	_, err := w.call(ctx, "/api/v1/repository-node/heartbeat", map[string]any{
		"node_id": w.nodeID, "version": w.version,
	})
	if err != nil && ctx.Err() == nil {
		logx.Warn("repository-node heartbeat failed", logx.ErrKey, err)
	}
}

func (w *taskWorker) claimOnce(ctx context.Context) {
	raw, err := w.call(ctx, "/api/v1/repository-node/tasks/claim", map[string]any{
		"node_id": w.nodeID, "limit": 3,
	})
	if err != nil {
		if ctx.Err() == nil {
			logx.Warn("claim repository-node tasks failed", logx.ErrKey, err)
		}
		return
	}
	var data struct {
		List []*workerTask `json:"list"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		logx.Warn("decode claimed tasks failed", logx.ErrKey, err)
		return
	}
	for _, task := range data.List {
		w.execute(ctx, task)
	}
}

func (w *taskWorker) execute(ctx context.Context, task *workerTask) {
	_, _ = w.call(ctx, fmt.Sprintf("/api/v1/repository-node/tasks/%d/heartbeat", task.ID),
		map[string]any{"node_id": w.nodeID, "progress": 30})
	// 长任务执行期间续租，避免 10 分钟租约被 reaper 回收后重复执行。
	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	async.GoSafe(func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_, _ = w.call(hbCtx, fmt.Sprintf("/api/v1/repository-node/tasks/%d/heartbeat", task.ID),
					map[string]any{"node_id": w.nodeID, "progress": 50})
			}
		}
	})
	result := &workerResult{}
	message := ""
	status := "success"
	fail := func(err error) {
		status, message = "failed", err.Error()
		logx.Error("repository task failed", "task_id", task.ID, "type", task.Type, logx.ErrKey, err)
	}
	var payload workerPayload
	if err := json.Unmarshal(task.Payload, &payload); err != nil {
		fail(fmt.Errorf("invalid payload: %w", err))
	} else {
		switch task.Type {
		case "repository_sync":
			packages, err := repoapp.WorkerSync(ctx, w.root, payload.Spec)
			if err != nil {
				fail(err)
				break
			}
			result.Packages, result.Count = packages, len(packages)
			message = fmt.Sprintf("synced %d packages", len(packages))
		case "repository_publish":
			signer, err := w.loadSigner()
			if err != nil {
				fail(err)
				break
			}
			revision, count, err := repoapp.WorkerPublish(w.root, payload.Spec,
				payload.Name, payload.Description, payload.Packages, signer)
			if err != nil {
				fail(err)
				break
			}
			result.Revision, result.PackageCount = revision, int32(count)
			message = fmt.Sprintf("published %s (%d packages)", revision, count)
			if signer != nil {
				result.Signed, result.SigningKeyID, result.SigningKeyName =
					true, signer.KeyID(), signer.KeyName()
			}
		case "repository_distribute":
			err := w.distribute(payload.RepositoryID, payload.Revision)
			if err != nil {
				fail(err)
				break
			}
			result.OK = true
			message = "distributed " + payload.Revision
		case "repository_migrate":
			count, err := w.migrate(ctx, payload.RepositoryID, payload.Files)
			if err != nil {
				fail(err)
				break
			}
			result.Count = count
			message = fmt.Sprintf("migrated %d files", count)
		default:
			fail(fmt.Errorf("unsupported task type %s", task.Type))
		}
	}
	body := map[string]any{
		"node_id": w.nodeID, "status": status, "message": message, "result": result,
	}
	if _, err := w.call(ctx, fmt.Sprintf("/api/v1/repository-node/tasks/%d/commit", task.ID), body); err != nil {
		logx.Warn("commit repository task failed", "task_id", task.ID, logx.ErrKey, err)
	}
}

func (w *taskWorker) loadSigner() (*repoapp.Signer, error) {
	if strings.TrimSpace(w.signingKey) == "" {
		return nil, nil
	}
	return repoapp.LoadSigner(w.signingKey, w.signingPass, w.signingName)
}

func (w *taskWorker) migrate(ctx context.Context, repositoryID uint64, files []repoapp.NodeFileSpec) (int, error) {
	if repositoryID == 0 || len(files) == 0 {
		return 0, fmt.Errorf("repository_id and files are required")
	}
	count := 0
	for _, file := range files {
		rel := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(file.Path, "/")))
		if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return count, fmt.Errorf("invalid file path %q", file.Path)
		}
		endpoint := fmt.Sprintf("%s/api/v1/repository-node/files?node_id=%d&repository_id=%d&path=%s",
			strings.TrimRight(w.serviceURL, "/"), w.nodeID, repositoryID, url.QueryEscape(file.Path))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return count, err
		}
		req.Header.Set("X-Repository-Node-Token", w.token)
		resp, err := w.client.Do(req)
		if err != nil {
			return count, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return count, fmt.Errorf("download %s: HTTP %d", file.Path, resp.StatusCode)
		}
		target := filepath.Join(w.root, "repos", strconv.FormatUint(repositoryID, 10), rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			_ = resp.Body.Close()
			return count, err
		}
		tmp := target + ".tmp"
		out, err := os.Create(tmp)
		if err != nil {
			_ = resp.Body.Close()
			return count, err
		}
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(out, hash), resp.Body)
		_ = resp.Body.Close()
		_ = out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return count, copyErr
		}
		if written != file.Size {
			_ = os.Remove(tmp)
			return count, fmt.Errorf("%s size mismatch: got %d want %d", file.Path, written, file.Size)
		}
		if file.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), file.SHA256) {
			_ = os.Remove(tmp)
			return count, fmt.Errorf("%s sha256 mismatch", file.Path)
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			return count, err
		}
		count++
	}
	return count, nil
}

func (w *taskWorker) distribute(repositoryID uint64, revision string) error {
	if repositoryID == 0 || revision == "" {
		return fmt.Errorf("repository_id and revision are required")
	}
	revisionDir := filepath.Join(w.root, "repos", fmt.Sprintf("%d", repositoryID), "revisions", revision)
	if info, err := os.Stat(revisionDir); err != nil || !info.IsDir() {
		return fmt.Errorf("revision %s not found on node", revision)
	}
	current := filepath.Join(w.root, "repos", fmt.Sprintf("%d", repositoryID), "current")
	_ = os.RemoveAll(current)
	return os.Symlink(filepath.Join("revisions", revision), current)
}

type serviceEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (w *taskWorker) call(ctx context.Context, path string, body any) (json.RawMessage, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(w.serviceURL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Repository-Node-Token", w.token)
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var env serviceEnvelope
	if len(data) > 0 {
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, fmt.Errorf("unexpected response (HTTP %d): %s", resp.StatusCode, string(data))
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || env.Code != 0 {
		message := env.Message
		if message == "" {
			message = resp.Status
		}
		return nil, fmt.Errorf("%s", message)
	}
	return env.Data, nil
}

func newServiceClient(serviceURL, caFile, clientCert, clientKey string, insecure bool) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure} //nolint:gosec
	if strings.TrimSpace(caFile) != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("service CA contains no certificate")
		}
		tlsConfig.RootCAs = pool
	}
	if strings.TrimSpace(clientCert) != "" || strings.TrimSpace(clientKey) != "" {
		if clientCert == "" || clientKey == "" {
			return nil, fmt.Errorf("service client cert and key must both be set")
		}
		cert, err := tls.LoadX509KeyPair(clientCert, clientKey)
		if err != nil {
			return nil, err
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{
		Timeout: 30 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: tlsConfig,
			Proxy: http.ProxyFromEnvironment},
	}, nil
}
