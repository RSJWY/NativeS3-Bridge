package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	dbpkg "github.com/RSJWY/NativeS3-Bridge/pkg/db"
	"github.com/RSJWY/NativeS3-Bridge/pkg/handlers"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

// standardTestEnv runs the complete router (real middleware, real file
// backend, real multipart store) behind an httptest HTTP server so tests
// exercise actual HTTP requests and responses.
type standardTestEnv struct {
	t         *testing.T
	server    *httptest.Server
	client    *http.Client
	backend   *storage.FileBackend
	multipart *storage.MultipartStore
}

func newStandardTestEnv(t *testing.T) *standardTestEnv {
	t.Helper()
	gdb := newServerTestDB(t)
	cred := &dbpkg.Credential{AccessKey: "test", SecretKey: "secret", Status: "enabled"}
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
	if err := bucketStore.Create("test-bucket"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	identity := &auth.Identity{CredentialID: cred.ID, AccessKey: cred.AccessKey}
	router := NewRouter(backend, multipartStore, bucketStore, fixedAuthenticator{id: identity},
		func(uint, int64, quota.Op) error { return nil }, nil, config.RateLimitConfig{})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return &standardTestEnv{
		t:         t,
		server:    server,
		client:    server.Client(),
		backend:   backend,
		multipart: multipartStore,
	}
}

func (e *standardTestEnv) do(method, path string, body io.Reader, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.server.URL+path, body)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=stub")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func (e *standardTestEnv) put(key string, body string, headers map[string]string) (*http.Response, []byte) {
	return e.do(http.MethodPut, "/test-bucket/"+key, strings.NewReader(body), headers)
}

func (e *standardTestEnv) get(key string, headers map[string]string) (*http.Response, []byte) {
	return e.do(http.MethodGet, "/test-bucket/"+key, nil, headers)
}

func (e *standardTestEnv) head(key string, headers map[string]string) *http.Response {
	resp, _ := e.do(http.MethodHead, "/test-bucket/"+key, nil, headers)
	return resp
}

func errorCode(body []byte) string {
	var s3Err handlers.S3Error
	_ = xml.Unmarshal(body, &s3Err)
	return s3Err.Code
}

func TestChecksumPutHeadGetRoundTrip(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := []byte("hello world\n")
	digest := checksum.SHA256.Encode(sha256Sum(payload))

	resp, body := env.do(http.MethodPut, "/test-bucket/cs.bin", bytes.NewReader(payload), map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        digest,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-sha256"); got != digest {
		t.Fatalf("PUT checksum header = %q, want %q", got, digest)
	}
	if got := resp.Header.Get("x-amz-checksum-type"); got != "FULL_OBJECT" {
		t.Fatalf("PUT checksum type = %q, want FULL_OBJECT", got)
	}

	// HEAD with the value AWS SDKs actually send: upper-case ENABLED.
	head := env.head("cs.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if head.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d", head.StatusCode)
	}
	if got := head.Header.Get("x-amz-checksum-sha256"); got != digest {
		t.Fatalf("HEAD checksum header = %q, want %q", got, digest)
	}
	if got := head.Header.Get("x-amz-checksum-type"); got != "FULL_OBJECT" {
		t.Fatalf("HEAD checksum type = %q, want FULL_OBJECT", got)
	}
	// Without checksum mode the persisted checksum header is omitted.
	plainHead := env.head("cs.bin", nil)
	if got := plainHead.Header.Get("x-amz-checksum-sha256"); got != "" {
		t.Fatalf("HEAD without checksum mode leaked checksum %q", got)
	}

	resp, body = env.get("cs.bin", map[string]string{"x-amz-checksum-mode": "enabled"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-sha256"); got != digest {
		t.Fatalf("GET checksum header = %q, want %q", got, digest)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("GET body = %q, want %q", body, payload)
	}
}

func sha256Sum(payload []byte) []byte {
	sum := sha256.Sum256(payload)
	return sum[:]
}

func TestChecksumBadDigestLeavesNoObjectAndPreservesOldObject(t *testing.T) {
	env := newStandardTestEnv(t)
	wrongDigest := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))

	resp, body := env.do(http.MethodPut, "/test-bucket/bad.bin", strings.NewReader("new content"), map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        wrongDigest,
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "BadDigest" {
		t.Fatalf("bad checksum response = %d/%s, want 400/BadDigest; body=%s", resp.StatusCode, errorCode(body), body)
	}
	if got := env.head("bad.bin", nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("HEAD after BadDigest = %d, want 404", got)
	}

	// A failed overwrite must leave the previous object and checksum intact.
	if resp, body := env.put("keep.bin", "original", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put failed: %d %s", resp.StatusCode, body)
	}
	original := env.head("keep.bin", nil)
	resp, body = env.do(http.MethodPut, "/test-bucket/keep.bin", strings.NewReader("overwrite"), map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        wrongDigest,
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "BadDigest" {
		t.Fatalf("overwrite response = %d/%s, want 400/BadDigest", resp.StatusCode, errorCode(body))
	}
	_, current := env.get("keep.bin", nil)
	if string(current) != "original" {
		t.Fatalf("object after failed overwrite = %q, want original", current)
	}
	if got := env.head("keep.bin", nil).Header.Get("ETag"); got != original.Header.Get("ETag") {
		t.Fatalf("ETag changed after failed overwrite: %q -> %q", original.Header.Get("ETag"), got)
	}
}

func TestChecksumAlgorithmOnlyServerComputes(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := "server-computed-checksum"
	want := checksum.SHA256.Encode(sha256Sum([]byte(payload)))

	resp, body := env.put("auto.bin", payload, map[string]string{"x-amz-sdk-checksum-algorithm": "sha256"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-sha256"); got != want {
		t.Fatalf("PUT checksum header = %q, want %q", got, want)
	}
	head := env.head("auto.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if got := head.Header.Get("x-amz-checksum-sha256"); got != want {
		t.Fatalf("HEAD checksum header = %q, want %q", got, want)
	}
}

func TestChecksumInvalidDigestVsBadDigestAndUnsupported(t *testing.T) {
	env := newStandardTestEnv(t)
	validWrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	tests := []struct {
		name       string
		headers    map[string]string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "bad base64",
			headers:    map[string]string{"x-amz-checksum-sha256": "not-base64!!!"},
			wantStatus: http.StatusBadRequest,
			wantCode:   "InvalidDigest",
		},
		{
			name:       "wrong decoded length",
			headers:    map[string]string{"x-amz-checksum-sha256": base64.StdEncoding.EncodeToString([]byte("short"))},
			wantStatus: http.StatusBadRequest,
			wantCode:   "InvalidDigest",
		},
		{
			name:       "valid digest but wrong content",
			headers:    map[string]string{"x-amz-sdk-checksum-algorithm": "SHA256", "x-amz-checksum-sha256": validWrong},
			wantStatus: http.StatusBadRequest,
			wantCode:   "BadDigest",
		},
		{
			name:       "unsupported sdk algorithm",
			headers:    map[string]string{"x-amz-sdk-checksum-algorithm": "MD5"},
			wantStatus: http.StatusBadRequest,
			wantCode:   "InvalidRequest",
		},
		{
			name:       "unsupported checksum header",
			headers:    map[string]string{"x-amz-checksum-md5": validWrong},
			wantStatus: http.StatusBadRequest,
			wantCode:   "InvalidRequest",
		},
		{
			name:       "conflicting algorithm and header",
			headers:    map[string]string{"x-amz-sdk-checksum-algorithm": "SHA256", "x-amz-checksum-crc32": "AAAAAA=="},
			wantStatus: http.StatusBadRequest,
			wantCode:   "InvalidRequest",
		},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key := fmt.Sprintf("invalid-%d.bin", i)
			resp, body := env.put(key, "payload", tc.headers)
			if resp.StatusCode != tc.wantStatus || errorCode(body) != tc.wantCode {
				t.Fatalf("response = %d/%s, want %d/%s; body=%s", resp.StatusCode, errorCode(body), tc.wantStatus, tc.wantCode, body)
			}
			if got := env.head(key, nil).StatusCode; got != http.StatusNotFound {
				t.Fatalf("HEAD after rejected PUT = %d, want 404", got)
			}
		})
	}
}

func TestChecksumCRC64NVMEAndRangeResponse(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := "hello world\n"
	const want = "D3gOhIHSoh8=" // AWS CLI computed CRC64NVME for this payload

	resp, body := env.put("crc64.bin", payload, map[string]string{
		"x-amz-sdk-checksum-algorithm": "CRC64NVME",
		"x-amz-checksum-crc64nvme":     want,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-crc64nvme"); got != want {
		t.Fatalf("PUT crc64nvme header = %q, want %q", got, want)
	}

	rangeResp, rangeBody := env.get("crc64.bin", map[string]string{
		"Range":               "bytes=0-4",
		"x-amz-checksum-mode": "ENABLED",
	})
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rangeResp.StatusCode)
	}
	if string(rangeBody) != "hello" {
		t.Fatalf("range body = %q, want hello", rangeBody)
	}
	if got := rangeResp.Header.Get("x-amz-checksum-crc64nvme"); got != "" {
		t.Fatalf("206 response must not carry full-object checksum, got %q", got)
	}

	fullResp, fullBody := env.get("crc64.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if fullResp.StatusCode != http.StatusOK || string(fullBody) != payload {
		t.Fatalf("full GET = %d/%q", fullResp.StatusCode, fullBody)
	}
	if got := fullResp.Header.Get("x-amz-checksum-crc64nvme"); got != want {
		t.Fatalf("full GET crc64nvme header = %q, want %q", got, want)
	}
	if got := env.head("crc64.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"}).Header.Get("x-amz-checksum-crc64nvme"); got != want {
		t.Fatalf("HEAD crc64nvme header = %q, want %q", got, want)
	}
}

func TestIfMatchOnGetHeadPutDeleteIsAtomic(t *testing.T) {
	env := newStandardTestEnv(t)
	initial := "version-one"
	resp, body := env.put("cond.bin", initial, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put: %d %s", resp.StatusCode, body)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("seed put returned no ETag")
	}

	assertPreconditionFailed := func(t *testing.T, resp *http.Response, body []byte) {
		t.Helper()
		if resp.StatusCode != http.StatusPreconditionFailed {
			t.Fatalf("status = %d, want 412; body=%s", resp.StatusCode, body)
		}
		if errorCode(body) != "PreconditionFailed" {
			t.Fatalf("error code = %q, want PreconditionFailed", errorCode(body))
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/xml") {
			t.Fatalf("Content-Type = %q, want application/xml", ct)
		}
	}

	// GET: wrong ETag fails, multi-value list containing the right ETag works,
	// wildcard works.
	resp, body = env.get("cond.bin", map[string]string{"If-Match": `"bogus-etag"`})
	assertPreconditionFailed(t, resp, body)
	resp, body = env.get("cond.bin", map[string]string{"If-Match": `"bogus-etag", ` + etag})
	if resp.StatusCode != http.StatusOK || string(body) != initial {
		t.Fatalf("multi-value If-Match GET = %d/%q", resp.StatusCode, body)
	}
	resp, body = env.get("cond.bin", map[string]string{"If-Match": "*"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("If-Match * GET = %d", resp.StatusCode)
	}

	// HEAD: wrong ETag -> 412.
	head := env.head("cond.bin", map[string]string{"If-Match": `"bogus-etag"`})
	if head.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("HEAD If-Match mismatch = %d, want 412", head.StatusCode)
	}

	// PUT: wrong If-Match and If-None-Match:* both fail and do not overwrite.
	resp, body = env.do(http.MethodPut, "/test-bucket/cond.bin", strings.NewReader("hacked"), map[string]string{"If-Match": `"bogus-etag"`})
	assertPreconditionFailed(t, resp, body)
	resp, body = env.do(http.MethodPut, "/test-bucket/cond.bin", strings.NewReader("hacked"), map[string]string{"If-None-Match": "*"})
	assertPreconditionFailed(t, resp, body)
	_, current := env.get("cond.bin", nil)
	if string(current) != initial {
		t.Fatalf("object changed after failed conditional PUT: %q", current)
	}

	// DELETE: wrong If-Match fails and object still exists.
	resp, body = env.do(http.MethodDelete, "/test-bucket/cond.bin", nil, map[string]string{"If-Match": `"bogus-etag"`})
	assertPreconditionFailed(t, resp, body)
	if resp, _ := env.get("cond.bin", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("object disappeared after failed conditional DELETE: %d", resp.StatusCode)
	}

	// Correct If-Match allows the update; the old ETag no longer matches.
	resp, body = env.do(http.MethodPut, "/test-bucket/cond.bin", strings.NewReader("version-two"), map[string]string{"If-Match": etag})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conditional update = %d %s", resp.StatusCode, body)
	}
	newETag := resp.Header.Get("ETag")
	resp, body = env.do(http.MethodDelete, "/test-bucket/cond.bin", nil, map[string]string{"If-Match": etag})
	assertPreconditionFailed(t, resp, body)
	resp, _ = env.do(http.MethodDelete, "/test-bucket/cond.bin", nil, map[string]string{"If-Match": newETag})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("conditional DELETE with current ETag = %d, want 204", resp.StatusCode)
	}
	if got := env.head("cond.bin", nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("HEAD after delete = %d, want 404", got)
	}

	// If-Match:* on a missing object is 412 for GET, PUT and DELETE.
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		var reader io.Reader
		if method == http.MethodPut {
			reader = strings.NewReader("x")
		}
		resp, body = env.do(method, "/test-bucket/missing.bin", reader, map[string]string{"If-Match": "*"})
		assertPreconditionFailed(t, resp, body)
	}
	// If-None-Match:* on a missing object permits creation.
	resp, body = env.do(http.MethodPut, "/test-bucket/missing.bin", strings.NewReader("created"), map[string]string{"If-None-Match": "*"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("If-None-Match:* create = %d %s", resp.StatusCode, body)
	}
}

func TestIfNoneMatchAndDateConditions(t *testing.T) {
	env := newStandardTestEnv(t)
	resp, _ := env.put("dates.bin", "date-body", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d", resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	lastModified := env.head("dates.bin", nil).Header.Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("HEAD returned no Last-Modified header")
	}

	// If-None-Match match / wildcard on GET -> 304, no body, ETag present.
	for _, value := range []string{etag, "*"} {
		resp, body := env.get("dates.bin", map[string]string{"If-None-Match": value})
		if resp.StatusCode != http.StatusNotModified {
			t.Fatalf("If-None-Match %q GET = %d, want 304", value, resp.StatusCode)
		}
		if len(body) != 0 {
			t.Fatalf("304 response carried a body: %q", body)
		}
		if resp.Header.Get("ETag") != etag {
			t.Fatalf("304 ETag = %q, want %q", resp.Header.Get("ETag"), etag)
		}
	}
	// If-None-Match on DELETE/PUT is a precondition, not 304.
	resp, body := env.do(http.MethodDelete, "/test-bucket/dates.bin", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusPreconditionFailed || errorCode(body) != "PreconditionFailed" {
		t.Fatalf("DELETE If-None-Match = %d/%s, want 412", resp.StatusCode, errorCode(body))
	}

	// Date conditions.
	resp, _ = env.get("dates.bin", map[string]string{"If-Modified-Since": lastModified})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-Modified-Since equal = %d, want 304", resp.StatusCode)
	}
	resp, _ = env.get("dates.bin", map[string]string{"If-Modified-Since": "Thu, 01 Jan 1970 00:00:00 GMT"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("If-Modified-Since past = %d, want 200", resp.StatusCode)
	}
	resp, body = env.get("dates.bin", map[string]string{"If-Unmodified-Since": "Thu, 01 Jan 1970 00:00:00 GMT"})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("If-Unmodified-Since past = %d, want 412", resp.StatusCode)
	}

	// Precedence: If-None-Match present suppresses If-Modified-Since.
	resp, _ = env.get("dates.bin", map[string]string{
		"If-None-Match":     `"does-not-match"`,
		"If-Modified-Since": "Fri, 31 Dec 9999 23:59:59 GMT",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("If-None-Match precedence = %d, want 200", resp.StatusCode)
	}
	// Precedence: If-Match present suppresses If-Unmodified-Since.
	resp, _ = env.get("dates.bin", map[string]string{
		"If-Match":            etag,
		"If-Unmodified-Since": "Thu, 01 Jan 1970 00:00:00 GMT",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("If-Match precedence = %d, want 200", resp.StatusCode)
	}
	// Conditional PUT via If-Unmodified-Since also rejects a stale condition.
	resp, body = env.do(http.MethodPut, "/test-bucket/dates.bin", strings.NewReader("changed"), map[string]string{
		"If-Unmodified-Since": "Thu, 01 Jan 1970 00:00:00 GMT",
	})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("PUT If-Unmodified-Since past = %d, want 412", resp.StatusCode)
	}
}

type attributesXML struct {
	ETag         string `xml:"ETag"`
	ObjectSize   int64  `xml:"ObjectSize"`
	StorageClass string `xml:"StorageClass"`
	Checksum     struct {
		SHA256       string `xml:"ChecksumSHA256"`
		CRC64NVME    string `xml:"ChecksumCRC64NVME"`
		ChecksumType string `xml:"ChecksumType"`
	} `xml:"Checksum"`
}

func TestETagConditionsWithWeakTagsAndRanges(t *testing.T) {
	env := newStandardTestEnv(t)
	resp, body := env.put("conditional-range.bin", "data", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", resp.StatusCode, body)
	}
	etag := resp.Header.Get("ETag")
	weakETag := "W/" + etag
	tests := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"weak If-Match", map[string]string{"If-Match": weakETag}, http.StatusPreconditionFailed},
		{"weak If-None-Match", map[string]string{"If-None-Match": weakETag}, http.StatusNotModified},
		{"cached object with unsatisfiable range", map[string]string{"If-None-Match": etag, "Range": "bytes=100-"}, http.StatusNotModified},
		{"still unsatisfiable when preconditions pass", map[string]string{"If-Match": etag, "Range": "bytes=100-"}, http.StatusRequestedRangeNotSatisfiable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.get("conditional-range.bin", tc.headers)
			if resp.StatusCode != tc.status {
				t.Fatalf("GET = %d, want %d; body=%s", resp.StatusCode, tc.status, body)
			}
		})
	}
}

func TestGetObjectAttributes(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := []byte("hello world\n")
	digest := checksum.SHA256.Encode(sha256Sum(payload))
	putResp, putBody := env.do(http.MethodPut, "/test-bucket/attrs.bin", bytes.NewReader(payload), map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        digest,
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", putResp.StatusCode, putBody)
	}
	etag := putResp.Header.Get("ETag")

	allAttrs := "ETag,ObjectSize,Checksum,StorageClass"
	resp, body := env.get("attrs.bin?attributes", map[string]string{"x-amz-object-attributes": allAttrs})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GetObjectAttributes = %d %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/xml") {
		t.Fatalf("attributes Content-Type = %q", ct)
	}
	var attrs attributesXML
	if err := xml.Unmarshal(body, &attrs); err != nil {
		t.Fatalf("unmarshal attributes: %v; body=%s", err, body)
	}
	if attrs.ETag != etag {
		t.Fatalf("attributes ETag = %q, want %q", attrs.ETag, etag)
	}
	if attrs.ObjectSize != int64(len(payload)) {
		t.Fatalf("attributes ObjectSize = %d, want %d", attrs.ObjectSize, len(payload))
	}
	if attrs.StorageClass != "STANDARD" {
		t.Fatalf("attributes StorageClass = %q, want STANDARD", attrs.StorageClass)
	}
	if attrs.Checksum.SHA256 != digest {
		t.Fatalf("attributes ChecksumSHA256 = %q, want %q", attrs.Checksum.SHA256, digest)
	}
	if attrs.Checksum.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("attributes ChecksumType = %q, want FULL_OBJECT", attrs.Checksum.ChecksumType)
	}

	// Only requested fields are emitted.
	resp, body = env.get("attrs.bin?attributes", map[string]string{"x-amz-object-attributes": "ETag,ObjectSize"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("partial attributes = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "<Checksum>") || strings.Contains(string(body), "<StorageClass>") {
		t.Fatalf("unrequested fields were emitted: %s", body)
	}
	if !strings.Contains(string(body), fmt.Sprintf("<ObjectSize>%d</ObjectSize>", len(payload))) {
		t.Fatalf("ObjectSize missing from partial attributes: %s", body)
	}

	// Missing/unknown attribute requests are explicit 400s, not fake 200s.
	resp, body = env.get("attrs.bin?attributes", nil)
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("missing attributes header = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}
	resp, body = env.get("attrs.bin?attributes", map[string]string{"x-amz-object-attributes": "NotARealAttribute"})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("unknown attribute = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}
	// Old object without a checksum: Checksum element is omitted, not empty.
	if resp, body := env.put("legacy.bin", "legacy", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy put = %d %s", resp.StatusCode, body)
	}
	resp, body = env.get("legacy.bin?attributes", map[string]string{"x-amz-object-attributes": "Checksum,ObjectSize"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy attributes = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "<Checksum>") {
		t.Fatalf("legacy object with no checksum must omit Checksum: %s", body)
	}
	// Missing key -> 404 NoSuchKey.
	resp, body = env.get("nope.bin?attributes", map[string]string{"x-amz-object-attributes": "ETag"})
	if resp.StatusCode != http.StatusNotFound || errorCode(body) != "NoSuchKey" {
		t.Fatalf("missing key attributes = %d/%s, want 404/NoSuchKey", resp.StatusCode, errorCode(body))
	}
}

func chunkedFrame(chunks [][]byte, trailerLines ...string) []byte {
	var out bytes.Buffer
	for _, chunk := range chunks {
		fmt.Fprintf(&out, "%x\r\n", len(chunk))
		out.Write(chunk)
		out.WriteString("\r\n")
	}
	out.WriteString("0\r\n")
	for _, line := range trailerLines {
		out.WriteString(line)
		out.WriteString("\r\n")
	}
	out.WriteString("\r\n")
	return out.Bytes()
}

func TestAwsChunkedTrailerChecksumRoundTripAndTamper(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := []byte("hello chunked world")
	h := checksum.CRC64NVME.NewHash()
	_, _ = h.Write(payload)
	digest := checksum.CRC64NVME.Encode(h.Sum(nil))

	frame := chunkedFrame([][]byte{payload[:6], payload[6:]}, "x-amz-checksum-crc64nvme:"+digest)
	headers := map[string]string{
		"Content-Encoding":             "aws-chunked",
		"x-amz-content-sha256":         "STREAMING-UNSIGNED-PAYLOAD-TRAILER",
		"x-amz-decoded-content-length": fmt.Sprintf("%d", len(payload)),
		"x-amz-trailer":                "x-amz-checksum-crc64nvme",
	}
	resp, body := env.do(http.MethodPut, "/test-bucket/chunked.bin", bytes.NewReader(frame), headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chunked PUT = %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-crc64nvme"); got != digest {
		t.Fatalf("chunked PUT checksum = %q, want %q", got, digest)
	}
	_, stored := env.get("chunked.bin", nil)
	if !bytes.Equal(stored, payload) {
		t.Fatalf("stored body = %q, want %q (framing/trailer leaked?)", stored, payload)
	}
	head := env.head("chunked.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if got := head.Header.Get("x-amz-checksum-crc64nvme"); got != digest {
		t.Fatalf("HEAD checksum after chunked upload = %q, want %q", got, digest)
	}
	t.Run("content encoding only", func(t *testing.T) {
		resp, body := env.do(http.MethodPut, "/test-bucket/chunked-encoding.bin", bytes.NewReader(frame), map[string]string{
			"Content-Encoding": "aws-chunked",
			"x-amz-trailer":    "x-amz-checksum-crc64nvme",
		})
		if resp.StatusCode != http.StatusOK || resp.Header.Get("x-amz-checksum-crc64nvme") != digest {
			t.Fatalf("chunked PUT with Content-Encoding only = %d, checksum %q, body %s", resp.StatusCode, resp.Header.Get("x-amz-checksum-crc64nvme"), body)
		}
	})

	// Tampered trailer checksum (valid base64 of a different digest) -> BadDigest.
	other := checksum.CRC64NVME.NewHash()
	_, _ = other.Write([]byte("different payload"))
	badDigest := checksum.CRC64NVME.Encode(other.Sum(nil))
	badFrame := chunkedFrame([][]byte{payload}, "x-amz-checksum-crc64nvme:"+badDigest)
	resp, body = env.do(http.MethodPut, "/test-bucket/tampered.bin", bytes.NewReader(badFrame), headers)
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "BadDigest" {
		t.Fatalf("tampered trailer = %d/%s, want 400/BadDigest; body=%s", resp.StatusCode, errorCode(body), body)
	}
	if got := env.head("tampered.bin", nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("HEAD after tampered trailer = %d, want 404", got)
	}

	// Unsupported trailer algorithm is explicit, not ignored.
	unknownHeaders := map[string]string{
		"Content-Encoding":             "aws-chunked",
		"x-amz-content-sha256":         "STREAMING-UNSIGNED-PAYLOAD-TRAILER",
		"x-amz-decoded-content-length": fmt.Sprintf("%d", len(payload)),
		"x-amz-trailer":                "x-amz-checksum-unknown",
	}
	unknownFrame := chunkedFrame([][]byte{payload}, "x-amz-checksum-unknown:"+digest)
	resp, body = env.do(http.MethodPut, "/test-bucket/unknown.bin", bytes.NewReader(unknownFrame), unknownHeaders)
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("unknown trailer algorithm = %d/%s, want 400/InvalidRequest; body=%s", resp.StatusCode, errorCode(body), body)
	}

	// Declared trailer checksum missing from the trailer section.
	missingFrame := chunkedFrame([][]byte{payload})
	resp, body = env.do(http.MethodPut, "/test-bucket/missing-trailer.bin", bytes.NewReader(missingFrame), headers)
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("missing trailer = %d/%s, want 400/InvalidRequest; body=%s", resp.StatusCode, errorCode(body), body)
	}
}

func TestAwsChunkedUnknownLengthStreaming(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := []byte("unknown-length-streaming-payload")
	h := checksum.SHA256.NewHash()
	_, _ = h.Write(payload)
	digest := checksum.SHA256.Encode(h.Sum(nil))
	frame := chunkedFrame([][]byte{payload[:10], payload[10:]}, "x-amz-checksum-sha256:"+digest)

	// Wrapping the bytes in NopCloser hides the concrete seekable reader, so
	// net/http sends the request with chunked transfer encoding and no
	// Content-Length; x-amz-decoded-content-length is intentionally omitted
	// too, which is the case that previously returned 400 InvalidArgument.
	req, err := http.NewRequest(http.MethodPut, env.server.URL+"/test-bucket/unknown-len.bin", io.NopCloser(bytes.NewReader(frame)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("x-amz-content-sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	req.Header.Set("x-amz-trailer", "x-amz-checksum-sha256")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=stub")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("chunked unknown-length request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown-length aws-chunked PUT = %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("x-amz-checksum-sha256"); got != digest {
		t.Fatalf("unknown-length checksum = %q, want %q", got, digest)
	}
	_, stored := env.get("unknown-len.bin", nil)
	if !bytes.Equal(stored, payload) {
		t.Fatalf("stored unknown-length body = %q, want %q", stored, payload)
	}

	// Same aws-chunked stream with a known HTTP Content-Length but no
	// x-amz-decoded-content-length: the wire length must not be mistaken for
	// the decoded object size.
	req2, err := http.NewRequest(http.MethodPut, env.server.URL+"/test-bucket/unknown-decoded-len.bin", bytes.NewReader(frame))
	if err != nil {
		t.Fatalf("new request with encoded content length: %v", err)
	}
	req2.Header.Set("Content-Encoding", "aws-chunked")
	req2.Header.Set("x-amz-content-sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	req2.Header.Set("x-amz-trailer", "x-amz-checksum-sha256")
	req2.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=stub")
	resp2, err := env.client.Do(req2)
	if err != nil {
		t.Fatalf("aws-chunked with encoded Content-Length: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("aws-chunked encoded-length PUT = %d %s", resp2.StatusCode, body2)
	}
	_, stored = env.get("unknown-decoded-len.bin", nil)
	if !bytes.Equal(stored, payload) {
		t.Fatalf("stored encoded-length body = %q, want %q", stored, payload)
	}

	// Plain HTTP chunked upload (not aws-chunked) with unknown length must
	// also be accepted now instead of failing in the quota middleware.
	plainReq, err := http.NewRequest(http.MethodPut, env.server.URL+"/test-bucket/plain-chunked.bin", io.NopCloser(strings.NewReader("plain-chunked-body")))
	if err != nil {
		t.Fatalf("new plain request: %v", err)
	}
	plainReq.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=stub")
	plainResp, err := env.client.Do(plainReq)
	if err != nil {
		t.Fatalf("plain chunked request: %v", err)
	}
	plainBody, _ := io.ReadAll(plainResp.Body)
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusOK {
		t.Fatalf("plain unknown-length PUT = %d %s", plainResp.StatusCode, plainBody)
	}
	_, stored = env.get("plain-chunked.bin", nil)
	if string(stored) != "plain-chunked-body" {
		t.Fatalf("stored plain chunked body = %q", stored)
	}
}

func TestConditionalWritesAreAtomicUnderConcurrency(t *testing.T) {
	env := newStandardTestEnv(t)
	const workers = 8
	var wg sync.WaitGroup
	statuses := make([]int, workers)
	bodies := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf("writer-%d", i)
			bodies[i] = body
			resp, _ := env.do(http.MethodPut, "/test-bucket/race-create.bin", strings.NewReader(body), map[string]string{"If-None-Match": "*"})
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	created := 0
	winnerBody := ""
	for i, status := range statuses {
		switch status {
		case http.StatusOK:
			created++
			winnerBody = bodies[i]
		case http.StatusPreconditionFailed:
		default:
			t.Fatalf("worker %d got unexpected status %d", i, status)
		}
	}
	if created != 1 {
		t.Fatalf("If-None-Match:* race created %d objects, want exactly 1 (statuses=%v)", created, statuses)
	}
	_, stored := env.get("race-create.bin", nil)
	if string(stored) != winnerBody {
		t.Fatalf("stored body = %q, want winning writer's %q", stored, winnerBody)
	}

	// Compare-and-swap via If-Match: only one concurrent updater may win.
	resp, _ := env.put("race-update.bin", "base", nil)
	etag := resp.Header.Get("ETag")
	statuses = make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf("update-%d", i)
			bodies[i] = body
			resp, _ := env.do(http.MethodPut, "/test-bucket/race-update.bin", strings.NewReader(body), map[string]string{"If-Match": etag})
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	updated := 0
	winnerBody = ""
	for i, status := range statuses {
		switch status {
		case http.StatusOK:
			updated++
			winnerBody = bodies[i]
		case http.StatusPreconditionFailed:
		default:
			t.Fatalf("update worker %d got unexpected status %d", i, status)
		}
	}
	if updated != 1 {
		t.Fatalf("If-Match race updates = %d, want exactly 1 (statuses=%v)", updated, statuses)
	}
	_, stored = env.get("race-update.bin", nil)
	if string(stored) != winnerBody {
		t.Fatalf("stored update body = %q, want %q", stored, winnerBody)
	}
}

type initiateMultipartXML struct {
	UploadID string `xml:"UploadId"`
}

type completeMultipartXML struct {
	ETag              string `xml:"ETag"`
	ChecksumCRC32     string `xml:"ChecksumCRC32"`
	ChecksumCRC32C    string `xml:"ChecksumCRC32C"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME"`
	ChecksumSHA1      string `xml:"ChecksumSHA1"`
	ChecksumSHA256    string `xml:"ChecksumSHA256"`
	ChecksumType      string `xml:"ChecksumType"`
}

func (e *standardTestEnv) startMultipart(key string, headers map[string]string) string {
	e.t.Helper()
	resp, body := e.do(http.MethodPost, "/test-bucket/"+key+"?uploads", nil, headers)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("CreateMultipartUpload = %d %s", resp.StatusCode, body)
	}
	var parsed initiateMultipartXML
	if err := xml.Unmarshal(body, &parsed); err != nil || parsed.UploadID == "" {
		e.t.Fatalf("parse initiate result: %v body=%s", err, body)
	}
	return parsed.UploadID
}

func (e *standardTestEnv) uploadPart(key, uploadID string, partNumber int, body string, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	return e.do(http.MethodPut, fmt.Sprintf("/test-bucket/%s?partNumber=%d&uploadId=%s", key, partNumber, uploadID), strings.NewReader(body), headers)
}

func (e *standardTestEnv) completeMultipart(key, uploadID, xmlBody string) (*http.Response, []byte) {
	e.t.Helper()
	return e.do(http.MethodPost, "/test-bucket/"+key+"?uploadId="+uploadID, strings.NewReader(xmlBody), map[string]string{"Content-Type": "application/xml"})
}

func completePartXML(partNumber int, etag, checksumElement, checksumValue string) string {
	checksumXML := ""
	if checksumElement != "" {
		checksumXML = fmt.Sprintf("<%s>%s</%s>", checksumElement, checksumValue, checksumElement)
	}
	return fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag>%s</Part>", partNumber, etag, checksumXML)
}

func TestMultipartChecksumSHA256Composite(t *testing.T) {
	env := newStandardTestEnv(t)
	uploadID := env.startMultipart("multi-sha.bin", map[string]string{"x-amz-checksum-algorithm": "SHA256"})

	part1 := "part-one"
	part2 := "part-two"
	digest1 := checksum.SHA256.Encode(sha256Sum([]byte(part1)))
	digest2 := checksum.SHA256.Encode(sha256Sum([]byte(part2)))
	resp1, body1 := env.uploadPart("multi-sha.bin", uploadID, 1, part1, map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        digest1,
	})
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("UploadPart 1 = %d %s", resp1.StatusCode, body1)
	}
	if got := resp1.Header.Get("x-amz-checksum-sha256"); got != digest1 {
		t.Fatalf("UploadPart 1 checksum = %q, want %q", got, digest1)
	}
	resp2, body2 := env.uploadPart("multi-sha.bin", uploadID, 2, part2, map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        digest2,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("UploadPart 2 = %d %s", resp2.StatusCode, body2)
	}
	if got := resp2.Header.Get("x-amz-checksum-sha256"); got != digest2 {
		t.Fatalf("UploadPart 2 checksum = %q, want %q", got, digest2)
	}

	// A wrong checksum declared for a part in CompleteMultipartUpload must be
	// rejected before the object is assembled.
	raw1, _ := checksum.SHA256.Decode(digest1)
	raw2, _ := checksum.SHA256.Decode(digest2)
	composite := checksum.SHA256.Encode(sha256Sum(append(append([]byte{}, raw1...), raw2...))) + "-2"
	wrongDeclared := checksum.SHA256.Encode(sha256Sum([]byte("wrong part")))
	badComplete := "<CompleteMultipartUpload>" +
		completePartXML(1, resp1.Header.Get("ETag"), "ChecksumSHA256", wrongDeclared) +
		completePartXML(2, resp2.Header.Get("ETag"), "ChecksumSHA256", digest2) +
		"</CompleteMultipartUpload>"
	resp, body := env.completeMultipart("multi-sha.bin", uploadID, badComplete)
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidPart" {
		t.Fatalf("wrong part checksum complete = %d/%s, want 400/InvalidPart; body=%s", resp.StatusCode, errorCode(body), body)
	}
	if got := env.head("multi-sha.bin", nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("HEAD after rejected complete = %d, want 404", got)
	}

	complete := "<CompleteMultipartUpload>" +
		completePartXML(1, resp1.Header.Get("ETag"), "ChecksumSHA256", digest1) +
		completePartXML(2, resp2.Header.Get("ETag"), "ChecksumSHA256", digest2) +
		"</CompleteMultipartUpload>"
	completePath := "/test-bucket/multi-sha.bin?uploadId=" + uploadID
	resp, body = env.do(http.MethodPost, completePath, strings.NewReader(complete), map[string]string{
		"x-amz-checksum-sha256": composite,
		"x-amz-checksum-type":   "COMPOSITE",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CompleteMultipartUpload = %d %s", resp.StatusCode, body)
	}
	var completed completeMultipartXML
	if err := xml.Unmarshal(body, &completed); err != nil {
		t.Fatalf("parse complete result: %v body=%s", err, body)
	}
	if completed.ChecksumSHA256 != composite {
		t.Fatalf("complete ChecksumSHA256 = %q, want composite %q", completed.ChecksumSHA256, composite)
	}
	if completed.ChecksumType != "COMPOSITE" {
		t.Fatalf("complete ChecksumType = %q, want COMPOSITE", completed.ChecksumType)
	}
	if !strings.HasSuffix(strings.Trim(completed.ETag, `"`), "-2") {
		t.Fatalf("complete ETag = %q, want multipart ETag ending in -2", completed.ETag)
	}
	if strings.Trim(completed.ETag, `"`) == composite {
		t.Fatal("ETag and checksum must be independent values")
	}

	head := env.head("multi-sha.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if got := head.Header.Get("x-amz-checksum-sha256"); got != composite {
		t.Fatalf("HEAD multipart checksum = %q, want %q", got, composite)
	}
	if got := head.Header.Get("x-amz-checksum-type"); got != "COMPOSITE" {
		t.Fatalf("HEAD multipart checksum type = %q, want COMPOSITE", got)
	}
	_, full := env.get("multi-sha.bin", nil)
	if string(full) != part1+part2 {
		t.Fatalf("merged body = %q, want %q", full, part1+part2)
	}
	resp, body = env.get("multi-sha.bin?attributes", map[string]string{"x-amz-object-attributes": "ETag,ObjectSize,Checksum"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attributes after multipart = %d %s", resp.StatusCode, body)
	}
	var attrs attributesXML
	if err := xml.Unmarshal(body, &attrs); err != nil {
		t.Fatalf("parse multipart attributes: %v body=%s", err, body)
	}
	if attrs.ObjectSize != int64(len(part1)+len(part2)) || attrs.Checksum.SHA256 != composite || attrs.Checksum.ChecksumType != "COMPOSITE" {
		t.Fatalf("multipart attributes = %+v", attrs)
	}
}

func TestUploadPartReturnsChecksumFromSession(t *testing.T) {
	env := newStandardTestEnv(t)
	const key, payload = "session-checksum.bin", "part"
	uploadID := env.startMultipart(key, map[string]string{"x-amz-checksum-algorithm": "CRC64NVME"})
	resp, body := env.uploadPart(key, uploadID, 1, payload, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("UploadPart = %d %s", resp.StatusCode, body)
	}
	want := checksum.CRC64NVME.Encode(crc64Of([]byte(payload)))
	if got := resp.Header.Get("x-amz-checksum-crc64nvme"); got != want {
		t.Fatalf("UploadPart checksum = %q, want %q", got, want)
	}
}

func TestMultipartChecksumCRC64NVMEIsFullObject(t *testing.T) {
	env := newStandardTestEnv(t)
	uploadID := env.startMultipart("multi-crc.bin", map[string]string{
		"x-amz-checksum-algorithm": "CRC64NVME",
		"x-amz-checksum-type":      "FULL_OBJECT",
	})
	part1 := "abcdefghij"
	part2 := "klmnopqrst"
	digest1 := checksum.CRC64NVME.Encode(crc64Of([]byte(part1)))
	digest2 := checksum.CRC64NVME.Encode(crc64Of([]byte(part2)))

	resp1, body1 := env.uploadPart("multi-crc.bin", uploadID, 1, part1, map[string]string{
		"x-amz-sdk-checksum-algorithm": "CRC64NVME",
		"x-amz-checksum-crc64nvme":     digest1,
	})
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("UploadPart 1 = %d %s", resp1.StatusCode, body1)
	}
	resp2, body2 := env.uploadPart("multi-crc.bin", uploadID, 2, part2, map[string]string{
		"x-amz-sdk-checksum-algorithm": "CRC64NVME",
		"x-amz-checksum-crc64nvme":     digest2,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("UploadPart 2 = %d %s", resp2.StatusCode, body2)
	}
	fullDigest := checksum.CRC64NVME.Encode(crc64Of([]byte(part1 + part2)))
	complete := "<CompleteMultipartUpload>" +
		completePartXML(1, resp1.Header.Get("ETag"), "ChecksumCRC64NVME", digest1) +
		completePartXML(2, resp2.Header.Get("ETag"), "ChecksumCRC64NVME", digest2) +
		"</CompleteMultipartUpload>"
	completePath := "/test-bucket/multi-crc.bin?uploadId=" + uploadID
	if resp, body := env.put("multi-crc.bin", "prior contents", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed existing object = %d %s", resp.StatusCode, body)
	}
	rejected := []struct {
		name    string
		headers map[string]string
		code    string
	}{
		{"wrong digest", map[string]string{"x-amz-checksum-crc64nvme": digest1}, "BadDigest"},
		{"invalid digest", map[string]string{"x-amz-checksum-crc64nvme": "invalid"}, "InvalidDigest"},
		{"wrong type", map[string]string{"x-amz-checksum-type": "COMPOSITE"}, "BadDigest"},
	}
	for _, tc := range rejected {
		if !t.Run(tc.name, func(t *testing.T) {
			resp, body := env.do(http.MethodPost, completePath, strings.NewReader(complete), tc.headers)
			if resp.StatusCode != http.StatusBadRequest || errorCode(body) != tc.code {
				t.Fatalf("CompleteMultipartUpload = %d/%s, want 400/%s; body=%s", resp.StatusCode, errorCode(body), tc.code, body)
			}
			_, current := env.get("multi-crc.bin", nil)
			if string(current) != "prior contents" {
				t.Fatalf("rejected completion changed existing object to %q", current)
			}
		}) {
			return
		}
	}
	resp, body := env.do(http.MethodPost, completePath, strings.NewReader(complete), map[string]string{
		"x-amz-checksum-crc64nvme": fullDigest,
		"x-amz-checksum-type":      "FULL_OBJECT",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CompleteMultipartUpload = %d %s", resp.StatusCode, body)
	}
	var completed completeMultipartXML
	if err := xml.Unmarshal(body, &completed); err != nil {
		t.Fatalf("parse complete: %v body=%s", err, body)
	}
	if completed.ChecksumCRC64NVME != fullDigest {
		t.Fatalf("complete ChecksumCRC64NVME = %q, want full-object %q", completed.ChecksumCRC64NVME, fullDigest)
	}
	if completed.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("complete ChecksumType = %q, want FULL_OBJECT", completed.ChecksumType)
	}
	head := env.head("multi-crc.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if got := head.Header.Get("x-amz-checksum-crc64nvme"); got != fullDigest {
		t.Fatalf("HEAD crc64nvme = %q, want %q", got, fullDigest)
	}
	if got := head.Header.Get("x-amz-checksum-type"); got != "FULL_OBJECT" {
		t.Fatalf("HEAD checksum type = %q, want FULL_OBJECT", got)
	}
}

func crc64Of(data []byte) []byte {
	h := checksum.CRC64NVME.NewHash()
	_, _ = h.Write(data)
	return h.Sum(nil)
}

func TestMultipartChecksumRejectsInvalidUploadPartAndAlgorithm(t *testing.T) {
	env := newStandardTestEnv(t)

	// Invalid checksum algorithm on CreateMultipartUpload.
	resp, body := env.do(http.MethodPost, "/test-bucket/bad-algo.bin?uploads", nil, map[string]string{
		"x-amz-checksum-algorithm": "NOT-AN-ALGO",
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("Create with invalid algorithm = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}
	// Invalid checksum type on CreateMultipartUpload.
	resp, body = env.do(http.MethodPost, "/test-bucket/bad-type.bin?uploads", nil, map[string]string{
		"x-amz-checksum-algorithm": "SHA256",
		"x-amz-checksum-type":      "NOT-A-TYPE",
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("Create with invalid type = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}

	// Bad part checksum returns BadDigest and the part is not usable.
	uploadID := env.startMultipart("bad-part.bin", map[string]string{"x-amz-checksum-algorithm": "SHA256"})
	wrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	resp, body = env.uploadPart("bad-part.bin", uploadID, 1, "payload", map[string]string{
		"x-amz-sdk-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":        wrong,
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "BadDigest" {
		t.Fatalf("UploadPart bad checksum = %d/%s, want 400/BadDigest", resp.StatusCode, errorCode(body))
	}
	// Uploading a part with an algorithm that conflicts with the session.
	uploadID2 := env.startMultipart("conflict-part.bin", map[string]string{"x-amz-checksum-algorithm": "SHA256"})
	resp, body = env.uploadPart("conflict-part.bin", uploadID2, 1, "payload", map[string]string{
		"x-amz-sdk-checksum-algorithm": "CRC32",
		"x-amz-checksum-crc32":         "AAAAAA==",
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("UploadPart algorithm mismatch = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}
}

func TestUnsupportedSubresourcesReturnNotImplemented(t *testing.T) {
	env := newStandardTestEnv(t)
	if resp, body := env.put("sub.bin", "payload", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", resp.StatusCode, body)
	}
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/test-bucket/sub.bin?acl", ""},
		{http.MethodPut, "/test-bucket/sub.bin?acl", "<AccessControlPolicy/>"},
		{http.MethodGet, "/test-bucket/sub.bin?versionId=abc", ""},
		{http.MethodGet, "/test-bucket/sub.bin?restore", ""},
		{http.MethodGet, "/test-bucket/sub.bin?uploads", ""},
		{http.MethodGet, "/test-bucket?policy", ""},
		{http.MethodPut, "/test-bucket?versioning", "<VersioningConfiguration/>"},
		{http.MethodGet, "/test-bucket?versions", ""},
		{http.MethodGet, "/test-bucket?tagging", ""},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp, body := env.do(tc.method, tc.path, strings.NewReader(tc.body), nil)
			if resp.StatusCode != http.StatusNotImplemented || errorCode(body) != "NotImplemented" {
				t.Fatalf("response = %d/%s, want 501/NotImplemented; body=%s", resp.StatusCode, errorCode(body), body)
			}
		})
	}
}

func TestUploadPartCopyReturnsNotImplemented(t *testing.T) {
	env := newStandardTestEnv(t)
	if resp, body := env.put("copy-src.bin", "copy source", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", resp.StatusCode, body)
	}
	uploadID := env.startMultipart("copy-dst.bin", nil)
	resp, body := env.do(http.MethodPut,
		fmt.Sprintf("/test-bucket/copy-dst.bin?partNumber=1&uploadId=%s", uploadID),
		nil, map[string]string{"x-amz-copy-source": "/test-bucket/copy-src.bin"})
	if resp.StatusCode != http.StatusNotImplemented || errorCode(body) != "NotImplemented" {
		t.Fatalf("UploadPartCopy = %d/%s, want 501/NotImplemented; body=%s", resp.StatusCode, errorCode(body), body)
	}
}

type copyObjectResultXML struct {
	ETag              string `xml:"ETag"`
	ChecksumSHA256    string `xml:"ChecksumSHA256"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME"`
	ChecksumType      string `xml:"ChecksumType"`
}

func TestCopyObjectWithChecksum(t *testing.T) {
	env := newStandardTestEnv(t)
	payload := "copy-with-checksum"
	if resp, body := env.put("copy-checksum-src.bin", payload, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", resp.StatusCode, body)
	}
	want := checksum.SHA256.Encode(sha256Sum([]byte(payload)))
	resp, body := env.do(http.MethodPut, "/test-bucket/copy-checksum-dst.bin", nil, map[string]string{
		"x-amz-copy-source":        "/test-bucket/copy-checksum-src.bin",
		"x-amz-checksum-algorithm": "SHA256",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CopyObject with checksum = %d %s", resp.StatusCode, body)
	}
	var copied copyObjectResultXML
	if err := xml.Unmarshal(body, &copied); err != nil {
		t.Fatalf("parse copy result: %v body=%s", err, body)
	}
	if copied.ChecksumSHA256 != want || copied.ChecksumType != "FULL_OBJECT" {
		t.Fatalf("copy result checksum = %q/%q, want %q/FULL_OBJECT", copied.ChecksumSHA256, copied.ChecksumType, want)
	}
	head := env.head("copy-checksum-dst.bin", map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if got := head.Header.Get("x-amz-checksum-sha256"); got != want {
		t.Fatalf("destination checksum = %q, want %q", got, want)
	}
	t.Run("inherit source checksum", func(t *testing.T) {
		resp, body := env.do(http.MethodPut, "/test-bucket/copy-checksum-inherited.bin", nil, map[string]string{
			"x-amz-copy-source": "/test-bucket/copy-checksum-dst.bin",
		})
		var result copyObjectResultXML
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CopyObject = %d %s", resp.StatusCode, body)
		}
		if err := xml.Unmarshal(body, &result); err != nil {
			t.Fatalf("parse copy result: %v", err)
		}
		if result.ChecksumSHA256 != want || result.ChecksumType != "FULL_OBJECT" {
			t.Fatalf("inherited checksum = %q/%q, want %q/FULL_OBJECT", result.ChecksumSHA256, result.ChecksumType, want)
		}
	})
	// Copy with an explicit wrong checksum value fails and does not create the
	// destination object.
	wrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	resp, body = env.do(http.MethodPut, "/test-bucket/copy-checksum-bad.bin", nil, map[string]string{
		"x-amz-copy-source":        "/test-bucket/copy-checksum-src.bin",
		"x-amz-checksum-algorithm": "SHA256",
		"x-amz-checksum-sha256":    wrong,
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "BadDigest" {
		t.Fatalf("CopyObject wrong checksum = %d/%s, want 400/BadDigest; body=%s", resp.StatusCode, errorCode(body), body)
	}
	if got := env.head("copy-checksum-bad.bin", nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("destination exists after bad copy checksum: %d", got)
	}
	// Unsupported checksum algorithm on CopyObject is explicit.
	resp, body = env.do(http.MethodPut, "/test-bucket/copy-checksum-bad-algo.bin", nil, map[string]string{
		"x-amz-copy-source":        "/test-bucket/copy-checksum-src.bin",
		"x-amz-checksum-algorithm": "BOGUS",
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
		t.Fatalf("CopyObject unsupported algorithm = %d/%s, want 400/InvalidRequest", resp.StatusCode, errorCode(body))
	}
}

func TestChecksumHeaderEdgeCasesRejectedExplicitly(t *testing.T) {
	env := newStandardTestEnv(t)
	digest := checksum.SHA256.Encode(sha256Sum([]byte("payload")))
	cases := []struct {
		name    string
		headers map[string]string
	}{
		{
			name: "COMPOSITE type on PutObject",
			headers: map[string]string{
				"x-amz-checksum-type":          "COMPOSITE",
				"x-amz-checksum-sha256":        digest,
				"x-amz-sdk-checksum-algorithm": "SHA256",
			},
		},
		{
			name: "trailer without aws-chunked",
			headers: map[string]string{
				"x-amz-trailer":         "x-amz-checksum-sha256",
				"x-amz-checksum-sha256": digest,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.put("edge.bin", "payload", tc.headers)
			if resp.StatusCode != http.StatusBadRequest || errorCode(body) != "InvalidRequest" {
				t.Fatalf("response = %d/%s, want 400/InvalidRequest; body=%s", resp.StatusCode, errorCode(body), body)
			}
		})
	}
	// GetObjectAttributes ObjectParts is a known but unimplemented attribute.
	resp, body := env.put("edge-attrs.bin", "payload", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed put = %d %s", resp.StatusCode, body)
	}
	resp, body = env.get("edge-attrs.bin?attributes", map[string]string{"x-amz-object-attributes": "ObjectParts"})
	if resp.StatusCode != http.StatusNotImplemented || errorCode(body) != "NotImplemented" {
		t.Fatalf("ObjectParts attributes = %d/%s, want 501/NotImplemented; body=%s", resp.StatusCode, errorCode(body), body)
	}
}
