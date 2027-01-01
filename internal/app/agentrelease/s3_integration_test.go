package agentrelease

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
)

func configureReleaseTestS3(t *testing.T) string {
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
		Prefix:    "itest-release-" + strings.ReplaceAll(t.Name(), "/", "-"),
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

// TestAgentReleaseS3Integration 清单与升级制品在 S3 后端下的发布 / 读取路径。
func TestAgentReleaseS3Integration(t *testing.T) {
	bucket := configureReleaseTestS3(t)
	svc := newTestService(t, nil)

	if _, _, err := svc.PublishManifest(validManifestJSON(t, "stable")); err != nil {
		t.Fatalf("publish manifest: %v", err)
	}
	raw, err := svc.GetManifest("stable")
	if err != nil || len(raw) == 0 {
		t.Fatalf("get manifest = %q, %v", raw, err)
	}
	if _, err := svc.GetManifest("beta"); err == nil {
		t.Fatal("expected not-found for unpublished channel")
	}

	payload := []byte("s3-agent-binary")
	if err := svc.PutArtifact("agent-9.9.9", int64(len(payload)), bytes.NewReader(payload)); err != nil {
		t.Fatalf("put artifact: %v", err)
	}
	ref, err := svc.ArtifactPath("agent-9.9.9")
	if err != nil {
		t.Fatalf("artifact path: %v", err)
	}
	if !strings.HasPrefix(ref, "s3://"+bucket+"/") {
		t.Fatalf("artifact ref = %q, want s3 ref", ref)
	}
	got, err := blob.ReadFile(context.Background(), ref)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("read artifact = %q, %v", got, err)
	}
	if _, err := svc.ArtifactPath("missing.bin"); err == nil {
		t.Fatal("expected not-found for missing artifact")
	}
}
