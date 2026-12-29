package awssdk_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	dbpkg "github.com/RSJWY/NativeS3-Bridge/pkg/db"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/server"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

type staticCredentials struct{}

func (staticCredentials) Retrieve(context.Context) (aws.Credentials, error) {
	return aws.Credentials{AccessKeyID: "SDKTEST", SecretAccessKey: "SDKSECRET", Source: "test"}, nil
}

type recordingTransport struct {
	base              http.RoundTripper
	mu                sync.Mutex
	lastHeader        http.Header
	lastContentLength int64
	lastTransfer      []string
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.lastHeader = req.Header.Clone()
	r.lastContentLength = req.ContentLength
	r.lastTransfer = append([]string(nil), req.TransferEncoding...)
	r.mu.Unlock()
	return r.base.RoundTrip(req)
}

func (r *recordingTransport) snapshot() (http.Header, int64, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastHeader.Clone(), r.lastContentLength, append([]string(nil), r.lastTransfer...)
}

type sdkEnv struct {
	client  *s3.Client
	rec     *recordingTransport
	backend *storage.FileBackend
	bucket  string
}

func newSDKEnv(t *testing.T) *sdkEnv {
	t.Helper()
	gdb, err := dbpkg.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := dbpkg.Migrate(gdb); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	cred := &dbpkg.Credential{AccessKey: "SDKTEST", SecretKey: "SDKSECRET", Status: "enabled"}
	if err := gdb.Create(cred).Error; err != nil {
		t.Fatalf("create credential: %v", err)
	}
	dataRoot := t.TempDir()
	backend, err := storage.NewFileBackend(dataRoot)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	multipartStore, err := storage.NewMultipartStore(dataRoot, t.TempDir(), storage.DefaultMetadataSuffix)
	if err != nil {
		t.Fatalf("new multipart store: %v", err)
	}
	bucketStore := storage.NewBucketStore(gdb, dataRoot, storage.DefaultBucketACLCacheTTL)
	if err := bucketStore.Create("sdk-bucket"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	credentialStore := auth.NewCredentialStore(gdb, auth.DefaultCredentialCacheTTL)
	authenticator := auth.NewLocalSigV4Authenticator(credentialStore, "us-east-1")
	handler := server.NewRouter(backend, multipartStore, bucketStore, authenticator,
		func(uint, int64, quota.Op) error { return nil }, nil, config.RateLimitConfig{})
	// HTTPS so the SDK enables aws-chunked trailing checksums for
	// non-seekable streams (it only uses trailers over TLS).
	httpServer := httptest.NewTLSServer(handler)
	t.Cleanup(httpServer.Close)

	rec := &recordingTransport{base: httpServer.Client().Transport}
	httpClient := &http.Client{Transport: rec}
	client := s3.New(s3.Options{
		Region:                     "us-east-1",
		Credentials:                staticCredentials{},
		BaseEndpoint:               aws.String(httpServer.URL),
		UsePathStyle:               true,
		HTTPClient:                 httpClient,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenSupported,
	})
	return &sdkEnv{client: client, rec: rec, backend: backend, bucket: "sdk-bucket"}
}

func sha256Base64(data []byte) string {
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func apiErrorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

func TestSDKPutHeadGetChecksumSHA256(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	payload := []byte("hello from the aws sdk")
	digest := sha256Base64(payload)

	putOut, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/cs.bin"),
		Body:              bytes.NewReader(payload),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(digest),
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if got := aws.ToString(putOut.ChecksumSHA256); got != digest {
		t.Fatalf("PutObject ChecksumSHA256 = %q, want %q", got, digest)
	}

	headOut, err := env.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:       aws.String(env.bucket),
		Key:          aws.String("sdk/cs.bin"),
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if got := aws.ToString(headOut.ChecksumSHA256); got != digest {
		t.Fatalf("HeadObject ChecksumSHA256 = %q, want %q", got, digest)
	}

	getOut, err := env.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:       aws.String(env.bucket),
		Key:          aws.String("sdk/cs.bin"),
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer getOut.Body.Close()
	body, err := io.ReadAll(getOut.Body)
	if err != nil {
		t.Fatalf("read GetObject body: %v", err)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("GetObject body = %q, want %q", body, payload)
	}
	if got := aws.ToString(getOut.ChecksumSHA256); got != digest {
		t.Fatalf("GetObject ChecksumSHA256 = %q, want %q", got, digest)
	}
}

func TestSDKPutObjectBadDigestReturnsBadDigestAndNoObject(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	wrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	_, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/bad.bin"),
		Body:              strings.NewReader("payload"),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(wrong),
	})
	if err == nil || apiErrorCode(err) != "BadDigest" {
		t.Fatalf("PutObject error = %v (code %q), want BadDigest", err, apiErrorCode(err))
	}
	if _, err := env.backend.HeadObject(env.bucket, "sdk/bad.bin"); !errors.Is(err, storage.ErrNoSuchKey) {
		t.Fatalf("object exists after BadDigest: %v", err)
	}
}

func TestSDKPutObjectNonSeekableStreamUsesAwsChunkedAndSucceeds(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("streaming-unknown-length-"), 5000)
	// NopCloser hides the concrete seekable reader, so the SDK cannot know the
	// body length and must use aws-chunked + trailer checksum.
	_, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(env.bucket),
		Key:    aws.String("sdk/stream.bin"),
		Body:   io.NopCloser(bytes.NewReader(payload)),
	})
	if err != nil {
		t.Fatalf("PutObject(non-seekable): %v", err)
	}
	headers, contentLength, transfer := env.rec.snapshot()
	payloadHash := headers.Get("x-amz-content-sha256")
	if !strings.HasPrefix(payloadHash, "STREAMING-") {
		t.Fatalf("SDK did not use streaming payload: x-amz-content-sha256=%q", payloadHash)
	}
	if contentLength >= 0 && len(transfer) == 0 {
		t.Fatalf("SDK request unexpectedly had known Content-Length %d", contentLength)
	}
	if headers.Get("x-amz-trailer") == "" {
		t.Fatalf("SDK streaming request had no x-amz-trailer header: %#v", headers)
	}

	headOut, err := env.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:       aws.String(env.bucket),
		Key:          aws.String("sdk/stream.bin"),
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if headOut.ChecksumCRC32 == nil && headOut.ChecksumCRC32C == nil && headOut.ChecksumCRC64NVME == nil &&
		headOut.ChecksumSHA1 == nil && headOut.ChecksumSHA256 == nil {
		t.Fatalf("HeadObject returned no checksum after streaming upload: %+v", headOut)
	}
	getOut, err := env.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(env.bucket),
		Key:    aws.String("sdk/stream.bin"),
	})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer getOut.Body.Close()
	body, err := io.ReadAll(getOut.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("stored streaming body length = %d, want %d", len(body), len(payload))
	}
}

func TestSDKConditionalRequests(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	putOut, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(env.bucket),
		Key:    aws.String("sdk/cond.bin"),
		Body:   strings.NewReader("version-one"),
	})
	if err != nil {
		t.Fatalf("seed PutObject: %v", err)
	}
	etag := aws.ToString(putOut.ETag)

	if _, err := env.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String(env.bucket),
		Key:     aws.String("sdk/cond.bin"),
		IfMatch: aws.String(`"bogus-etag"`),
	}); err == nil || apiErrorCode(err) != "PreconditionFailed" {
		t.Fatalf("GetObject wrong If-Match error = %v (code %q), want PreconditionFailed", err, apiErrorCode(err))
	}
	getOut, err := env.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String(env.bucket),
		Key:     aws.String("sdk/cond.bin"),
		IfMatch: aws.String(etag),
	})
	if err != nil {
		t.Fatalf("GetObject correct If-Match: %v", err)
	}
	getOut.Body.Close()

	if _, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(env.bucket),
		Key:         aws.String("sdk/cond.bin"),
		Body:        strings.NewReader("must-not-overwrite"),
		IfNoneMatch: aws.String("*"),
	}); err == nil || apiErrorCode(err) != "PreconditionFailed" {
		t.Fatalf("PutObject If-None-Match:* error = %v (code %q), want PreconditionFailed", err, apiErrorCode(err))
	}

	updateOut, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:  aws.String(env.bucket),
		Key:     aws.String("sdk/cond.bin"),
		Body:    strings.NewReader("version-two"),
		IfMatch: aws.String(etag),
	})
	if err != nil {
		t.Fatalf("PutObject If-Match update: %v", err)
	}
	newETag := aws.ToString(updateOut.ETag)

	if _, err := env.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:  aws.String(env.bucket),
		Key:     aws.String("sdk/cond.bin"),
		IfMatch: aws.String(etag),
	}); err == nil || apiErrorCode(err) != "PreconditionFailed" {
		t.Fatalf("DeleteObject stale If-Match error = %v (code %q), want PreconditionFailed", err, apiErrorCode(err))
	}
	headOut, err := env.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(env.bucket), Key: aws.String("sdk/cond.bin")})
	if err != nil {
		t.Fatalf("object missing after failed conditional delete: %v", err)
	}
	if got := aws.ToString(headOut.ETag); got != newETag {
		t.Fatalf("ETag after failed delete = %q, want %q", got, newETag)
	}
	if _, err := env.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:  aws.String(env.bucket),
		Key:     aws.String("sdk/cond.bin"),
		IfMatch: aws.String(newETag),
	}); err != nil {
		t.Fatalf("DeleteObject current If-Match: %v", err)
	}
	if _, err := env.backend.HeadObject(env.bucket, "sdk/cond.bin"); !errors.Is(err, storage.ErrNoSuchKey) {
		t.Fatalf("object exists after conditional delete: %v", err)
	}
}

func TestSDKGetObjectAttributes(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	payload := []byte("attributes payload")
	putOut, err := env.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/attrs.bin"),
		Body:              bytes.NewReader(payload),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	digest := aws.ToString(putOut.ChecksumSHA256)
	if digest == "" {
		t.Fatal("PutObject returned no ChecksumSHA256")
	}
	out, err := env.client.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
		Bucket: aws.String(env.bucket),
		Key:    aws.String("sdk/attrs.bin"),
		ObjectAttributes: []s3types.ObjectAttributes{
			s3types.ObjectAttributesEtag,
			s3types.ObjectAttributesObjectSize,
			s3types.ObjectAttributesChecksum,
			s3types.ObjectAttributesStorageClass,
		},
	})
	if err != nil {
		t.Fatalf("GetObjectAttributes: %v", err)
	}
	if got := aws.ToInt64(out.ObjectSize); got != int64(len(payload)) {
		t.Fatalf("ObjectSize = %d, want %d", got, len(payload))
	}
	if got := aws.ToString(out.ETag); got != aws.ToString(putOut.ETag) {
		t.Fatalf("ETag = %q, want %q", got, aws.ToString(putOut.ETag))
	}
	if out.Checksum == nil || aws.ToString(out.Checksum.ChecksumSHA256) != digest {
		t.Fatalf("Checksum = %+v, want SHA256 %q", out.Checksum, digest)
	}
	if out.Checksum.ChecksumType != s3types.ChecksumTypeFullObject {
		t.Fatalf("ChecksumType = %q, want FULL_OBJECT", out.Checksum.ChecksumType)
	}
	if out.StorageClass != s3types.StorageClassStandard {
		t.Fatalf("StorageClass = %q, want STANDARD", out.StorageClass)
	}
}

func TestSDKMultipartChecksumSHA256Composite(t *testing.T) {
	env := newSDKEnv(t)
	ctx := context.Background()
	createOut, err := env.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/multi.bin"),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	uploadID := aws.ToString(createOut.UploadId)
	part1 := []byte("sdk-part-one")
	part2 := []byte("sdk-part-two")
	digest1 := sha256Base64(part1)
	digest2 := sha256Base64(part2)
	up1, err := env.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/multi.bin"),
		UploadId:          aws.String(uploadID),
		PartNumber:        aws.Int32(1),
		Body:              bytes.NewReader(part1),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(digest1),
	})
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	if got := aws.ToString(up1.ChecksumSHA256); got != digest1 {
		t.Fatalf("UploadPart 1 checksum = %q, want %q", got, digest1)
	}
	up2, err := env.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:            aws.String(env.bucket),
		Key:               aws.String("sdk/multi.bin"),
		UploadId:          aws.String(uploadID),
		PartNumber:        aws.Int32(2),
		Body:              bytes.NewReader(part2),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
		ChecksumSHA256:    aws.String(digest2),
	})
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}

	raw1, _ := checksum.SHA256.Decode(digest1)
	raw2, _ := checksum.SHA256.Decode(digest2)
	sum := sha256.Sum256(append(append([]byte{}, raw1...), raw2...))
	wantComposite := base64.StdEncoding.EncodeToString(sum[:]) + "-2"
	completeOut, err := env.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(env.bucket),
		Key:      aws.String("sdk/multi.bin"),
		UploadId: aws.String(uploadID),
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: []s3types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: up1.ETag, ChecksumSHA256: aws.String(digest1)},
			{PartNumber: aws.Int32(2), ETag: up2.ETag, ChecksumSHA256: aws.String(digest2)},
		}},
	})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	getOut, err := env.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:       aws.String(env.bucket),
		Key:          aws.String("sdk/multi.bin"),
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if err != nil {
		t.Fatalf("GetObject after multipart: %v", err)
	}
	defer getOut.Body.Close()
	body, err := io.ReadAll(getOut.Body)
	if err != nil {
		t.Fatalf("read multipart object with SDK checksum validation enabled: %v", err)
	}
	if string(body) != string(part1)+string(part2) {
		t.Fatalf("multipart body = %q", body)
	}
	if got := aws.ToString(getOut.ChecksumSHA256); got != wantComposite {
		t.Fatalf("GetObject checksum = %q, want %q", got, wantComposite)
	}
	if got := aws.ToString(completeOut.ChecksumSHA256); got != wantComposite {
		t.Fatalf("CompleteMultipartUpload checksum = %q, want %q", got, wantComposite)
	}
	if completeOut.ChecksumType != s3types.ChecksumTypeComposite {
		t.Fatalf("CompleteMultipartUpload checksum type = %q, want COMPOSITE", completeOut.ChecksumType)
	}
	headOut, err := env.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:       aws.String(env.bucket),
		Key:          aws.String("sdk/multi.bin"),
		ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if err != nil {
		t.Fatalf("HeadObject after multipart: %v", err)
	}
	if got := aws.ToString(headOut.ChecksumSHA256); got != wantComposite {
		t.Fatalf("HeadObject checksum = %q, want %q", got, wantComposite)
	}
	if headOut.ChecksumType != s3types.ChecksumTypeComposite {
		t.Fatalf("HeadObject checksum type = %q, want COMPOSITE", headOut.ChecksumType)
	}
}

var _ = fmt.Sprintf
