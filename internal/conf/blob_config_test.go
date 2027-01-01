package conf

import (
	"strings"
	"testing"
)

// TestBlobDriverDefaultsAndValidation 文件型数据存储后端：缺省 local，
// BLOB_DRIVER=s3 缺 endpoint/bucket 在 Load 期被拒。
func TestBlobDriverDefaultsAndValidation(t *testing.T) {
	t.Setenv("CONFIG_PATH", "")
	if err := InitWithDefault(); err != nil {
		t.Fatalf("InitWithDefault 失败: %v", err)
	}
	if got := strings.ToLower(GlobalConfig.Blob.Driver); got != "local" {
		t.Fatalf("blob.driver = %q, want local", got)
	}
	if !GlobalConfig.Blob.S3.UsePathStyle {
		t.Fatal("blob.s3.use_path_style 缺省应为 true")
	}
	if GlobalConfig.Blob.S3.Region != "us-east-1" {
		t.Fatalf("blob.s3.region = %q, want us-east-1", GlobalConfig.Blob.S3.Region)
	}

	t.Setenv("BLOB_DRIVER", "s3")
	if err := InitWithDefault(); err == nil {
		t.Fatal("BLOB_DRIVER=s3 缺 endpoint/bucket 应被拒绝")
	}

	t.Setenv("BLOB_S3_ENDPOINT", "http://minio:9000/")
	t.Setenv("BLOB_S3_BUCKET", "tuxbuddy-manage")
	t.Setenv("BLOB_S3_ACCESS_KEY", "ak")
	t.Setenv("BLOB_S3_SECRET_KEY", "sk")
	t.Setenv("BLOB_S3_PREFIX", "/pfx/")
	t.Setenv("BLOB_S3_USE_PATH_STYLE", "false")
	if err := InitWithDefault(); err != nil {
		t.Fatalf("valid s3 config rejected: %v", err)
	}
	cfg := GlobalConfig.Blob
	if cfg.Driver != "s3" || cfg.S3.Endpoint != "http://minio:9000" || cfg.S3.Bucket != "tuxbuddy-manage" {
		t.Fatalf("blob config = %+v", cfg)
	}
	if cfg.S3.AccessKey != "ak" || cfg.S3.SecretKey != "sk" {
		t.Fatalf("blob credentials not loaded: %+v", cfg.S3)
	}
	if cfg.S3.Prefix != "pfx" || cfg.S3.UsePathStyle {
		t.Fatalf("blob prefix/path-style = %+v", cfg.S3)
	}
}
