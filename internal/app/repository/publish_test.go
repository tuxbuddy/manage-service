package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// seedRPMPackages 直接在镜像目录写入两个 RPM 包及其原始 primary 元数据。
func seedRPMPackages(t *testing.T, env *testEnv, repositoryID uint64) {
	t.Helper()
	ctx := context.Background()
	type fixture struct {
		name, arch, version, release, fileName string
		payload                                []byte
	}
	fixtures := []fixture{
		{name: "bash", arch: "x86_64", version: "5.1.8", release: "6.el9",
			fileName: "Packages/bash-5.1.8-6.el9.x86_64.rpm", payload: []byte("rpm-bash-payload")},
		{name: "zstd", arch: "aarch64", version: "1.5.5", release: "1.el9",
			fileName: "Packages/zstd-1.5.5-1.el9.aarch64.rpm", payload: []byte("rpm-zstd-payload")},
	}
	pkgs := make([]*model.RepositoryPackage, 0, len(fixtures))
	for _, item := range fixtures {
		sum := sha256.Sum256(item.payload)
		payloadPath, err := env.repoSvc.store.PackagePath(repositoryID, item.fileName)
		if err != nil {
			t.Fatalf("payload path: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(payloadPath), 0o755); err != nil {
			t.Fatalf("mkdir payload: %v", err)
		}
		if err := os.WriteFile(payloadPath, item.payload, 0o644); err != nil {
			t.Fatalf("write payload: %v", err)
		}
		element := fmt.Sprintf(`<package type="rpm"><name>%s</name><arch>%s</arch>`+
			`<version epoch="0" ver="%s" rel="%s"/>`+
			`<checksum type="sha256" pkgid="YES">%s</checksum>`+
			`<summary>%s package</summary><size package="%d"/>`+
			`<location href="packages/%s"/></package>`, item.name, item.arch, item.version, item.release,
			hex.EncodeToString(sum[:]), item.name, len(item.payload), item.fileName)
		metadataPath, err := env.repoSvc.store.WriteMetadata(repositoryID, "rpm-"+item.name+".xml", []byte(element))
		if err != nil {
			t.Fatalf("write metadata: %v", err)
		}
		pkgs = append(pkgs, &model.RepositoryPackage{
			RepositoryID: repositoryID,
			Name:         item.name,
			Version:      item.version,
			Release:      item.release,
			Epoch:        "0",
			Arch:         item.arch,
			Location:     item.fileName,
			ChecksumType: "sha256",
			Checksum:     hex.EncodeToString(sum[:]),
			Size:         int64(len(item.payload)),
			Summary:      item.name + " package",
			MetadataPath: metadataPath,
		})
	}
	if err := db.GetDB().WithContext(ctx).Create(&pkgs).Error; err != nil {
		t.Fatalf("seed packages: %v", err)
	}
}

// seedDEBPackages 写入两个 DEB 包与已改写 Filename 的 deb822 段落。
func seedDEBPackages(t *testing.T, env *testEnv, repositoryID uint64) {
	t.Helper()
	type fixture struct {
		name, version, fileName string
		payload                 []byte
	}
	fixtures := []fixture{
		{name: "bash", version: "5.2.15-2", fileName: "pool/main/b/bash/bash_5.2.15-2_amd64.deb",
			payload: []byte("deb-bash-payload")},
		{name: "zstd", version: "1.5.5+dfsg2-2", fileName: "pool/main/z/zstd/zstd_1.5.5+dfsg2-2_amd64.deb",
			payload: []byte("deb-zstd-payload")},
	}
	pkgs := make([]*model.RepositoryPackage, 0, len(fixtures))
	for _, item := range fixtures {
		sum := sha256.Sum256(item.payload)
		payloadPath, err := env.repoSvc.store.PackagePath(repositoryID, item.fileName)
		if err != nil {
			t.Fatalf("payload path: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(payloadPath), 0o755); err != nil {
			t.Fatalf("mkdir payload: %v", err)
		}
		if err := os.WriteFile(payloadPath, item.payload, 0o644); err != nil {
			t.Fatalf("write payload: %v", err)
		}
		paragraph := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: amd64\n"+
			"Filename: packages/%s\nSize: %d\nSHA256: %s\nDescription: %s package\n\n",
			item.name, item.version, item.fileName, len(item.payload), hex.EncodeToString(sum[:]), item.name)
		metadataPath, err := env.repoSvc.store.WriteMetadata(repositoryID, "deb-"+item.name+".deb822", []byte(paragraph))
		if err != nil {
			t.Fatalf("write metadata: %v", err)
		}
		pkgs = append(pkgs, &model.RepositoryPackage{
			RepositoryID: repositoryID,
			Name:         item.name,
			Version:      item.version,
			Arch:         "amd64",
			Location:     item.fileName,
			ChecksumType: "sha256",
			Checksum:     hex.EncodeToString(sum[:]),
			Size:         int64(len(item.payload)),
			Summary:      item.name + " package",
			MetadataPath: metadataPath,
		})
	}
	if err := db.GetDB().Create(&pkgs).Error; err != nil {
		t.Fatalf("seed packages: %v", err)
	}
}

// writeTestSigningKey 生成临时 OpenPGP 私钥并指向配置。
func writeTestSigningKey(t *testing.T) *openpgp.Entity {
	t.Helper()
	entity, err := openpgp.NewEntity("manage-service", "test", "repo@example.test", nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var buf bytes.Buffer
	writer, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatalf("armor key: %v", err)
	}
	if err := entity.SerializePrivate(writer, nil); err != nil {
		t.Fatalf("serialize key: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close armor: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "signing-key.asc")
	if err := os.WriteFile(keyPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	conf.GlobalConfig.Repository.SigningKeyFile = keyPath
	conf.GlobalConfig.Repository.SigningKeyName = "test-key"
	return entity
}

func TestPublishRPMSigned(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	entity := writeTestSigningKey(t)

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	seedRPMPackages(t, env, repo.ID)

	task, err := env.repoSvc.Publish(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if task.Type != model.TaskTypeRepositoryPublish || task.Status != model.TaskStatusSuccess {
		t.Fatalf("unexpected publish task: %+v", task)
	}
	if !strings.Contains(task.Summary, "signed=true") {
		t.Fatalf("publish summary = %q", task.Summary)
	}

	revisions, total, _, _, err := env.repoSvc.ListRevisions(ctx, env.alice, repo.ID, 0, 0)
	if err != nil || total != 1 || len(revisions) != 1 {
		t.Fatalf("revisions = %+v total %d err %v", revisions, total, err)
	}
	revision := revisions[0]
	if !revision.Signed || revision.PackageCount != 2 || revision.SigningKeyName != "test-key" ||
		len(revision.MetadataSHA256) != 64 {
		t.Fatalf("unexpected revision: %+v", revision)
	}

	revisionDir, err := env.repoSvc.store.CurrentDir(repo.ID)
	if err != nil {
		t.Fatalf("current dir: %v", err)
	}
	repomd, err := os.ReadFile(filepath.Join(revisionDir, "repodata", "repomd.xml"))
	if err != nil {
		t.Fatalf("read repomd: %v", err)
	}
	signature, err := os.ReadFile(filepath.Join(revisionDir, "repodata", "repomd.xml.asc"))
	if err != nil {
		t.Fatalf("read signature: %v", err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(openpgp.EntityList{entity},
		bytes.NewReader(repomd), bytes.NewReader(signature), nil); err != nil {
		t.Fatalf("verify repomd signature: %v", err)
	}
	if !strings.Contains(string(repomd), "<revision>"+revision.RevisionKey+"</revision>") {
		t.Fatalf("repomd missing revision: %s", repomd)
	}

	primaryGz, err := os.ReadFile(filepath.Join(revisionDir, "repodata", "primary.xml.gz"))
	if err != nil {
		t.Fatalf("read primary: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(primaryGz))
	if err != nil {
		t.Fatalf("open primary: %v", err)
	}
	primary, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("read primary: %v", err)
	}
	if !strings.Contains(string(primary), `href="packages/Packages/bash-5.1.8-6.el9.x86_64.rpm"`) {
		t.Fatalf("primary href not rewritten: %s", primary)
	}

	key, err := os.ReadFile(filepath.Join(revisionDir, "keys", "RPM-GPG-KEY-test-key"))
	if err != nil {
		t.Fatalf("read public key: %v", err)
	}
	if !bytes.Contains(key, []byte("PGP PUBLIC KEY BLOCK")) {
		t.Fatalf("unexpected public key: %s", key)
	}

	config, err := env.repoSvc.NodeConfig(ctx, env.alice, repo.ID, "", "http://control.test:18080")
	if err != nil {
		t.Fatalf("node config: %v", err)
	}
	if config.PackageFormat != model.PackageFormatRPM || !config.Signed ||
		!strings.Contains(config.GPGKey, "PGP PUBLIC KEY BLOCK") {
		t.Fatalf("unexpected node config: %+v", config)
	}
	expectedBase := fmt.Sprintf("http://control.test:18080/repo/%d/current", repo.ID)
	if config.RevisionURL != expectedBase {
		t.Fatalf("revision url = %q, want %q", config.RevisionURL, expectedBase)
	}
	if len(config.Files) != 2 || !strings.Contains(config.Files[1].Content, "repo_gpgcheck=1") ||
		!strings.Contains(config.Files[1].Content, "baseurl="+expectedBase) {
		t.Fatalf("unexpected repo file: %+v", config.Files)
	}
	if len(config.Commands) == 0 || config.Commands[0] != "dnf makecache" {
		t.Fatalf("unexpected commands: %+v", config.Commands)
	}

	// 未签名的发布：没有 .asc，节点配置关闭 gpgcheck
	conf.GlobalConfig.Repository.SigningKeyFile = ""
	task, err = env.repoSvc.Publish(ctx, env.alice, repo.ID)
	if err != nil || task.Status != model.TaskStatusSuccess || !strings.Contains(task.Summary, "signed=false") {
		t.Fatalf("unsigned publish: %+v err %v", task, err)
	}
	unsignedDir, err := env.repoSvc.store.CurrentDir(repo.ID)
	if err != nil {
		t.Fatalf("current dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unsignedDir, "repodata", "repomd.xml.asc")); !os.IsNotExist(err) {
		t.Fatalf("unsigned revision contains signature: %v", err)
	}
	config, err = env.repoSvc.NodeConfig(ctx, env.alice, repo.ID, "", "http://control.test:18080")
	if err != nil || config.Signed || !strings.Contains(config.Files[0].Content, "gpgcheck=0") {
		t.Fatalf("unsigned node config: %+v err %v", config, err)
	}
}

func TestPublishDEBAndDistribution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	entity := writeTestSigningKey(t)

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, CreateInput{
		Name: "trixie main", PackageFormat: model.PackageFormatDEB, Arch: "amd64", MirrorPath: "/repo/debian/trixie",
	})
	if err != nil {
		t.Fatalf("create deb repo: %v", err)
	}
	seedDEBPackages(t, env, repo.ID)

	task, err := env.repoSvc.Publish(ctx, env.alice, repo.ID)
	if err != nil || task.Status != model.TaskStatusSuccess {
		t.Fatalf("publish deb: %+v err %v", task, err)
	}
	revisionDir, err := env.repoSvc.store.CurrentDir(repo.ID)
	if err != nil {
		t.Fatalf("current dir: %v", err)
	}
	release, err := os.ReadFile(filepath.Join(revisionDir, "dists", "stable", "Release"))
	if err != nil {
		t.Fatalf("read Release: %v", err)
	}
	if !strings.Contains(string(release), "SHA256:") ||
		!strings.Contains(string(release), "main/binary-amd64/Packages.gz") {
		t.Fatalf("unexpected Release: %s", release)
	}
	inRelease, err := os.ReadFile(filepath.Join(revisionDir, "dists", "stable", "InRelease"))
	if err != nil {
		t.Fatalf("read InRelease: %v", err)
	}
	block, _ := clearsign.Decode(inRelease)
	if block == nil {
		t.Fatal("InRelease is not clearsigned")
	}
	if _, err := block.VerifySignature(openpgp.EntityList{entity}, nil); err != nil {
		t.Fatalf("verify InRelease: %v", err)
	}
	if !bytes.Equal(block.Plaintext, release) {
		t.Fatal("InRelease plaintext does not match Release")
	}
	packages, err := os.ReadFile(filepath.Join(revisionDir, "dists", "stable", "main", "binary-amd64", "Packages"))
	if err != nil {
		t.Fatalf("read Packages: %v", err)
	}
	if !strings.Contains(string(packages), "Filename: packages/pool/main/b/bash/bash_5.2.15-2_amd64.deb") {
		t.Fatalf("Packages filename not mirrored: %s", packages)
	}

	config, err := env.repoSvc.NodeConfig(ctx, env.alice, repo.ID, "", "http://control.test:18080")
	if err != nil {
		t.Fatalf("deb node config: %v", err)
	}
	if config.PackageFormat != model.PackageFormatDEB || len(config.Files) != 2 ||
		!strings.Contains(config.Files[0].Path, "/usr/share/keyrings/") ||
		!strings.Contains(config.Files[1].Content, "signed-by=") ||
		!strings.Contains(config.Files[1].Content, "stable main") {
		t.Fatalf("unexpected deb node config: %+v", config)
	}

	agentSvc := agentapp.NewService()
	agent, err := agentSvc.Register(ctx, agentapp.RegisterInput{
		AgentUUID: "deb-agent-1", Hostname: "web-01", IP: "10.1.0.10", MAC: "aa:00:00:00:00:10",
		OSFamily: "debian", Arch: "amd64", AgentVersion: "0.1.0",
	})
	if err != nil {
		t.Fatalf("register agent: %v", err)
	}

	distributions, err := env.repoSvc.CreateDistribution(ctx, env.alice, repo.ID, CreateDistributionInput{
		AgentIDs: []uint64{agent.ID},
	})
	if err != nil || len(distributions) != 1 || distributions[0].Status != model.DistributionPending {
		t.Fatalf("create distribution: %+v err %v", distributions, err)
	}
	if distributions[0].RevisionKey == "" {
		t.Fatalf("distribution revision is empty: %+v", distributions[0])
	}

	agentConfigs, err := env.repoSvc.AgentRepositoryConfigs(ctx, agent.ID, "http://control.test:18080")
	if err != nil || len(agentConfigs) != 1 {
		t.Fatalf("agent configs: %+v err %v", agentConfigs, err)
	}
	agentConfig := agentConfigs[0]
	if agentConfig.Config == nil || agentConfig.Error != "" {
		t.Fatalf("agent config missing: %+v", agentConfig)
	}
	expectedPinned := fmt.Sprintf("http://control.test:18080/repo/%d/revisions/%s", repo.ID,
		distributions[0].RevisionKey)
	if agentConfig.Config.RevisionURL != expectedPinned {
		t.Fatalf("pinned revision url = %q, want %q", agentConfig.Config.RevisionURL, expectedPinned)
	}

	if err := env.repoSvc.AckDistribution(ctx, agent.ID, distributions[0].ID, "applied", "apt-get update ok"); err != nil {
		t.Fatalf("ack distribution: %v", err)
	}
	views, total, _, _, err := env.repoSvc.ListDistributions(ctx, env.alice, repo.ID, 0, 0)
	if err != nil || total != 1 || views[0].Status != model.DistributionApplied ||
		views[0].Message != "apt-get update ok" || views[0].AgentHostname != "web-01" {
		t.Fatalf("distributions = %+v total %d err %v", views, total, err)
	}

	// OS 家族不匹配的节点不能接 deb 仓库
	rpmAgent, err := agentSvc.Register(ctx, agentapp.RegisterInput{
		AgentUUID: "rpm-agent-1", Hostname: "db-01", MAC: "aa:00:00:00:00:11", OSFamily: "rhel", Arch: "x86_64",
	})
	if err != nil {
		t.Fatalf("register rpm agent: %v", err)
	}
	_, err = env.repoSvc.CreateDistribution(ctx, env.alice, repo.ID, CreateDistributionInput{
		AgentIDs: []uint64{rpmAgent.ID},
	})
	assertBizCode(t, err, apperrors.CodeBadRequest)
}

func TestGCRevisionsKeepsReferencedAndCurrent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	seedRPMPackages(t, env, repo.ID)
	for i := 0; i < 3; i++ {
		if task, err := env.repoSvc.Publish(ctx, env.alice, repo.ID); err != nil ||
			task.Status != model.TaskStatusSuccess {
			t.Fatalf("publish %d: %+v err %v", i, task, err)
		}
	}
	revisions, total, _, _, err := env.repoSvc.ListRevisions(ctx, env.alice, repo.ID, 0, 0)
	if err != nil || total != 3 {
		t.Fatalf("revisions = %+v total=%d err=%v", revisions, total, err)
	}
	oldest := revisions[len(revisions)-1]
	if err := db.GetDB().Create(&model.RepositoryDistribution{
		RepositoryID: repo.ID, RevisionID: oldest.ID, AgentID: 999,
		Status: model.DistributionApplied, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("create distribution: %v", err)
	}
	conf.GlobalConfig.Repository.RevisionKeep = 1
	removed, err := env.repoSvc.gcRevisionsKeep(ctx, repo.ID, 1)
	if err != nil || removed != 1 {
		t.Fatalf("gc removed=%d err=%v", removed, err)
	}
	remaining, total, _, _, err := env.repoSvc.ListRevisions(ctx, env.alice, repo.ID, 0, 0)
	if err != nil || total != 2 {
		t.Fatalf("remaining revisions = %+v total=%d err=%v", remaining, total, err)
	}
	foundReferenced := false
	for _, revision := range remaining {
		if revision.ID == oldest.ID {
			foundReferenced = true
		}
	}
	if !foundReferenced {
		t.Fatalf("referenced revision was deleted: %+v", remaining)
	}
}
