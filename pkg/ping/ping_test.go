package ping

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandlerResponses(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		wantStatus int
		wantBody   string
	}{
		{"get", http.MethodGet, http.StatusOK, Body},
		// httptest.NewRecorder 不模拟 net/http 对 HEAD 丢弃 body 的行为,
		// 记录器里仍能看到写入的 body;真实服务端响应头/状态一致即可。
		{"head", http.MethodHead, http.StatusOK, Body},
		{"post rejected", http.MethodPost, http.StatusMethodNotAllowed, "method not allowed\n"},
		{"delete rejected", http.MethodDelete, http.StatusMethodNotAllowed, "method not allowed\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			Handler(rr, httptest.NewRequest(tc.method, Path, nil))
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tc.wantStatus)
			}
			if rr.Body.String() != tc.wantBody {
				t.Fatalf("body = %q, want %q", rr.Body.String(), tc.wantBody)
			}
			if tc.wantStatus == http.StatusOK {
				if ct := rr.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
					t.Fatalf("content-type = %q", ct)
				}
				if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
					t.Fatalf("cache-control = %q, want no-store", cc)
				}
			}
		})
	}
}

func TestMiddlewareShortCircuitsProbeOnly(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	handler := Middleware(next)

	// GET /ping 短路,不落到下游链。
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, Path, nil))
	if rr.Code != http.StatusOK || rr.Body.String() != Body {
		t.Fatalf("GET /ping = %d %q, want 200 %q", rr.Code, rr.Body.String(), Body)
	}

	// HEAD /ping 同样短路。
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodHead, Path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("HEAD /ping status = %d, want 200", rr.Code)
	}

	// 其他路径原样透传。
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("GET /other status = %d, want teapot passthrough", rr.Code)
	}

	// 探测路径上的其他方法(如对名为 ping 的 bucket 的 PUT)也透传,保留 S3 语义。
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, Path, nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("PUT /ping status = %d, want teapot passthrough", rr.Code)
	}
}
