package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	"github.com/RSJWY/NativeS3-Bridge/pkg/handlers"
	"github.com/RSJWY/NativeS3-Bridge/pkg/ping"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

type Middleware func(http.Handler) http.Handler

type ACLLookup func(bucket string) (acl string, exists bool, err error)

var s3RequestIDCounter uint64

type Router struct {
	objectHandler    *handlers.ObjectHandler
	bucketHandler    *handlers.BucketHandler
	multipartHandler *handlers.MultipartHandler
	bucketStore      *storage.BucketStore
	chain            []Middleware
	managed          bool
}

func NewRouter(backend storage.Backend, multipartStore *storage.MultipartStore, bucketStore *storage.BucketStore, authenticator auth.Authenticator, commit handlers.UsageCommitter, emitter handlers.EventEmitter, rateLimit config.RateLimitConfig) http.Handler {
	_, h := newRouter(backend, multipartStore, bucketStore, authenticator, handlers.NewObjectHandlerWithHooks(backend, commit, emitter), handlers.NewMultipartHandlerWithHooks(multipartStore, commit, emitter), handlers.NewBucketHandler(backend, bucketStore), AnonRateLimit(rateLimit), Quota, false)
	return h
}

func NewRouterWithQuotaManager(backend storage.Backend, multipartStore *storage.MultipartStore, bucketStore *storage.BucketStore, authenticator auth.Authenticator, manager handlers.QuotaManager, boundCredentialChecker func(string) (bool, error), emitter handlers.EventEmitter, rateLimit config.RateLimitConfig) http.Handler {
	_, h := newRouter(backend, multipartStore, bucketStore, authenticator, handlers.NewObjectHandlerWithQuotaManager(backend, manager, emitter), handlers.NewMultipartHandlerWithQuotaManager(multipartStore, manager, emitter), handlers.NewBucketHandlerWithCredentialChecker(backend, bucketStore, boundCredentialChecker), AnonRateLimit(rateLimit), QuotaWithReservations, false)
	return h
}

func NewManagedRouterWithQuotaManager(backend storage.Backend, multipartStore *storage.MultipartStore, bucketStore *storage.BucketStore, authenticator auth.Authenticator, manager handlers.QuotaManager, emitter handlers.EventEmitter, rateLimit *RateLimitController) http.Handler {
	_, h := NewManagedRouterWithQuotaManagerParts(backend, multipartStore, bucketStore, authenticator, manager, emitter, rateLimit)
	return h
}

// NewManagedRouterWithQuotaManagerParts 返回 managed 路由的 Router 与套好
// 中间件的 handler;Router 供启动前注入遥测计数器等可选依赖。
func NewManagedRouterWithQuotaManagerParts(backend storage.Backend, multipartStore *storage.MultipartStore, bucketStore *storage.BucketStore, authenticator auth.Authenticator, manager handlers.QuotaManager, emitter handlers.EventEmitter, rateLimit *RateLimitController) (*Router, http.Handler) {
	return newRouter(backend, multipartStore, bucketStore, authenticator,
		handlers.NewObjectHandlerWithQuotaManager(backend, manager, emitter),
		handlers.NewMultipartHandlerWithQuotaManager(multipartStore, manager, emitter),
		handlers.NewManagedBucketHandler(backend, bucketStore), rateLimit.Middleware(), QuotaWithReservations, true)
}

func newRouter(backend storage.Backend, multipartStore *storage.MultipartStore, bucketStore *storage.BucketStore, authenticator auth.Authenticator, objectHandler *handlers.ObjectHandler, multipartHandler *handlers.MultipartHandler, bucketHandler *handlers.BucketHandler, rateLimitMiddleware Middleware, quotaMiddleware Middleware, managed bool) (*Router, http.Handler) {
	r := &Router{
		objectHandler:    objectHandler,
		bucketHandler:    bucketHandler,
		multipartHandler: multipartHandler,
		bucketStore:      bucketStore,
		chain:            []Middleware{Recover, Logging, rateLimitMiddleware, Auth(authenticator, bucketStore.GetACL), AwsChunked, quotaMiddleware},
		managed:          managed,
	}
	return r, r.handler()
}

// handler 把 dispatch 套上中间件链,得到最终可服务的 http.Handler。
func (r *Router) handler() http.Handler {
	var h http.Handler = http.HandlerFunc(r.dispatch)
	for i := len(r.chain) - 1; i >= 0; i-- {
		h = r.chain[i](h)
	}
	// 探活端点挂在整条中间件链之外:签名、限流、配额、访问日志都不应挡住或记录
	// 外部拨测(uptime kuma)的 GET /ping,拨测流量也不进 request_stats。
	// S3 语义因此让位:名为 "ping" 的 bucket,其 GET/HEAD(列对象/HeadBucket)
	// 被该路径遮蔽;PUT/DELETE 建删 bucket 及对象读写不受影响。
	return ping.Middleware(h)
}

// SetTelemetryRecorder 把节点级遥测计数器下发到对象/分片处理器。
func (r *Router) SetTelemetryRecorder(recorder handlers.TelemetryRecorder) {
	r.objectHandler.SetTelemetryRecorder(recorder)
	r.multipartHandler.SetTelemetryRecorder(recorder)
}

func AnonRateLimit(cfg config.RateLimitConfig) Middleware {
	return NewRateLimitController(cfg).Middleware()
}

func writeSlowDown(w http.ResponseWriter, r *http.Request) {
	handlers.WriteS3Error(w, "SlowDown", http.StatusServiceUnavailable, r.URL.Path)
}

func (r *Router) dispatch(w http.ResponseWriter, req *http.Request) {
	bucket, key := parseS3Path(req.URL.Path)
	if rejectUnsupportedSubresources(w, req, bucket, key) {
		return
	}
	if bucket == "" {
		if req.Method == http.MethodGet {
			r.bucketHandler.ListBuckets(w, req)
			return
		}
		handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
		return
	}
	if r.managed && !(key == "" && (req.Method == http.MethodPut || req.Method == http.MethodDelete)) {
		_, exists, err := r.bucketStore.GetACL(bucket)
		if err != nil {
			handlers.WriteS3Error(w, "InternalError", http.StatusInternalServerError, req.URL.Path)
			return
		}
		if !exists {
			handlers.WriteS3Error(w, "NoSuchBucket", http.StatusNotFound, req.URL.Path)
			return
		}
	}

	if key == "" {
		switch req.Method {
		case http.MethodPut:
			r.bucketHandler.CreateBucket(w, req, bucket)
		case http.MethodDelete:
			r.bucketHandler.DeleteBucket(w, req, bucket)
		case http.MethodHead:
			r.bucketHandler.HeadBucket(w, req, bucket)
		case http.MethodPost:
			if hasQuery(req, "delete") {
				r.objectHandler.DeleteObjects(w, req, bucket)
				return
			}
			handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
		case http.MethodGet:
			if hasQuery(req, "location") {
				r.bucketHandler.GetBucketLocation(w, req, bucket)
				return
			}
			if hasQuery(req, "versioning") {
				r.bucketHandler.GetBucketVersioning(w, req, bucket)
				return
			}
			if hasQuery(req, "uploads") {
				r.multipartHandler.ListUploads(w, req, bucket)
				return
			}
			r.objectHandler.ListObjectsV2(w, req, bucket)
		default:
			handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
		}
		return
	}

	if r.shouldEnsureBucketMetadata(req, bucket, key) {
		if err := r.bucketStore.Create(bucket); err != nil {
			writeBucketMetadataError(w, err, req.URL.Path)
			return
		}
	}

	// GetObjectAttributes is selected by the bare ?attributes query parameter;
	// the actual attribute list is carried in x-amz-object-attributes.
	if hasQuery(req, "attributes") {
		if req.Method != http.MethodGet {
			handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
			return
		}
		r.objectHandler.GetAttributes(w, req, bucket, key)
		return
	}

	if hasQuery(req, "tagging") {
		switch req.Method {
		case http.MethodPut:
			r.objectHandler.PutTagging(w, req, bucket, key)
		case http.MethodGet:
			r.objectHandler.GetTagging(w, req, bucket, key)
		case http.MethodDelete:
			r.objectHandler.DeleteTagging(w, req, bucket, key)
		default:
			handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
		}
		return
	}

	if hasQuery(req, "uploads") && req.Method == http.MethodPost {
		r.multipartHandler.Create(w, req, bucket, key)
		return
	}

	if req.URL.Query().Get("uploadId") != "" {
		switch req.Method {
		case http.MethodPut:
			r.multipartHandler.UploadPart(w, req, bucket, key)
		case http.MethodPost:
			r.multipartHandler.Complete(w, req, bucket, key)
		case http.MethodDelete:
			r.multipartHandler.Abort(w, req, bucket, key)
		case http.MethodGet:
			r.multipartHandler.ListParts(w, req, bucket, key)
		default:
			handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
		}
		return
	}

	switch req.Method {
	case http.MethodPut:
		if handlers.IsCopyRequest(req) {
			if r.managed {
				sourceBucket, err := handlers.CopySourceBucket(req)
				if err != nil {
					handlers.WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, req.URL.Path)
					return
				}
				_, exists, err := r.bucketStore.GetACL(sourceBucket)
				if err != nil {
					handlers.WriteS3Error(w, "InternalError", http.StatusInternalServerError, req.URL.Path)
					return
				}
				if !exists {
					handlers.WriteS3Error(w, "NoSuchBucket", http.StatusNotFound, req.URL.Path)
					return
				}
				if identity, ok := auth.IdentityFromContext(req.Context()); ok && identity != nil && identity.Bucket != "" && identity.Bucket != sourceBucket {
					handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, req.URL.Path)
					return
				}
			}
			r.objectHandler.Copy(w, req, bucket, key)
			return
		}
		r.objectHandler.Put(w, req, bucket, key)
	case http.MethodGet:
		r.objectHandler.Get(w, req, bucket, key)
	case http.MethodHead:
		r.objectHandler.Head(w, req, bucket, key)
	case http.MethodDelete:
		r.objectHandler.Delete(w, req, bucket, key)
	default:
		handlers.WriteS3Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed, req.URL.Path)
	}
}

func (r *Router) shouldEnsureBucketMetadata(req *http.Request, bucket, key string) bool {
	if r.managed || r.bucketStore == nil || bucket == "" || key == "" {
		return false
	}
	if req.Method == http.MethodPut && !hasQuery(req, "tagging") && req.URL.Query().Get("uploadId") == "" {
		return true
	}
	return req.Method == http.MethodPost && hasQuery(req, "uploads")
}

func hasQuery(r *http.Request, key string) bool {
	_, ok := r.URL.Query()[key]
	return ok
}

func writeBucketMetadataError(w http.ResponseWriter, err error, resource string) {
	switch {
	case errors.Is(err, storage.ErrInvalidBucketName):
		handlers.WriteS3Error(w, "InvalidBucketName", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidPath):
		handlers.WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, resource)
	default:
		handlers.WriteS3Error(w, "InternalError", http.StatusInternalServerError, resource)
	}
}

func parseS3Path(rawPath string) (string, string) {
	trimmed := strings.TrimPrefix(rawPath, "/")
	if trimmed == "" {
		return "", ""
	}
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], parts[1]
}

func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("panic in request", "panic", recovered)
				handlers.WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		requestID := newS3RequestID(started)
		w.Header().Set("x-amz-request-id", requestID)
		statusWriter := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			slog.Info("s3 request", "request_id", requestID, "method", r.Method, "path", r.URL.Path, "status", statusWriter.status, "elapsed", time.Since(started))
		}()
		next.ServeHTTP(statusWriter, r)
	})
}

func newS3RequestID(t time.Time) string {
	seq := atomic.AddUint64(&s3RequestIDCounter, 1)
	return fmt.Sprintf("req-%016x-%08x", t.UTC().UnixNano(), seq&0xffffffff)
}

func Auth(authenticator auth.Authenticator, aclLookup ACLLookup) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hasCredentials(r) {
				var id *auth.Identity
				var streaming *auth.StreamingAuth
				var err error
				if streamingAuthenticator, ok := authenticator.(auth.StreamingAuthenticator); ok {
					id, streaming, err = streamingAuthenticator.VerifyStreaming(r)
				} else {
					id, err = authenticator.Verify(r)
				}
				if err != nil {
					code := auth.ErrorCode(err)
					logAuthDenied(w, r, "verify_failed", code)
					handlers.WriteS3Error(w, code, http.StatusForbidden, r.URL.Path)
					return
				}
				if id.Bucket != "" {
					bucket, _ := parseS3Path(r.URL.Path)
					if bucket != id.Bucket {
						logAuthDenied(w, r, "bucket_mismatch", auth.CodeAccessDenied, "bound_bucket", id.Bucket, "request_bucket", bucket)
						handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
						return
					}
				}
				ctx := auth.WithIdentity(r.Context(), id)
				ctx = auth.WithStreamingAuth(ctx, streaming)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			bucket, key := parseS3Path(r.URL.Path)
			if !isAnonymousObjectRead(r, bucket, key) {
				logAuthDenied(w, r, "credentials_required", auth.CodeAccessDenied)
				handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
				return
			}
			if aclLookup == nil {
				logAuthDenied(w, r, "acl_lookup_unavailable", auth.CodeAccessDenied, "bucket", bucket)
				handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
				return
			}
			acl, exists, err := aclLookup(bucket)
			if err != nil {
				logAuthDenied(w, r, "acl_lookup_failed", "InternalError", "bucket", bucket, "error", err)
				handlers.WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
				return
			}
			if !exists || acl != storage.ACLPublicRead {
				logAuthDenied(w, r, "anonymous_not_allowed", auth.CodeAccessDenied, "bucket", bucket, "bucket_exists", exists, "acl", acl)
				handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), auth.AnonymousIdentity())))
		})
	}
}

func logAuthDenied(w http.ResponseWriter, r *http.Request, reason, code string, attrs ...any) {
	args := []any{
		"request_id", w.Header().Get("x-amz-request-id"),
		"method", r.Method,
		"path", r.URL.Path,
		"reason", reason,
		"code", code,
	}
	slog.Warn("s3 auth denied", append(args, attrs...)...)
}

func hasCredentials(r *http.Request) bool {
	return r.Header.Get("Authorization") != "" || auth.HasPresignQuery(r)
}

func isAnonymousObjectRead(r *http.Request, bucket, key string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if bucket == "" || key == "" {
		return false
	}
	return !hasAnonymousBlockedSubresource(r)
}

func hasAnonymousBlockedSubresource(r *http.Request) bool {
	query := r.URL.Query()
	for _, key := range []string{"tagging", "uploads", "uploadId", "acl", "tags"} {
		if _, ok := query[key]; ok {
			return true
		}
	}
	return false
}

func Quota(next http.Handler) http.Handler {
	return quotaMiddleware(next, true)
}

func QuotaWithReservations(next http.Handler) http.Handler {
	return quotaMiddleware(next, false)
}

func quotaMiddleware(next http.Handler, precheck bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucket, key := parseS3Path(r.URL.Path)
		if r.Method == http.MethodPut && bucket != "" && key != "" && !hasQuery(r, "tagging") && r.URL.Query().Get("uploadId") == "" && r.Header.Get("x-amz-copy-source") == "" {
			id, ok := auth.IdentityFromContext(r.Context())
			if !ok || id == nil {
				handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
				return
			}
			size := contentLengthForQuota(r)
			if size < 0 {
				// Unknown-length streaming upload (HTTP chunked, or aws-chunked
				// without x-amz-decoded-content-length, which is what Go SDKs
				// send for non-seekable bodies). Spool the decoded body to a
				// temporary file to learn its size, then continue through the
				// normal quota reservation path. Quota precheck cannot happen
				// before the size is known.
				var spool *spooledBody
				var spoolErr error
				size, spool, spoolErr = spoolUnknownLengthBody(r)
				if spoolErr != nil {
					handlers.WriteStorageError(w, spoolErr, r.URL.Path)
					return
				}
				defer spool.CloseAndRemove()
			}
			if precheck {
				if err := quota.Check(id, size); err != nil {
					if errors.Is(err, quota.ErrQuotaExceeded) {
						handlers.WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, r.URL.Path)
						return
					}
					handlers.WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
					return
				}
			}
			if r.Body != nil {
				r.Body = &quotaLimitReadCloser{reader: r.Body, closer: r.Body, remaining: size}
			}
			r = r.WithContext(quota.WithDeclaredSize(r.Context(), size))
		}
		next.ServeHTTP(w, r)
	})
}

type quotaLimitReadCloser struct {
	reader    io.Reader
	closer    io.Closer
	remaining int64
}

func (r *quotaLimitReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		var probe [1]byte
		n, err := r.reader.Read(probe[:])
		if n > 0 {
			return 0, quota.ErrQuotaExceeded
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (r *quotaLimitReadCloser) Close() error {
	return r.closer.Close()
}

func contentLengthForQuota(r *http.Request) int64 {
	if raw := r.Header.Get("x-amz-decoded-content-length"); raw != "" {
		size, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return -1
		}
		return size
	}
	return r.ContentLength
}

// spooledBody is the temporary file backing an upload whose length was not
// known when the request arrived. The file is removed after the handler
// returns (or after an early quota rejection).
type spooledBody struct {
	file *os.File
	name string
}

func (s *spooledBody) Read(p []byte) (int, error) { return s.file.Read(p) }
func (s *spooledBody) Close() error               { return s.file.Close() }

func (s *spooledBody) CloseAndRemove() {
	_ = s.file.Close()
	_ = os.Remove(s.name)
}

// spoolUnknownLengthBody drains r.Body (already aws-chunked-decoded when
// applicable) into a temp file and replaces r.Body with the rewinded file, so
// downstream code sees an ordinary known-length request.
func spoolUnknownLengthBody(r *http.Request) (int64, *spooledBody, error) {
	if r.Body == nil {
		return 0, nil, errors.New("missing request body")
	}
	tmp, err := os.CreateTemp("", "natives3-upload-*")
	if err != nil {
		return 0, nil, err
	}
	name := tmp.Name()
	written, copyErr := io.Copy(tmp, r.Body)
	if copyErr != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return 0, nil, copyErr
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return 0, nil, err
	}
	spool := &spooledBody{file: tmp, name: name}
	r.Body = spool
	r.ContentLength = written
	return written, spool, nil
}

// unsupportedS3Subresources lists subresources/parameters whose S3 semantics
// this server does not implement. Requests using them must fail explicitly
// instead of falling through to an unrelated object/bucket operation and
// returning a misleading 200.
var unsupportedS3Subresources = map[string]struct{}{
	"acl": {}, "policy": {}, "cors": {}, "lifecycle": {}, "encryption": {},
	"website": {}, "logging": {}, "notification": {}, "replication": {},
	"accelerate": {}, "requestpayment": {}, "analytics": {}, "inventory": {},
	"metrics": {}, "intelligent-tiering": {}, "ownershipcontrols": {},
	"publicaccessblock": {}, "object-lock": {}, "legal-hold": {}, "retention": {},
	"restore": {}, "select": {}, "torrent": {}, "versions": {}, "versionid": {},
}

func rejectUnsupportedSubresources(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
	if bucket == "" {
		return false
	}
	query := r.URL.Query()
	for name := range query {
		if _, unsupported := unsupportedS3Subresources[strings.ToLower(name)]; unsupported {
			handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
				fmt.Sprintf("S3 subresource or parameter %q is not implemented", name))
			return true
		}
	}
	// Known subresources that are implemented only for some methods or scopes.
	if key == "" {
		if hasQuery(r, "versioning") && r.Method != http.MethodGet {
			handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
				"PutBucketVersioning is not implemented")
			return true
		}
		if hasQuery(r, "location") && r.Method != http.MethodGet {
			handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
				"Bucket location writes are not implemented")
			return true
		}
		if hasQuery(r, "tagging") || hasQuery(r, "attributes") {
			handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
				"Bucket-level tagging/attributes are not implemented")
			return true
		}
		return false
	}
	if hasQuery(r, "versioning") || hasQuery(r, "location") || hasQuery(r, "delete") {
		handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
			"Object-level versioning/location/delete subresources are not implemented")
		return true
	}
	if hasQuery(r, "uploads") && r.Method != http.MethodPost {
		handlers.WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
			"Only CreateMultipartUpload (POST ?uploads) is implemented for this subresource")
		return true
	}
	return false
}
