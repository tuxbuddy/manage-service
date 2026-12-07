package legacytrpc

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// normalizeLegacyBody 把旧 protobuf JSON 的常见包装/命名转成新 REST 的扁平 snake_case。
//
// 旧接口大量使用 `{spec:{...}}`、`{hierarchy:{...}}`、`{instance:{...}}` 包装，
// page_request 也嵌套分页；新 REST 使用扁平字段。这里只做结构归一化，
// 不做业务字段推断。
func normalizeLegacyBody(body map[string]any) map[string]any {
	if body == nil {
		return body
	}
	for _, wrapper := range []string{"spec", "hierarchy", "instance", "request", "repository", "user"} {
		nested, ok := body[wrapper].(map[string]any)
		if !ok {
			continue
		}
		for key, value := range nested {
			if _, exists := body[key]; !exists {
				body[key] = value
			}
		}
		delete(body, wrapper)
	}
	if pr, ok := body["page_request"].(map[string]any); ok {
		if _, exists := body["page"]; !exists {
			if page := numberValue(pr["page_number"]); page > 0 {
				body["page"] = page
			}
		}
		if _, exists := body["page_size"]; !exists {
			if size := numberValue(pr["page_size"]); size > 0 {
				body["page_size"] = size
			}
		}
	}
	aliases := map[string]string{
		"upstream_profile_id":         "profile_id",
		"application_profile_id":      "profile_id",
		"instance_id":                 "agent_id",
		"business_name":               "name",
		"responsible_person":          "responser",
		"default_include_packages":    "include_packages",
		"default_exclude_packages":    "exclude_packages",
		"target_agent_ids":            "agent_ids",
		"package_names":               "packages",
		"asset_ids":                   "agent_ids",
		"install_source_id":           "source_id",
		"node_artifact_id":            "artifact_id",
		"repository_node_artifact_id": "artifact_id",
		"source_repository_id":        "repository_id",
		"full_name":                   "display_name",
		"request_path":                "path",
	}
	for old, current := range aliases {
		if _, exists := body[current]; exists {
			continue
		}
		if value, ok := body[old]; ok && value != nil {
			body[current] = value
		}
	}
	if _, exists := body["arch"]; !exists {
		if value, ok := body["architecture"]; ok {
			body["arch"] = value
		} else if value, ok := body["expected_architecture"]; ok {
			body["arch"] = value
		}
	}
	if _, exists := body["kernel"]; !exists {
		if value, ok := body["kernel_version"]; ok {
			body["kernel"] = value
		} else if value, ok := body["kernel_releases"]; ok {
			body["kernel"] = firstLegacyItem(value)
		}
	}
	if _, exists := body["product_version"]; !exists {
		if value, ok := body["supported_versions"]; ok {
			body["product_version"] = firstLegacyItem(value)
		}
	}
	if _, exists := body["arch"]; !exists {
		if value, ok := body["supported_architectures"]; ok {
			body["arch"] = firstLegacyItem(value)
		}
	}
	if value, ok := body["arch"]; ok {
		body["arch"] = legacyArchValue(value)
	}
	if _, exists := body["package_format"]; !exists {
		if value, ok := body["package_format"]; ok {
			body["package_format"] = value
		}
	}
	return body
}

func firstLegacyItem(value any) any {
	switch typed := value.(type) {
	case []any:
		if len(typed) > 0 {
			return typed[0]
		}
	case []string:
		if len(typed) > 0 {
			return typed[0]
		}
	}
	return value
}

// legacyArchValue 把旧枚举（字符串或数字）转成新系统的 arch 字符串。
func legacyArchValue(value any) any {
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if text == "" {
			return value
		}
		upper := strings.ToUpper(text)
		switch {
		case strings.HasSuffix(upper, "X86_64"), strings.HasSuffix(upper, "AMD64"), upper == "X86_64":
			return "x86_64"
		case strings.HasSuffix(upper, "AARCH64"), strings.HasSuffix(upper, "ARM64"):
			return "aarch64"
		case strings.HasSuffix(upper, "NOARCH"):
			return "noarch"
		}
		return text
	}
	switch numberValue(value) {
	case 1:
		return "x86_64"
	case 2:
		return "aarch64"
	case 3:
		return "noarch"
	}
	return value
}

func legacyRepoType(value any) string {
	switch numberValue(value) {
	case 1:
		return "baseline"
	case 2:
		return "update"
	case 3:
		return "private"
	}
	return strings.ToLower(strings.TrimPrefix(stringValue(value), "REPOSITORY_TYPE_"))
}

func legacyGPGPolicy(value any) string {
	switch numberValue(value) {
	case 1:
		return "disabled"
	case 2:
		return "verify_package"
	case 3:
		return "audit"
	case 4:
		return "enforce"
	}
	return strings.ToLower(strings.TrimPrefix(stringValue(value), "REPOSITORY_GPG_POLICY_"))
}

func legacySyncMode(value any) string {
	switch numberValue(value) {
	case 1:
		return "mirror"
	case 2:
		return "append"
	}
	return strings.ToLower(strings.TrimPrefix(stringValue(value), "REPOSITORY_SYNC_MODE_"))
}

// resolveLegacyPath 在普通路径解析失败时，用旧请求里的从属 ID 反查 repository_id/agent_id。
func resolveLegacyPath(ctx context.Context, template string, body map[string]any) (string, bool) {
	if path, ok := resolvePath(template, body); ok {
		return path, true
	}
	if strings.Contains(template, "{repository_id}") && pathValue(body, "repository_id") == "" {
		if repositoryID := lookupRepositoryID(ctx, body); repositoryID > 0 {
			body["repository_id"] = repositoryID
		}
	}
	if strings.Contains(template, "{agent_id}") && pathValue(body, "agent_id") == "" {
		if agentID := lookupAgentID(ctx, body); agentID > 0 {
			body["agent_id"] = agentID
		}
	}
	if strings.Contains(template, "{package_id}") && pathValue(body, "package_id") == "" {
		repositoryID := numberValue(body["repository_id"])
		if packageID := lookupPackageID(ctx, repositoryID, body); packageID > 0 {
			body["package_id"] = packageID
		}
	}
	if strings.Contains(template, "{artifact_id}") && pathValue(body, "artifact_id") == "" {
		if artifactID, repositoryID := lookupArtifactID(ctx, body); artifactID > 0 {
			body["artifact_id"] = artifactID
			body["repository_id"] = repositoryID
		}
	}
	return resolvePath(template, body)
}

func lookupRepositoryID(ctx context.Context, body map[string]any) uint64 {
	for _, key := range []string{"repository_id", "source_repository_id", "repositoryId", "id"} {
		if value := numberValue(body[key]); value > 0 && key != "id" {
			return value
		}
	}
	if uploadID := numberValue(body["upload_id"]); uploadID > 0 {
		if row, err := dao.NewRepositoryUploadRepository().Get(ctx, uploadID); err == nil {
			return row.RepositoryID
		}
	}
	if taskID := numberValue(body["task_id"]); taskID > 0 {
		if row, err := dao.NewTaskRepository().GetByID(ctx, taskID); err == nil {
			return row.RepositoryID
		}
	}
	if distributionID := numberValue(body["distribution_id"]); distributionID > 0 {
		if row, err := dao.NewDistributionRepository().GetByID(ctx, distributionID); err == nil {
			return row.RepositoryID
		}
	}
	if analysisID := numberValue(body["analysis_id"]); analysisID > 0 {
		if row, err := dao.NewRepositoryAIRepository().Get(ctx, analysisID); err == nil {
			return row.RepositoryID
		}
	}
	if artifactID := numberValue(body["artifact_id"]); artifactID > 0 {
		if _, repositoryID := artifactByID(ctx, artifactID); repositoryID > 0 {
			return repositoryID
		}
	}
	return 0
}

func lookupAgentID(ctx context.Context, body map[string]any) uint64 {
	for _, key := range []string{"agent_id", "agentId", "instance_id"} {
		if value := numberValue(body[key]); value > 0 {
			return value
		}
	}
	for _, key := range []string{"ip", "instance_ip", "ip_address"} {
		ip := stringValue(body[key])
		if ip == "" {
			continue
		}
		if row, err := dao.NewAgentRepository().GetByIP(ctx, ip); err == nil {
			return row.ID
		}
	}
	for _, key := range []string{"sn", "uuid", "agent_uuid", "asset_id", "hostname"} {
		keyword := stringValue(body[key])
		if keyword == "" {
			continue
		}
		if id := lookupAgentByKeyword(ctx, keyword); id > 0 {
			return id
		}
	}
	return 0
}

func lookupAgentByKeyword(ctx context.Context, keyword string) uint64 {
	rows, _, err := dao.NewAgentRepository().List(ctx, 1, 20, "", keyword)
	if err != nil {
		return 0
	}
	keyword = strings.TrimSpace(keyword)
	for _, row := range rows {
		if strings.EqualFold(row.SN, keyword) || strings.EqualFold(row.AgentUUID, keyword) ||
			strings.EqualFold(row.AssetID, keyword) || strings.EqualFold(row.Hostname, keyword) ||
			strings.EqualFold(row.IP, keyword) {
			return row.ID
		}
	}
	if len(rows) > 0 {
		return rows[0].ID
	}
	return 0
}

func lookupPackageID(ctx context.Context, repositoryID uint64, body map[string]any) uint64 {
	if value := numberValue(body["package_id"]); value > 0 {
		return value
	}
	if repositoryID == 0 {
		return 0
	}
	var candidates []string
	for _, key := range []string{"nevra", "package_name", "name"} {
		if text := stringValue(body[key]); text != "" {
			candidates = append(candidates, text)
		}
	}
	if list, ok := body["nevras"].([]any); ok {
		for _, item := range list {
			if text := stringValue(item); text != "" {
				candidates = append(candidates, text)
			}
		}
	}
	if len(candidates) == 0 {
		return 0
	}
	rows, err := dao.NewPackageRepository().ListAll(ctx, repositoryID)
	if err != nil {
		return 0
	}
	for _, row := range rows {
		for _, candidate := range candidates {
			if matchesNEVRA(row.Name, row.Version, row.Release, row.Arch, candidate) {
				return row.ID
			}
		}
	}
	return 0
}

func matchesNEVRA(name, version, release, arch, candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	full := fmt.Sprintf("%s-%s-%s.%s", name, version, release, arch)
	if candidate == full || candidate == strings.TrimSuffix(full, "."+arch) {
		return true
	}
	if candidate == name {
		return true
	}
	prefix := fmt.Sprintf("%s-%s-%s", name, version, release)
	return strings.HasPrefix(candidate, prefix)
}

func artifactByID(ctx context.Context, id uint64) (*model.RepositoryNodeArtifact, uint64) {
	var row model.RepositoryNodeArtifact
	if err := db.GetDB().WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, 0
	}
	return &row, row.RepositoryID
}

func lookupArtifactID(ctx context.Context, body map[string]any) (uint64, uint64) {
	if id := numberValue(body["artifact_id"]); id > 0 {
		row, repoID := artifactByID(ctx, id)
		if row != nil {
			return id, repoID
		}
	}
	return 0, 0
}

// ---- 旧预览令牌 ----
//
// 旧接口的 preview/confirm 是两阶段流程，但新 REST 是无状态的。
// 兼容层把预览内容编码进带 HMAC 的 preview_id，confirm 时再解码执行，
// 这样不依赖进程内状态，也不会在重启后失效。

type legacyPreviewPayload struct {
	Kind         string           `json:"kind"`
	RepositoryID uint64           `json:"repository_id"`
	PackageIDs   []uint64         `json:"package_ids,omitempty"`
	AgentIDs     []uint64         `json:"agent_ids,omitempty"`
	Packages     []string         `json:"packages,omitempty"`
	Action       string           `json:"action,omitempty"`
	Nevras       []string         `json:"nevras,omitempty"`
	Rows         []map[string]any `json:"rows,omitempty"`
	ExpiresAt    int64            `json:"expires_at"`
}

func previewSecret() []byte {
	secret := ""
	if conf.GlobalConfig != nil {
		secret = strings.TrimSpace(conf.GlobalConfig.Auth.JWTSecret)
	}
	if secret == "" {
		secret = "legacy-trpc-preview"
	}
	return []byte(secret)
}

func encodeLegacyPreview(payload legacyPreviewPayload) (string, string) {
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, previewSecret())
	mac.Write(raw)
	token := base64.RawURLEncoding.EncodeToString(raw) + "." + hex.EncodeToString(mac.Sum(nil))
	return token, digest
}

func decodeLegacyPreview(token, digest string) (*legacyPreviewPayload, error) {
	parts := strings.SplitN(strings.TrimSpace(token), ".", 2)
	if len(parts) != 2 {
		return nil, errors.New("invalid preview token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid preview token")
	}
	expected, err := hex.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid preview token signature")
	}
	mac := hmac.New(sha256.New, previewSecret())
	mac.Write(raw)
	if !hmac.Equal(expected, mac.Sum(nil)) {
		return nil, errors.New("invalid preview token signature")
	}
	var payload legacyPreviewPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("invalid preview payload")
	}
	if payload.ExpiresAt > 0 && time.Now().Unix() > payload.ExpiresAt {
		return nil, errors.New("preview expired")
	}
	sum := sha256.Sum256(raw)
	if digest = strings.TrimSpace(digest); digest != "" && hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("preview digest mismatch")
	}
	return &payload, nil
}

// fetchLegacyUser 取当前登录用户 ID，用于预览 created_by 等字段；取不到时返回 0。
func fetchLegacyUser(ctx context.Context, token string) uint64 {
	raw, _, err := fetch(ctx, token, "GET", "/api/v1/auth/me", nil)
	if err != nil {
		return 0
	}
	var env struct {
		Data struct {
			User map[string]any `json:"user"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return 0
	}
	return numberValue(env.Data.User["id"])
}

func projectIDFromRepository(ctx context.Context, repositoryID uint64) uint64 {
	if repositoryID == 0 {
		return 0
	}
	row, err := dao.NewRepositoryRepository().GetByID(ctx, repositoryID)
	if err != nil {
		return 0
	}
	return row.ProjectID
}

func errRecordNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

func joinIDs(ids []uint64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.FormatUint(id, 10))
	}
	return strings.Join(parts, ",")
}

func legacyBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		parsed, _ := strconv.ParseBool(strings.TrimSpace(typed))
		return parsed
	}
	return numberValue(value) != 0
}
