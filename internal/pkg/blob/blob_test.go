package blob

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func useLocal(t *testing.T) {
	t.Helper()
	if err := Configure(Config{}); err != nil {
		t.Fatalf("configure local: %v", err)
	}
	t.Cleanup(func() { _ = Configure(Config{}) })
}

func TestLocalSpaceRef(t *testing.T) {
	useLocal(t)
	root := t.TempDir()
	sp := NewSpace(root, "artifacts")
	if got, want := sp.Ref("objects/ab/abcd"), filepath.Join(root, "objects", "ab", "abcd"); got != want {
		t.Fatalf("local ref = %q, want %q", got, want)
	}
	// 前导斜杠与 .. 被收紧在根内
	if got := sp.Ref("/objects/../objects/x"); got != filepath.Join(root, "objects", "x") {
		t.Fatalf("cleaned local ref = %q", got)
	}
	if got := sp.Ref("../../etc/passwd"); got != filepath.Join(root, "etc", "passwd") {
		t.Fatalf("escaped local ref = %q", got)
	}
}

func TestS3SpaceRefNeedsNoNetwork(t *testing.T) {
	if err := Configure(Config{Driver: "s3", S3: S3Config{
		Endpoint: "http://127.0.0.1:1", Bucket: "bkt", Prefix: "/pfx/", UsePathStyle: true,
	}}); err != nil {
		t.Fatalf("configure s3: %v", err)
	}
	t.Cleanup(func() { _ = Configure(Config{}) })
	if !Enabled() || !IsObjectRef("s3://bkt/x") || IsObjectRef("/data/x") {
		t.Fatal("object ref predicates wrong")
	}
	sp := NewSpace("/unused", "artifacts")
	if got, want := sp.Ref("objects/ab/abcd"), "s3://bkt/pfx/artifacts/objects/ab/abcd"; got != want {
		t.Fatalf("s3 ref = %q, want %q", got, want)
	}
	if got := sp.Ref("../escape"); got != "s3://bkt/pfx/artifacts/escape" {
		t.Fatalf("cleaned s3 ref = %q", got)
	}
	if _, _, err := splitS3Ref("s3://bkt"); err == nil {
		t.Fatal("splitS3Ref accepted ref without key")
	}
}

func TestLocalObjectOps(t *testing.T) {
	useLocal(t)
	ctx := context.Background()
	root := t.TempDir()
	sp := NewSpace(root, "artifacts")

	// WriteFile + ReadFile + Stat
	ref := sp.Ref("objects/ab/abcd")
	if err := WriteFile(ctx, ref, []byte("hello")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := ReadFile(ctx, ref)
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	info, err := Stat(ctx, ref)
	if err != nil || info.Size != 5 {
		t.Fatalf("Stat = %+v, %v", info, err)
	}

	// PutFile 搬走临时文件
	tmp := filepath.Join(t.TempDir(), "upload.tmp")
	if err := os.WriteFile(tmp, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref2 := sp.Ref("objects/cd/cdef")
	if err := PutFile(ctx, ref2, tmp); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("PutFile left temp file behind: %v", err)
	}

	// Open 全量读取
	rc, size, err := Open(ctx, ref2)
	if err != nil || size != 10 {
		t.Fatalf("Open = size %d err %v", size, err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "0123456789" {
		t.Fatalf("Open body = %q", body)
	}

	// OpenRange 区间读取
	ranged, err := OpenRange(ctx, ref2, 2, 4)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	part, _ := io.ReadAll(ranged)
	_ = ranged.Close()
	if string(part) != "2345" {
		t.Fatalf("OpenRange body = %q", part)
	}

	// 缺失对象统一映射 ErrNotFound
	missing := sp.Ref("objects/zz/missing")
	if _, _, err := Open(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing err = %v", err)
	}
	if _, err := Stat(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing err = %v", err)
	}
	if _, err := ReadFile(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadFile missing err = %v", err)
	}

	// Delete / DeletePrefix
	if err := Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ReadFile(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadFile after delete err = %v", err)
	}
	if err := Delete(ctx, ref); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
	if err := DeletePrefix(ctx, sp.Ref("objects")); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "objects")); !os.IsNotExist(err) {
		t.Fatalf("DeletePrefix left dir: %v", err)
	}
}

// TestLegacyLocalRefStillReadableWithS3Configured 切到 s3 后，库里旧的本地
// 绝对路径仍能按本地文件读取（读按 ref 形态分派）。
func TestLegacyLocalRefStillReadableWithS3Configured(t *testing.T) {
	useLocal(t)
	ctx := context.Background()
	root := t.TempDir()
	sp := NewSpace(root, "artifacts")
	ref := sp.Ref("objects/ab/legacy")
	if err := WriteFile(ctx, ref, []byte("legacy")); err != nil {
		t.Fatal(err)
	}
	if err := Configure(Config{Driver: "s3", S3: S3Config{
		Endpoint: "http://127.0.0.1:1", Bucket: "bkt", UsePathStyle: true,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Configure(Config{}) })
	if got, err := ReadFile(ctx, ref); err != nil || !bytes.Equal(got, []byte("legacy")) {
		t.Fatalf("legacy ref read under s3 config = %q, %v", got, err)
	}
	// 新写入的 ref 是对象引用
	if got := sp.Ref("objects/new"); !strings.HasPrefix(got, "s3://bkt/") {
		t.Fatalf("new ref = %q, want s3 ref", got)
	}
}

// TestS3BackendIntegration 真 S3 兼容服务集成测试：设置 BLOB_TEST_S3_ENDPOINT
// 后运行（可加 BLOB_TEST_S3_ACCESS_KEY / BLOB_TEST_S3_SECRET_KEY /
// BLOB_TEST_S3_BUCKET / BLOB_TEST_S3_REGION）。用例自建随机前缀并清理。
func TestS3BackendIntegration(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("BLOB_TEST_S3_ENDPOINT is not set")
	}
	bucket := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_BUCKET"))
	if bucket == "" {
		bucket = "tuxbuddy-blob-itest"
	}
	accessKey := os.Getenv("BLOB_TEST_S3_ACCESS_KEY")
	secretKey := os.Getenv("BLOB_TEST_S3_SECRET_KEY")
	prefix := "itest-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + randomSuffix(t)

	if err := Configure(Config{Driver: "s3", S3: S3Config{
		Endpoint: endpoint, Bucket: bucket, Prefix: prefix,
		AccessKey: accessKey, SecretKey: secretKey,
		Region: "us-east-1", UsePathStyle: true,
	}}); err != nil {
		t.Fatalf("configure s3: %v", err)
	}
	t.Cleanup(func() { _ = Configure(Config{}) })

	ctx := context.Background()
	client, err := s3Client()
	if err != nil {
		t.Fatalf("s3 client: %v", err)
	}
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		// 已存在（BucketAlreadyOwnedByYou / BucketAlreadyExists）时忽略
		if !strings.Contains(strings.ToLower(err.Error()), "exists") &&
			!strings.Contains(strings.ToLower(err.Error()), "bucketalready") {
			t.Logf("CreateBucket (ignored): %v", err)
		}
	}

	sp := NewSpace(t.TempDir(), "artifacts")
	ref := sp.Ref("objects/ab/abcd")
	if !strings.HasPrefix(ref, "s3://"+bucket+"/"+prefix+"/artifacts/objects/ab/abcd") {
		t.Fatalf("ref = %q", ref)
	}

	// WriteFile / ReadFile / Stat
	if err := WriteFile(ctx, ref, []byte("hello-s3")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := ReadFile(ctx, ref)
	if err != nil || string(got) != "hello-s3" {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	info, err := Stat(ctx, ref)
	if err != nil || info.Size != int64(len("hello-s3")) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}

	// Open / OpenRange
	rc, size, err := Open(ctx, ref)
	if err != nil || size != int64(len("hello-s3")) {
		t.Fatalf("Open size=%d err=%v", size, err)
	}
	all, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(all) != "hello-s3" {
		t.Fatalf("Open body = %q", all)
	}
	ranged, err := OpenRange(ctx, ref, 1, 4)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	part, _ := io.ReadAll(ranged)
	_ = ranged.Close()
	if string(part) != "ello" {
		t.Fatalf("OpenRange = %q", part)
	}

	// PutFile 上传后删除本地临时文件
	tmp := filepath.Join(t.TempDir(), "upload.tmp")
	if err := os.WriteFile(tmp, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref2 := sp.Ref("uploads/7/000000.part")
	if err := PutFile(ctx, ref2, tmp); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("PutFile left tmp behind: %v", err)
	}
	if got, err := ReadFile(ctx, ref2); err != nil || string(got) != "0123456789" {
		t.Fatalf("ReadFile(PutFile) = %q, %v", got, err)
	}

	// 缺失映射 ErrNotFound
	missing := sp.Ref("objects/zz/missing")
	if _, _, err := Open(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing err = %v", err)
	}
	if _, err := Stat(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing err = %v", err)
	}

	// Delete / DeletePrefix
	if err := Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := Stat(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after delete err = %v", err)
	}
	if err := DeletePrefix(ctx, sp.Ref("uploads")); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if _, err := Stat(ctx, ref2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after DeletePrefix err = %v", err)
	}
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(buf)
}
