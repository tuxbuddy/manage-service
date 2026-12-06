package repository

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// WorkerSpec 是下发给远程 repository-node worker 的仓库定义。
type WorkerSpec struct {
	RepositoryID  uint64   `json:"repository_id"`
	PackageFormat string   `json:"package_format"`
	Arch          string   `json:"arch"`
	Sources       []string `json:"sources"`
}

// WorkerSync 在 worker 本地拉取上游并下载包体，返回包索引。
// 它不访问数据库，适合 repository-node 进程直接调用。
func WorkerSync(ctx context.Context, root string, spec WorkerSpec) ([]*model.RepositoryPackage, error) {
	if spec.RepositoryID == 0 {
		return nil, fmt.Errorf("repository_id is required")
	}
	if len(spec.Sources) == 0 {
		return nil, fmt.Errorf("sources is required")
	}
	store := NewStore(root, defaultMaxPackageBytes)
	client := &http.Client{Timeout: primaryFetchTimeout}
	downloadClient := &http.Client{Timeout: packageDownloadTimeout}
	var collected []*model.RepositoryPackage
	for _, source := range spec.Sources {
		var parsed []*parsedPackage
		var err error
		if spec.PackageFormat == model.PackageFormatDEB {
			parsed, err = fetchDEBPackages(ctx, client, source, spec.Arch, spec.RepositoryID)
		} else {
			parsed, err = fetchRPMPackages(ctx, client, source, spec.RepositoryID)
		}
		if err != nil {
			return nil, fmt.Errorf("sync %s: %w", source, err)
		}
		for _, candidate := range parsed {
			metaName := fmt.Sprintf("%s-%s.%s", candidate.metadataExt, hashBytes(candidate.metadata), candidate.metadataExt)
			metaPath, err := store.WriteMetadata(spec.RepositoryID, metaName, candidate.metadata)
			if err != nil {
				return nil, err
			}
			dest, err := store.PackagePath(spec.RepositoryID, candidate.pkg.Location)
			if err != nil {
				return nil, err
			}
			downloadCtx, cancel := context.WithTimeout(ctx, packageDownloadTimeout)
			_, err = store.Download(downloadCtx, downloadClient, candidate.pkg.UpstreamURL,
				candidate.pkg.ChecksumType, candidate.pkg.Checksum, candidate.pkg.Size, dest)
			cancel()
			if err != nil {
				continue
			}
			candidate.pkg.MetadataPath = metaPath
			candidate.pkg.Origin = "sync"
			collected = append(collected, candidate.pkg)
		}
	}
	return dedupePackageModels(collected), nil
}

// WorkerPublish 在 worker 本地生成发布版本，返回 revision key 与文件数。
func WorkerPublish(root string, spec WorkerSpec, name, description string,
	pkgs []*model.RepositoryPackage, signer *Signer,
) (string, int, error) {
	store := NewStore(root, defaultMaxPackageBytes)
	repo := &model.Repository{ID: spec.RepositoryID, Name: name, Description: description,
		PackageFormat: spec.PackageFormat, Arch: spec.Arch}
	revisionKey := newRevisionKey(time.Now())
	dir, err := store.RevisionDir(spec.RepositoryID, revisionKey)
	if err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	build, err := buildRevision(repo, pkgs, dir, revisionKey, signer)
	if err != nil {
		return "", 0, err
	}
	if err := store.LinkPayloads(spec.RepositoryID, dir, pkgs); err != nil {
		return "", 0, err
	}
	if err := store.SwitchCurrent(spec.RepositoryID, revisionKey); err != nil {
		return "", 0, err
	}
	return revisionKey, build.PackageCount, nil
}

func dedupePackageModels(pkgs []*model.RepositoryPackage) []*model.RepositoryPackage {
	seen := map[string]bool{}
	out := make([]*model.RepositoryPackage, 0, len(pkgs))
	for _, pkg := range pkgs {
		key := strings.Join([]string{pkg.Name, pkg.Version, pkg.Release, pkg.Arch}, "|")
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, pkg)
	}
	return out
}
