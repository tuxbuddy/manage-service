package blob

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// s3Backend 是启用对象存储后的全局客户端与默认写入位置。
type s3Backend struct {
	client *s3.Client
	bucket string
	prefix string
}

var (
	globalMu sync.RWMutex
	globalS3 *s3Backend
)

func newS3Backend(c S3Config) (*s3Backend, error) {
	endpoint := strings.TrimSpace(c.Endpoint)
	bucket := strings.TrimSpace(c.Bucket)
	if endpoint == "" {
		return nil, errors.New("blob: s3 endpoint is required")
	}
	if bucket == "" {
		return nil, errors.New("blob: s3 bucket is required")
	}
	region := strings.TrimSpace(c.Region)
	if region == "" {
		region = "us-east-1"
	}
	loadOpts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if c.AccessKey != "" || c.SecretKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, "")))
	}
	if c.InsecureSkipVerify {
		httpClient := &http.Client{Transport: &http.Transport{
			//nolint:gosec // 显式配置的自签证书场景（BLOB_S3_INSECURE_SKIP_VERIFY=true）。
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}}
		loadOpts = append(loadOpts, awsconfig.WithHTTPClient(httpClient))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("blob: load aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = c.UsePathStyle
		// 与 S3 兼容实现（MinIO / SeaweedFS 等）互通：只在必需时才计算、
		// 校验 checksum，避免默认的 aws-chunked 流式签名被第三方实现拒绝。
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &s3Backend{client: client, bucket: bucket, prefix: strings.Trim(c.Prefix, "/")}, nil
}

func s3Client() (*s3.Client, error) {
	b := enabledBackend()
	if b == nil {
		return nil, errors.New("blob: s3 backend is not configured")
	}
	return b.client, nil
}

func isS3NotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "NoSuchBucket":
			return true
		}
	}
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	return false
}

func putFileS3(ctx context.Context, ref, localPath string) error {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return err
	}
	client, err := s3Client()
	if err != nil {
		return err
	}
	file, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          file,
		ContentLength: aws.Int64(info.Size()),
	}); err != nil {
		return fmt.Errorf("blob: put %s: %w", ref, err)
	}
	_ = os.Remove(localPath)
	return nil
}

func writeFileS3(ctx context.Context, ref string, data []byte) error {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return err
	}
	client, err := s3Client()
	if err != nil {
		return err
	}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	}); err != nil {
		return fmt.Errorf("blob: put %s: %w", ref, err)
	}
	return nil
}

func openS3(ctx context.Context, ref string) (io.ReadCloser, int64, error) {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return nil, 0, err
	}
	client, err := s3Client()
	if err != nil {
		return nil, 0, err
	}
	out, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, fmt.Errorf("blob: get %s: %w", ref, err)
	}
	size := int64(-1)
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

func openRangeS3(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return nil, err
	}
	client, err := s3Client()
	if err != nil {
		return nil, err
	}
	out, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)),
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("blob: get range %s: %w", ref, err)
	}
	return out.Body, nil
}

func statS3(ctx context.Context, ref string) (Info, error) {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return Info{}, err
	}
	client, err := s3Client()
	if err != nil {
		return Info{}, err
	}
	out, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return Info{}, ErrNotFound
		}
		return Info{}, fmt.Errorf("blob: head %s: %w", ref, err)
	}
	info := Info{}
	if out.ContentLength != nil {
		info.Size = *out.ContentLength
	}
	if out.LastModified != nil {
		info.ModTime = *out.LastModified
	}
	return info, nil
}

func readFileS3(ctx context.Context, ref string) ([]byte, error) {
	body, _, err := openS3(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("blob: read %s: %w", ref, err)
	}
	return data, nil
}

func deleteS3(ctx context.Context, ref string) error {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return err
	}
	client, err := s3Client()
	if err != nil {
		return err
	}
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}); err != nil && !isS3NotFound(err) {
		return fmt.Errorf("blob: delete %s: %w", ref, err)
	}
	return nil
}

func deletePrefixS3(ctx context.Context, ref string) error {
	bucket, key, err := splitS3Ref(ref)
	if err != nil {
		return err
	}
	client, err := s3Client()
	if err != nil {
		return err
	}
	prefix := strings.TrimSuffix(key, "/") + "/"
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			if isS3NotFound(err) {
				return nil
			}
			return fmt.Errorf("blob: list %s: %w", ref, err)
		}
		for _, obj := range page.Contents {
			if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String(bucket),
				Key:    obj.Key,
			}); err != nil && !isS3NotFound(err) {
				return fmt.Errorf("blob: delete %s/%s: %w", ref, aws.ToString(obj.Key), err)
			}
		}
	}
	return nil
}
