// Package ids 提供路径 ID 解析。
package ids

import (
	"strconv"
	"strings"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// Parse 解析正整数路径参数，非法时返回 400 业务错误。
func Parse(raw string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, apperrors.BadRequest("id must be a positive integer")
	}
	return id, nil
}

// ParseProject 解析项目 ID 路径参数（错误文案点名 project_id）。
// repository/agent/command 三域的 ParseProjectID 语义单源。
func ParseProject(raw string) (uint64, error) {
	id, err := Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("project_id must be a positive integer")
	}
	return id, nil
}
