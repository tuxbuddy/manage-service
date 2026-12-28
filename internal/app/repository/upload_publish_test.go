package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Follow the reference from each generated index. Looking up the PackagePath
// directly would miss an index that advertises a non-existent location.
func indexedPayload(t *testing.T, store *Store, id uint64, revision, format string) (string, string) {
	t.Helper()
	if format == model.PackageFormatDEB {
		raw, err := store.ReadRevisionFile(id, revision, "dists/stable/main/binary-amd64/Packages")
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			if key, value, ok := strings.Cut(line, ": "); ok {
				fields[key] = value
			}
		}
		return fields["Filename"], fields["SHA256"]
	}
	raw, err := store.ReadRevisionFile(id, revision, "repodata/primary.xml.gz")
	if err != nil {
		t.Fatal(err)
	}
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
	for _, tc := range []struct{ format, arch, name string }{
		{model.PackageFormatRPM, "x86_64", "trial-1.0-1.el9.x86_64.rpm"},
		{model.PackageFormatDEB, "amd64", "trial_1.0-1_amd64.deb"},
	} {
		for _, variant := range []string{"new", "legacy"} {
			t.Run(tc.format+"/"+variant, func(t *testing.T) {
				svc, admin, projectID := newUploadTestEnv(t, ":memory:")
				ctx := context.Background()
				repo, err := svc.Create(ctx, admin, projectID, CreateInput{Name: "uploads", PackageFormat: tc.format, Arch: tc.arch, MirrorPath: "/trial"})
				if err != nil {
					t.Fatal(err)
				}
				body := []byte("isolated, non-executable test data")
				upload, err := svc.BeginPackageUpload(ctx, admin, repo.ID, PackageUploadInput{Filename: tc.name, Size: int64(len(body)), ChunkSize: int64(len(body))})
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
				if !bytes.Contains(fixture, []byte("packages/"+pkg.Location)) {
					t.Fatal("new upload metadata omitted the package directory")
				}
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
				for _, ref := range []string{"current", revisions[0].RevisionKey} {
					href, checksum := indexedPayload(t, svc.store, repo.ID, ref, tc.format)
					actual, err := svc.store.ReadRevisionFile(repo.ID, ref, href)
					if err != nil {
						t.Fatalf("%s index points to unreadable %q: %v", ref, href, err)
					}
					sum := sha256.Sum256(actual)
					if !bytes.Equal(body, actual) || checksum != hex.EncodeToString(sum[:]) || href != "packages/"+pkg.Location {
						t.Fatalf("%s: wrong payload, checksum or href: %q", ref, href)
					}
				}
				after, err := os.ReadFile(pkg.MetadataPath)
				if err != nil || !bytes.Equal(fixture, after) {
					t.Fatal("publication rewrote source metadata")
				}
			})
		}
	}
}
