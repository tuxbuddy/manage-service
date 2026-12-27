package tuxbuddy

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProjectKeys selects a rotating API key source for a trusted project.
// Providers should reject unknown projects without using a default key.
type ProjectKeys func(context.Context, int64) (APIKeySource, error)

// ProjectKeyDir reads one file named by canonical decimal project ID from an
// absolute, operator-controlled directory. os.Root confines symlink resolution
// to the mount, including Kubernetes' projected Secret rotation. No keys or
// directory handles are cached. The source reopens its file on each attempt.
func ProjectKeyDir(dir string) ProjectKeys {
	return func(ctx context.Context, id int64) (APIKeySource, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id <= 0 || !filepath.IsAbs(dir) || filepath.Dir(filepath.Clean(dir)) == filepath.Clean(dir) {
			return nil, ErrInvalidArgument
		}
		name := strconv.FormatInt(id, 10)
		source := APIKeySource(func(ctx context.Context) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				return "", ErrCredential
			}
			defer func() { _ = root.Close() }()
			info, err := root.Stat(name)
			if err != nil || !info.Mode().IsRegular() || info.Size() > 256 {
				return "", ErrCredential
			}
			file, err := root.Open(name)
			if err != nil {
				return "", ErrCredential
			}
			defer func() { _ = file.Close() }()
			return readKeyFile(file)
		})
		if _, err := source.Load(ctx); err != nil {
			return nil, err
		}
		return source, nil
	}
}

func readKeyFile(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", ErrCredential
	}
	b, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil || len(b) > 256 {
		return "", ErrCredential
	}
	return strings.TrimSpace(string(b)), nil
}
