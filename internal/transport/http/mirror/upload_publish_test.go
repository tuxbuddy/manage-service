package mirror

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// Follow the reference from each generated index. Looking up the PackagePath
// directly would miss an index that advertises a non-existent location.
func indexedPayload(t *testing.T, get func(string) []byte, format string) (string, string) {
	t.Helper()
	if format == model.PackageFormatDEB {
		raw := get("dists/stable/main/binary-amd64/Packages")
		fields := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			if key, value, ok := strings.Cut(line, ": "); ok {
				fields[key] = value
			}
		}
		return fields["Filename"], fields["SHA256"]
	}
	raw := get("repodata/primary.xml.gz")
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	data, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Entries []struct {
			Location struct {
				Href string `xml:"href,attr"`
			} `xml:"location"`
			Checksum string `xml:"checksum"`
		} `xml:"package"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 1 {
		t.Fatalf("index entries: %d", len(doc.Entries))
	}
	return doc.Entries[0].Location.Href, doc.Entries[0].Checksum
}

func TestUploadedPayloadFromPublishedIndex(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{
			JWTSecret:            rand.Text(),
			TokenTTLHours:        1,
			AdminInitialPassword: "T8!" + rand.Text(),
		},
		Repository: conf.RepositoryConfig{PublishRoot: t.TempDir(), DownloadWorkers: 2},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	if _, err := authsvc.NewService().EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	project, err := projectsvc.NewService().Create(ctx, admin, "镜像取包测试", "upload-mirror", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	svc := repository.NewService()
	projectID := project.ID
	h := server.New()
	NewHandler(repository.NewStore(conf.GlobalConfig.Repository.PublishRoot, 0)).Register(h)

	for _, tc := range []struct{ format, arch, name string }{
		{model.PackageFormatRPM, "x86_64", "trial-1.0-1.el9.x86_64.rpm"},
		{model.PackageFormatDEB, "amd64", "trial_1.0-1_amd64.deb"},
	} {
		for _, variant := range []string{"new", "legacy"} {
			t.Run(tc.format+"/"+variant, func(t *testing.T) {
				repo, err := svc.Create(ctx, admin, projectID, repository.CreateInput{Name: tc.format + "-" + variant, PackageFormat: tc.format, Arch: tc.arch, MirrorPath: "/trial-" + tc.format + "-" + variant})
				if err != nil {
					t.Fatal(err)
				}
				body := []byte("isolated, non-executable test data")
				upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, repository.PackageUploadInput{Filename: tc.name, Size: int64(len(body)), ChunkSize: int64(len(body))})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.PutPackageChunk(ctx, admin, repo.ID, upload.ID, 0, body); err != nil {
					t.Fatal(err)
				}
				pkg, err := svc.CompletePackageUpload(ctx, admin, repo.ID, upload.ID)
				if err != nil {
					t.Fatal(err)
				}
				if pkg.Origin != "upload" || !strings.HasPrefix(pkg.Location, "uploads/") {
					t.Fatalf("bad stored location: %q", pkg.Location)
				}
				fixture, err := os.ReadFile(pkg.MetadataPath)
				if err != nil {
					t.Fatal(err)
				}
				validNewRef := bytes.Contains(fixture, []byte("packages/"+pkg.Location))
				if variant == "legacy" {
					// Pre-fix uploads used paths relative to the package store.
					fixture = bytes.ReplaceAll(fixture, []byte("packages/uploads/"), []byte("uploads/"))
					if err = os.WriteFile(pkg.MetadataPath, fixture, 0600); err != nil {
						t.Fatal(err)
					}
				}
				task, err := svc.Publish(ctx, admin, repo.ID)
				if err != nil || task.Status != model.TaskStatusSuccess {
					t.Fatalf("publish: %v, %v", task, err)
				}
				revisions, _, _, _, err := svc.ListRevisions(ctx, admin, repo.ID, 0, 0)
				if err != nil || len(revisions) != 1 {
					t.Fatalf("revisions: %d, %v", len(revisions), err)
				}
				for _, ref := range []string{"current", "revisions/" + revisions[0].RevisionKey} {
					t.Run(ref, func(t *testing.T) {
						base := fmt.Sprintf("/repo/%d/%s/", repo.ID, ref)
						get := func(path string) []byte {
							t.Helper()
							rec := ut.PerformRequest(h.Engine, http.MethodGet, base+path, nil)
							if rec.Code != http.StatusOK {
								t.Fatalf("GET %s%s: HTTP %d", base, path, rec.Code)
							}
							return rec.Body.Bytes()
						}
						href, checksum := indexedPayload(t, get, tc.format)
						actual := get(href)
						sum := sha256.Sum256(actual)
						if !bytes.Equal(actual, body) || checksum != hex.EncodeToString(sum[:]) || href != "packages/"+pkg.Location {
							t.Fatalf("wrong body, checksum or href: %q", href)
						}
						if r := ut.PerformRequest(h.Engine, http.MethodGet, base+pkg.Location, nil); r.Code != http.StatusNotFound {
							t.Fatalf("unpublished path unexpectedly served: %d", r.Code)
						}
					})
				}
				if !validNewRef {
					t.Error("new upload metadata omitted the package directory")
				}
				after, err := os.ReadFile(pkg.MetadataPath)
				if err != nil || !bytes.Equal(fixture, after) {
					t.Fatal("publication rewrote source metadata")
				}
			})
		}
	}
}
