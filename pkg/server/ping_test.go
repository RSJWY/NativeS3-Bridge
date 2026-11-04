package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	"github.com/RSJWY/NativeS3-Bridge/pkg/ping"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

// TestRouterPingBypassesMiddlewareChain 验证 GET/HEAD /ping 在整条中间件链
// (auth/限流/配额/日志)之外直接应答:匿名拨测不需要任何凭据。其余请求保留
// S3 语义,名为 "ping" 的 bucket 仍可建删和读写对象。
func TestRouterPingBypassesMiddlewareChain(t *testing.T) {
	gdb := newServerTestDB(t)
	dataRoot := t.TempDir()
	backend, err := storage.NewFileBackend(dataRoot)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	bucketStore := storage.NewBucketStore(gdb, dataRoot, storage.DefaultBucketACLCacheTTL)
	stub := &stubAuthenticator{}
	router := NewRouter(backend, nil, bucketStore, stub, func(uint, int64, quota.Op) error { return nil }, nil, config.RateLimitConfig{})

	// 匿名 GET /ping:200 "pong",且未触发任何签名校验。
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, ping.Path, nil))
	if rr.Code != http.StatusOK || rr.Body.String() != ping.Body {
		t.Fatalf("GET /ping = %d %q, want 200 %q", rr.Code, rr.Body.String(), ping.Body)
	}
	if stub.verifyCalls != 0 {
		t.Fatalf("authenticator verify calls = %d, want 0 (ping must bypass auth)", stub.verifyCalls)
	}

	// HEAD /ping 同样可用。
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodHead, ping.Path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("HEAD /ping status = %d, want 200", rr.Code)
	}

	// 对照:对象路径不短路,匿名 GET 仍要过认证链(403)。
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/ping/key.txt", nil))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("GET /ping/key.txt status = %d, want 403 (must go through auth chain)", rr.Code)
	}

	// 名为 "ping" 的 bucket 写入不受影响:签名 PUT 正常落对象。
	stub = &stubAuthenticator{}
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, requestBody(headerSignedRequest(http.MethodPut, "/ping/key.txt"), "hello"))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /ping/key.txt status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if _, err := backend.HeadObject("ping", "key.txt"); err != nil {
		t.Fatalf("object not stored in bucket ping: %v", err)
	}
}
