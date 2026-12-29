package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	dbpkg "github.com/RSJWY/NativeS3-Bridge/pkg/db"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

func newSignedStreamingTestRouter(t *testing.T) (http.Handler, *storage.FileBackend, *dbpkg.Credential) {
	t.Helper()
	gdb := newServerTestDB(t)
	cred := &dbpkg.Credential{AccessKey: "STREAMKEY", SecretKey: "STREAMSECRET", Status: "enabled"}
	if err := gdb.Create(cred).Error; err != nil {
		t.Fatalf("create credential: %v", err)
	}
	dataRoot := t.TempDir()
	backend, err := storage.NewFileBackend(dataRoot)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	bucketStore := storage.NewBucketStore(gdb, dataRoot, storage.DefaultBucketACLCacheTTL)
	if err := bucketStore.Create("test-bucket"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	credentialStore := auth.NewCredentialStore(gdb, auth.DefaultCredentialCacheTTL)
	authenticator := auth.NewLocalSigV4Authenticator(credentialStore, "us-east-1")
	router := NewRouter(backend, nil, bucketStore, authenticator, func(uint, int64, quota.Op) error { return nil }, nil, config.RateLimitConfig{})
	return router, backend, cred
}

func signedStreamingFrame(key []byte, amzDate, scope, seed string, chunks [][]byte, trailerLines []string, withTrailerSig bool) []byte {
	var out bytes.Buffer
	prev := seed
	for _, chunk := range chunks {
		sig := signTestStreaming(key, amzDate, scope, prev, "AWS4-HMAC-SHA256-PAYLOAD", sha256HexTest(chunk), true)
		fmt.Fprintf(&out, "%x;chunk-signature=%s\r\n", len(chunk), sig)
		out.Write(chunk)
		out.WriteString("\r\n")
		prev = sig
	}
	zeroSig := signTestStreaming(key, amzDate, scope, prev, "AWS4-HMAC-SHA256-PAYLOAD", sha256HexTest(nil), true)
	out.WriteString("0;chunk-signature=")
	out.WriteString(zeroSig)
	out.WriteString("\r\n")
	prev = zeroSig
	var canonical strings.Builder
	for _, line := range trailerLines {
		out.WriteString(line)
		out.WriteString("\r\n")
		name, value, _ := strings.Cut(line, ":")
		canonical.WriteString(strings.ToLower(strings.TrimSpace(name)))
		canonical.WriteByte(':')
		canonical.WriteString(strings.TrimSpace(value))
		canonical.WriteByte('\n')
	}
	if withTrailerSig {
		trailerSig := signTestStreaming(key, amzDate, scope, prev, "AWS4-HMAC-SHA256-TRAILER", sha256HexTest([]byte(canonical.String())), false)
		out.WriteString("x-amz-trailer-signature:")
		out.WriteString(trailerSig)
		out.WriteString("\r\n")
	}
	out.WriteString("\r\n")
	return out.Bytes()
}

func sha256HexTest(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func signTestStreaming(key []byte, amzDate, scope, prev, algorithm, hashHex string, chunk bool) string {
	var b strings.Builder
	b.WriteString(algorithm)
	b.WriteByte('\n')
	b.WriteString(amzDate)
	b.WriteByte('\n')
	b.WriteString(scope)
	b.WriteByte('\n')
	b.WriteString(prev)
	b.WriteByte('\n')
	if chunk {
		b.WriteString("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
		b.WriteByte('\n')
	}
	b.WriteString(hashHex)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(b.String()))
	return hex.EncodeToString(mac.Sum(nil))
}

// newSignedStreamingRequest builds a fully SigV4-signed request whose payload
// uses signed aws-chunked streaming (with or without trailing checksum).
func newSignedStreamingRequest(t *testing.T, cred *dbpkg.Credential, payload []byte, withTrailer bool, tamperChunk bool) *http.Request {
	t.Helper()
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	region := "us-east-1"
	scope := date + "/" + region + "/s3/aws4_request"
	signingKey := auth.DeriveSigningKey(cred.SecretKey, date, region, "s3")
	payloadHash := "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	if withTrailer {
		payloadHash = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	}

	req := httptest.NewRequest(http.MethodPut, "/test-bucket/signed-stream.bin", nil)
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("x-amz-decoded-content-length", strconv.Itoa(len(payload)))
	signedHeaders := []string{"host", "x-amz-content-sha256", "x-amz-date", "x-amz-decoded-content-length"}
	var trailerLines []string
	if withTrailer {
		digest := checksum.SHA256.Encode(sha256Sum(payload))
		req.Header.Set("x-amz-trailer", "x-amz-checksum-sha256")
		signedHeaders = append(signedHeaders, "x-amz-trailer")
		trailerLines = []string{"x-amz-checksum-sha256:" + digest}
	}
	canonical, err := auth.CanonicalRequest(req, signedHeaders, payloadHash)
	if err != nil {
		t.Fatalf("canonical request: %v", err)
	}
	stringToSign := auth.StringToSign(amzDate, date, region, "s3", canonical)
	seed := auth.SignString(signingKey, stringToSign)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cred.AccessKey, scope, strings.Join(signedHeaders, ";"), seed))

	chunks := [][]byte{payload[:len(payload)/2], payload[len(payload)/2:]}
	frame := signedStreamingFrame(signingKey, amzDate, scope, seed, chunks, trailerLines, withTrailer)
	if tamperChunk {
		idx := bytes.Index(frame, []byte("chunk-signature=")) + len("chunk-signature=")
		if frame[idx] == '0' {
			frame[idx] = '1'
		} else {
			frame[idx] = '0'
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(frame))
	req.ContentLength = int64(len(frame))
	return req
}

func TestSignedStreamingSigV4EndToEnd(t *testing.T) {
	router, backend, cred := newSignedStreamingTestRouter(t)
	payload := []byte("signed aws chunked with real sigv4")
	req := newSignedStreamingRequest(t, cred, payload, true, false)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	info, err := backend.HeadObject("test-bucket", "signed-stream.bin")
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	wantDigest := checksum.SHA256.Encode(sha256Sum(payload))
	if info.ChecksumAlgorithm != "SHA256" || info.ChecksumValue != wantDigest || info.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("stored checksum = %q/%q/%q, want SHA256/%s/FULL_OBJECT", info.ChecksumAlgorithm, info.ChecksumValue, info.ChecksumType, wantDigest)
	}
	rc, _, err := backend.GetObject("test-bucket", "signed-stream.bin", nil)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer rc.Close()
	stored, _ := io.ReadAll(rc)
	if !bytes.Equal(stored, payload) {
		t.Fatalf("stored payload = %q, want %q", stored, payload)
	}
}

func TestSignedStreamingTamperedChunkSignatureRejected(t *testing.T) {
	router, backend, cred := newSignedStreamingTestRouter(t)
	payload := []byte("signed streaming tamper check")
	req := newSignedStreamingRequest(t, cred, payload, true, true)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "SignatureDoesNotMatch") {
		t.Fatalf("tampered chunk signature = %d %s, want 403/SignatureDoesNotMatch", rr.Code, rr.Body.String())
	}
	if _, err := backend.HeadObject("test-bucket", "signed-stream.bin"); !errors.Is(err, storage.ErrNoSuchKey) {
		t.Fatalf("object exists after rejected signed upload: %v", err)
	}
}

func TestSignedStreamingWithoutTrailersAccepted(t *testing.T) {
	router, backend, cred := newSignedStreamingTestRouter(t)
	payload := []byte("signed streaming without trailers")
	req := newSignedStreamingRequest(t, cred, payload, false, false)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	info, err := backend.HeadObject("test-bucket", "signed-stream.bin")
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", info.Size, len(payload))
	}
	if info.ChecksumAlgorithm != "" {
		t.Fatalf("unexpected checksum without trailer: %+v", info)
	}
}
