package ai

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
)

func configureAITestS3(t *testing.T) string {
	t.Helper()
	endpoint := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("BLOB_TEST_S3_ENDPOINT is not set")
	}
	bucket := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_BUCKET"))
	if bucket == "" {
		bucket = "tuxbuddy-blob-itest"
	}
	if err := blob.Configure(blob.Config{Driver: "s3", S3: blob.S3Config{
		Endpoint: endpoint, Bucket: bucket,
		Prefix:    "itest-ai-" + strings.ReplaceAll(t.Name(), "/", "-"),
		AccessKey: os.Getenv("BLOB_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("BLOB_TEST_S3_SECRET_KEY"),
		Region:    "us-east-1", UsePathStyle: true,
	}}); err != nil {
		t.Fatalf("configure blob s3: %v", err)
	}
	t.Cleanup(func() { _ = blob.Configure(blob.Config{}) })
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

// TestAIAttachmentS3Integration 会话附件在 S3 后端下的上传 / 文本注入 / 删除。
func TestAIAttachmentS3Integration(t *testing.T) {
	bucket := configureAITestS3(t)
	svc, admin, _ := setup(t, "")
	ctx := context.Background()
	session := seedLegacySession(t, ctx, admin.ID, "s3-attach")

	content := "hello s3 attachment"
	attachment, err := svc.UploadAttachment(ctx, admin, session.ID, "note.txt",
		"text/plain", int64(len(content)), strings.NewReader(content))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	row, err := svc.GetAttachment(ctx, admin, attachment.ID)
	if err != nil {
		t.Fatalf("get attachment: %v", err)
	}
	if !strings.HasPrefix(row.StoragePath, "s3://"+bucket+"/") {
		t.Fatalf("storage path = %q, want s3 ref", row.StoragePath)
	}

	// 进入模型上下文的文本读取走 blob.Open（对象存储流式读取）。
	data, note := svc.attachmentBytes(row)
	if note != "" || string(data) != content {
		t.Fatalf("attachmentBytes = %q (%s), want %q", data, note, content)
	}

	// 下载处理器使用同一 blob.Open 路径。
	rc, size, err := blob.Open(ctx, row.StoragePath)
	if err != nil || size != int64(len(content)) {
		t.Fatalf("blob.Open size=%d err=%v", size, err)
	}
	_ = rc.Close()

	// 删除后对象不在对象存储里。
	if err := svc.DeleteAttachment(ctx, admin, attachment.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := blob.Stat(ctx, row.StoragePath); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("Stat after delete = %v, want ErrNotFound", err)
	}
}
