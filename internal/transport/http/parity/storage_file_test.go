package parity

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
)

func TestParseByteRange(t *testing.T) {
	cases := []struct {
		header     string
		size       int64
		start, end int64
		ok         bool
	}{
		{"bytes=0-4", 10, 0, 4, true},
		{"bytes=5-", 10, 5, 9, true},
		{"bytes=-3", 10, 7, 9, true},
		{"bytes=5-999", 10, 5, 9, true},
		{"bytes=0-0", 10, 0, 0, true},
		{"bytes=10-", 10, 0, 0, false},
		{"bytes=4-2", 10, 0, 0, false},
		{"items=0-4", 10, 0, 0, false},
		{"bytes=-0", 10, 0, 0, false},
		{"bytes=0-4", 0, 0, 0, false},
	}
	for _, tc := range cases {
		start, end, ok := parseByteRange(tc.header, tc.size)
		if ok != tc.ok || (ok && (start != tc.start || end != tc.end)) {
			t.Fatalf("parseByteRange(%q, %d) = %d..%d ok=%v, want %d..%d ok=%v",
				tc.header, tc.size, start, end, ok, tc.start, tc.end, tc.ok)
		}
	}
}

// TestServeStorageFileObjectRef S3 引用经 serveStorageFile 流式转发，支持单段 Range。
func TestServeStorageFileObjectRef(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("BLOB_TEST_S3_ENDPOINT is not set")
	}
	bucket := strings.TrimSpace(os.Getenv("BLOB_TEST_S3_BUCKET"))
	if bucket == "" {
		bucket = "tuxbuddy-blob-itest"
	}
	if err := blob.Configure(blob.Config{Driver: "s3", S3: blob.S3Config{
		Endpoint: endpoint, Bucket: bucket, Prefix: "itest-parity",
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

	ctx := context.Background()
	ref := blob.NewSpace(t.TempDir(), "objects").Ref("serve.bin")
	if err := blob.WriteFile(ctx, ref, []byte("0123456789")); err != nil {
		t.Fatalf("write object: %v", err)
	}

	h := server.New()
	h.GET("/obj", func(ctx context.Context, c *app.RequestContext) {
		serveStorageFile(ctx, c, ref)
	})

	w := ut.PerformRequest(h.Engine, "GET", "/obj", nil)
	if got := w.Result().StatusCode(); got != 200 {
		t.Fatalf("status = %d, want 200", got)
	}
	if got := string(w.Result().Body()); got != "0123456789" {
		t.Fatalf("body = %q, want full object", got)
	}

	wRange := ut.PerformRequest(h.Engine, "GET", "/obj", nil,
		ut.Header{Key: "Range", Value: "bytes=2-5"})
	if got := wRange.Result().StatusCode(); got != 206 {
		t.Fatalf("range status = %d, want 206", got)
	}
	if got := string(wRange.Result().Body()); got != "2345" {
		t.Fatalf("range body = %q, want 2345", got)
	}
	if got := string(wRange.Result().Header.Peek("Content-Range")); got != "bytes 2-5/10" {
		t.Fatalf("Content-Range = %q", got)
	}

	// 缺失对象 → 404
	h.GET("/missing", func(ctx context.Context, c *app.RequestContext) {
		serveStorageFile(ctx, c, blob.NewSpace(t.TempDir(), "objects").Ref("nope.bin"))
	})
	wMiss := ut.PerformRequest(h.Engine, "GET", "/missing", nil)
	if got := wMiss.Result().StatusCode(); got != 404 {
		t.Fatalf("missing status = %d, want 404", got)
	}
}
