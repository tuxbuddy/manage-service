package repository

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/oekit/pkg/encoding"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const maxPackageMetadataBytes = 64 << 20

// revisionFile 是发布版本内的一个文件及其摘要。
type revisionFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type revisionBuild struct {
	PackageCount   int
	Signed         bool
	SigningKeyID   string
	SigningKeyName string
	MetadataSHA256 string
	Files          []revisionFile
}

// buildRevision 按包格式生成发布元数据；dir 是已创建的版本暂存目录。
func buildRevision(repo *model.Repository, pkgs []*model.RepositoryPackage, dir, revisionKey string,
	signer *Signer,
) (*revisionBuild, error) {
	switch repo.PackageFormat {
	case model.PackageFormatRPM:
		return buildRPMRevision(repo, pkgs, dir, revisionKey, signer)
	case model.PackageFormatDEB:
		return buildDEBRevision(repo, pkgs, dir, revisionKey, signer)
	default:
		return nil, fmt.Errorf("unsupported package format %q", repo.PackageFormat)
	}
}

// buildRPMRevision 生成 repodata/primary.xml.gz 与 repomd.xml，并按需签名。
func buildRPMRevision(repo *model.Repository, pkgs []*model.RepositoryPackage, dir, revisionKey string,
	signer *Signer,
) (*revisionBuild, error) {
	var primary bytes.Buffer
	primary.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	primary.WriteString(fmt.Sprintf(
		`<metadata xmlns="http://linux.duke.edu/metadata/common" xmlns:rpm="http://linux.duke.edu/metadata/rpm" packages="%d">`+"\n",
		len(pkgs)))
	for _, pkg := range pkgs {
		element, err := readPackageMetadata(pkg, model.PackageFormatRPM)
		if err != nil {
			return nil, err
		}
		primary.Write(element)
		primary.WriteString("\n")
	}
	primary.WriteString("</metadata>\n")

	gzData, err := gzipBytes(primary.Bytes())
	if err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(dir, "repodata", "primary.xml.gz"), gzData); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	repomd := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<repomd xmlns="http://linux.duke.edu/metadata/repo" xmlns:rpm="http://linux.duke.edu/metadata/rpm">
  <revision>%s</revision>
  <data type="primary">
    <checksum type="sha256">%s</checksum>
    <open-checksum type="sha256">%s</open-checksum>
    <location href="repodata/primary.xml.gz"/>
    <timestamp>%d</timestamp>
    <size>%d</size>
    <open-size>%d</open-size>
  </data>
</repomd>
`, escapeXMLText(revisionKey), sha256Hex(gzData), sha256Hex(primary.Bytes()), now.Unix(),
		len(gzData), primary.Len())
	repomdPath := filepath.Join(dir, "repodata", "repomd.xml")
	if err := writeFile(repomdPath, []byte(repomd)); err != nil {
		return nil, err
	}

	result := &revisionBuild{
		PackageCount:   len(pkgs),
		MetadataSHA256: sha256Hex([]byte(repomd)),
		Files: []revisionFile{
			fileRecord("repodata/primary.xml.gz", gzData),
			fileRecord("repodata/repomd.xml", []byte(repomd)),
		},
	}
	if signer != nil {
		signature, err := signer.DetachSign([]byte(repomd))
		if err != nil {
			return nil, err
		}
		if err := writeFile(filepath.Join(dir, "repodata", "repomd.xml.asc"), signature); err != nil {
			return nil, err
		}
		result.Files = append(result.Files, fileRecord("repodata/repomd.xml.asc", signature))
		result.Signed = true
		result.SigningKeyID = signer.KeyID()
		result.SigningKeyName = signer.KeyName()
		keyFiles, err := writeSigningKeys(dir, signer, "RPM-GPG-KEY-"+signer.KeyName())
		if err != nil {
			return nil, err
		}
		result.Files = append(result.Files, keyFiles...)
	}
	return result, nil
}

// buildDEBRevision 按 suite/component 生成 dists/<suite>/<component>/Packages 与 Release。
func buildDEBRevision(repo *model.Repository, pkgs []*model.RepositoryPackage, dir, revisionKey string,
	signer *Signer,
) (*revisionBuild, error) {
	arch := debArch(repo.Arch)
	if arch == "" || strings.ContainsAny(arch, `/\`) {
		return nil, fmt.Errorf("invalid debian architecture %q", repo.Arch)
	}
	groups := map[string]map[string][]*model.RepositoryPackage{}
	for _, pkg := range pkgs {
		suite := strings.TrimSpace(pkg.Suite)
		if suite == "" {
			suite = "stable"
		}
		component := strings.TrimSpace(pkg.Component)
		if component == "" {
			component = "main"
		}
		if groups[suite] == nil {
			groups[suite] = map[string][]*model.RepositoryPackage{}
		}
		groups[suite][component] = append(groups[suite][component], pkg)
	}
	suites := make([]string, 0, len(groups))
	for suite := range groups {
		suites = append(suites, suite)
	}
	sort.Strings(suites)

	result := &revisionBuild{PackageCount: len(pkgs)}
	var releaseDigest bytes.Buffer
	for _, suite := range suites {
		componentGroups := groups[suite]
		components := make([]string, 0, len(componentGroups))
		for component := range componentGroups {
			components = append(components, component)
		}
		sort.Strings(components)
		releaseFiles := make([]struct {
			path string
			data []byte
		}, 0)
		for _, component := range components {
			var packages bytes.Buffer
			for _, pkg := range componentGroups[component] {
				paragraph, err := readPackageMetadata(pkg, model.PackageFormatDEB)
				if err != nil {
					return nil, err
				}
				packages.Write(bytes.TrimRight(paragraph, "\n"))
				packages.WriteString("\n\n")
			}
			raw := packages.Bytes()
			gzData, err := gzipBytes(raw)
			if err != nil {
				return nil, err
			}
			relativePackages := filepath.ToSlash(filepath.Join(component, "binary-"+arch, "Packages"))
			packagesPath := filepath.Join(dir, "dists", suite, filepath.FromSlash(relativePackages))
			if err := writeFile(packagesPath, raw); err != nil {
				return nil, err
			}
			if err := writeFile(packagesPath+".gz", gzData); err != nil {
				return nil, err
			}
			releaseFiles = append(releaseFiles,
				struct {
					path string
					data []byte
				}{path: relativePackages, data: raw},
				struct {
					path string
					data []byte
				}{path: relativePackages + ".gz", data: gzData},
			)
			result.Files = append(result.Files,
				fileRecord(filepath.ToSlash(filepath.Join("dists", suite, relativePackages)), raw),
				fileRecord(filepath.ToSlash(filepath.Join("dists", suite, relativePackages+".gz")), gzData))
		}
		release := buildDebRelease(repo, suite, arch, components, releaseFiles)
		releasePath := filepath.Join(dir, "dists", suite, "Release")
		if err := writeFile(releasePath, []byte(release)); err != nil {
			return nil, err
		}
		releaseDigest.WriteString(release)
		result.Files = append(result.Files,
			fileRecord(filepath.ToSlash(filepath.Join("dists", suite, "Release")), []byte(release)))
		if signer != nil {
			clearSigned, err := signer.ClearSign([]byte(release))
			if err != nil {
				return nil, err
			}
			detached, err := signer.DetachSign([]byte(release))
			if err != nil {
				return nil, err
			}
			if err := writeFile(filepath.Join(dir, "dists", suite, "InRelease"), clearSigned); err != nil {
				return nil, err
			}
			if err := writeFile(filepath.Join(dir, "dists", suite, "Release.gpg"), detached); err != nil {
				return nil, err
			}
			result.Files = append(result.Files,
				fileRecord(filepath.ToSlash(filepath.Join("dists", suite, "InRelease")), clearSigned),
				fileRecord(filepath.ToSlash(filepath.Join("dists", suite, "Release.gpg")), detached))
		}
	}
	result.MetadataSHA256 = sha256Hex(releaseDigest.Bytes())
	if signer != nil {
		result.Signed = true
		result.SigningKeyID = signer.KeyID()
		result.SigningKeyName = signer.KeyName()
		keyFiles, err := writeSigningKeys(dir, signer, signer.KeyName()+".asc")
		if err != nil {
			return nil, err
		}
		result.Files = append(result.Files, keyFiles...)
	}
	return result, nil
}

// buildDebRelease 生成 Release 文件（含 MD5Sum 与 SHA256 段）。
func buildDebRelease(repo *model.Repository, suite, arch string, components []string, files []struct {
	path string
	data []byte
}) string {
	var b strings.Builder
	label := strings.ReplaceAll(strings.TrimSpace(repo.Name), "\n", " ")
	description := strings.ReplaceAll(strings.TrimSpace(repo.Description), "\n", " ")
	if description == "" {
		description = label
	}
	b.WriteString("Origin: manage-service\n")
	fmt.Fprintf(&b, "Label: %s\n", label)
	fmt.Fprintf(&b, "Suite: %s\n", suite)
	fmt.Fprintf(&b, "Codename: %s\n", suite)
	fmt.Fprintf(&b, "Date: %s\n", time.Now().UTC().Format(time.RFC1123))
	fmt.Fprintf(&b, "Architectures: %s\n", arch)
	fmt.Fprintf(&b, "Components: %s\n", strings.Join(components, " "))
	fmt.Fprintf(&b, "Description: %s\n", description)
	b.WriteString("MD5Sum:\n")
	for _, file := range files {
		sum := md5.Sum(file.data)
		fmt.Fprintf(&b, " %s %16d %s\n", hex.EncodeToString(sum[:]), len(file.data), file.path)
	}
	b.WriteString("SHA256:\n")
	for _, file := range files {
		fmt.Fprintf(&b, " %s %16d %s\n", sha256Hex(file.data), len(file.data), file.path)
	}
	return b.String()
}

func writeSigningKeys(dir string, signer *Signer, publicName string) ([]revisionFile, error) {
	key := signer.PublicKey()
	files := make([]revisionFile, 0, 2)
	targets := map[string][]byte{
		filepath.ToSlash(filepath.Join("keys", publicName)): key,
	}
	// 两种格式都额外提供 keys/<name>.asc，便于节点配置统一引用。
	alternate := filepath.ToSlash(filepath.Join("keys", signer.KeyName()+".asc"))
	if _, ok := targets[alternate]; !ok {
		targets[alternate] = key
	}
	for rel, data := range targets {
		if err := writeFile(filepath.Join(dir, filepath.FromSlash(rel)), data); err != nil {
			return nil, err
		}
		files = append(files, fileRecord(rel, data))
	}
	return files, nil
}

func readPackageMetadata(pkg *model.RepositoryPackage, format string) ([]byte, error) {
	if strings.TrimSpace(pkg.MetadataPath) == "" {
		return nil, fmt.Errorf("package %s-%s has no preserved metadata; re-sync the repository", pkg.Name, pkg.Version)
	}
	data, err := os.ReadFile(pkg.MetadataPath)
	if err != nil {
		return nil, fmt.Errorf("read metadata of %s: %w", pkg.Name, err)
	}
	if len(data) > maxPackageMetadataBytes {
		return nil, fmt.Errorf("metadata of %s exceeds %d bytes", pkg.Name, maxPackageMetadataBytes)
	}
	if pkg.Origin != "upload" {
		return data, nil
	}
	// Older upload metadata used uploads/... instead of packages/uploads/...
	// Rebuild the reference from the same key LinkPayloads uses, in memory,
	// before generating checksums and signatures. Never edit an old revision.
	location, err := cleanRelativePath(pkg.Location)
	if err != nil || strings.ContainsAny(pkg.Location, "\r\n") {
		return nil, fmt.Errorf("invalid upload location for %s", pkg.Name)
	}
	href := "packages/" + location
	switch format {
	case model.PackageFormatRPM:
		return rewriteLocationHref(data, href)
	case model.PackageFormatDEB:
		text, err := rewriteDebFilename(string(data), href)
		return []byte(text), err
	default:
		return nil, fmt.Errorf("unsupported upload format %q", format)
	}
}

// VerifyPayloads 确认索引中的包体与元数据都在镜像目录内。
func (st *Store) VerifyPayloads(repositoryID uint64, pkgs []*model.RepositoryPackage) error {
	for _, pkg := range pkgs {
		path, err := st.PackagePath(repositoryID, pkg.Location)
		if err != nil {
			return fmt.Errorf("package %s: %w", pkg.Name, err)
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("package %s is missing from the mirror (re-sync required)", pkg.Name)
		}
		if pkg.Size > 0 && info.Size() != pkg.Size {
			return fmt.Errorf("package %s size mismatch in mirror (re-sync required)", pkg.Name)
		}
		if strings.TrimSpace(pkg.MetadataPath) == "" {
			return fmt.Errorf("package %s has no preserved metadata (re-sync required)", pkg.Name)
		}
	}
	return nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	writer.Header.ModTime = time.Unix(0, 0)
	if _, err := writer.Write(data); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func fileRecord(rel string, data []byte) revisionFile {
	return revisionFile{Path: filepath.ToSlash(rel), SHA256: sha256Hex(data), Size: int64(len(data))}
}

func sha256Hex(data []byte) string {
	return encoding.Sha256Hex(data)
}

func escapeXMLText(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(value)
}
