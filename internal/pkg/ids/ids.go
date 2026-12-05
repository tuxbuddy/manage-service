// Package ids 提供路径 ID 解析。
package ids

import (
	"strconv"
	"strings"

	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
)

// Parse 解析正整数路径参数，非法时返回 400 业务错误。
func Parse(raw string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, apperrors.BadRequest("id must be a positive integer")
	}
	return id, nil
}
