package artifact

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// configureTestS3 把全局 blob 后端切到测试用 S3（BLOB_TEST_S3_ENDPOINT 未设置时 skip）。
// 返回桶名；用例结束恢复本地后端。
func configureTestS3(t *testing.T) string {
	t.Helper()
	endpoint := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("BLOB_TEST_S3_ENDPOINT is not set")
	}
	bucket := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_BUCKET"))
	if bucket == "" {
		bucket = "tuxbuddy-blob-itest"
	}
	prefix := "itest-artifact-" + strings.ReplaceAll(t.Name(), "/", "-")
	if err := blob.Configure(blob.Config{Driver: "s3", S3: blob.S3Config{
		Endpoint: endpoint, Bucket: bucket, Prefix: prefix,
		AccessKey: os.Getenv("BLOB_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("BLOB_TEST_S3_SECRET_KEY"),
		Region:    "us-east-1", UsePathStyle: true,
	}}); err != nil {
		t.Fatalf("configure blob s3: %v", err)
	}
	t.Cleanup(func() { _ = blob.Configure(blob.Config{}) })
	// 桶不存在时建桶（已存在则忽略错误）。
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(),
		awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			os.Getenv("BLOB_TEST_S3_ACCESS_KEY"), os.Getenv("BLOB_TEST_S3_SECRET_KEY"), "")))
	if err == nil {
		client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		})
		_, _ = client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	}
	return bucket
}

// TestArtifactS3BackendIntegration 切到 S3 后：直传 / 分片上传 / 读取 / 删除 全走对象存储。
func TestArtifactS3BackendIntegration(t *testing.T) {
	bucket := configureTestS3(t)
	svc := setup(t)
	ctx := context.Background()
	op := &model.User{Username: "itest", IsSuperAdmin: true}

	payload := "artifact-s3-payload"
	art, err := svc.Save(ctx, op, 0, "itest.bin", "itest.bin", "application/octet-stream",
		strings.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !strings.HasPrefix(art.StoragePath, "s3://"+bucket+"/") {
		t.Fatalf("storage path = %q, want s3 ref", art.StoragePath)
	}
	rc, err := svc.Open(ctx, art)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != payload {
		t.Fatalf("Open body = %q, want %q", body, payload)
	}

	// 同内容同作用域复用同一 CAS 对象。
	dup, err := svc.Save(ctx, op, 0, "dup.bin", "dup.bin", "application/octet-stream",
		strings.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Save dup: %v", err)
	}
	if dup.ID != art.ID || dup.StoragePath != art.StoragePath {
		t.Fatalf("dup = %+v, want reuse of %+v", dup, art)
	}

	// 分片上传：分片落对象存储，完成时合并落 CAS。
	chunked := strings.Repeat("0123456789abcdef", 300)
	upload, err := svc.BeginUpload(ctx, op, 0, "chunked.bin", "chunked.bin",
		int64(len(chunked)), 1024)
	if err != nil {
		t.Fatalf("BeginUpload: %v", err)
	}
	for i := 0; i*1024 < len(chunked); i++ {
		end := (i + 1) * 1024
		if end > len(chunked) {
			end = len(chunked)
		}
		if _, err := svc.PutChunk(ctx, op, upload.ID, i, []byte(chunked[i*1024:end])); err != nil {
			t.Fatalf("PutChunk %d: %v", i, err)
		}
	}
	assembled, err := svc.CompleteUpload(ctx, op, upload.ID, "chunked.bin")
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if !strings.HasPrefix(assembled.StoragePath, "s3://"+bucket+"/") {
		t.Fatalf("chunked storage path = %q, want s3 ref", assembled.StoragePath)
	}
	rc2, err := svc.Open(ctx, assembled)
	if err != nil {
		t.Fatalf("Open chunked: %v", err)
	}
	gotChunked, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(gotChunked) != chunked {
		t.Fatalf("chunked content mismatch: got %d bytes, want %d", len(gotChunked), len(chunked))
	}

	// 删除后对象确实不在对象存储里。
	if err := svc.Delete(ctx, assembled.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := blob.Stat(ctx, assembled.StoragePath); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("Stat after delete = %v, want ErrNotFound", err)
	}
}
