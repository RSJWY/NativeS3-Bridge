package handlers

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/awschunked"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/hooks"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

type UsageCommitter func(credID uint, deltaBytes int64, op quota.Op) error

type QuotaManager interface {
	Reserve(credID uint, bytes int64) (*quota.Reservation, error)
	Settle(reservation *quota.Reservation, actualBytes, replacedBytes int64, op quota.Op) error
	Release(reservation *quota.Reservation) error
	Record(credID uint, bytes int64, op quota.Op) error
}

type ObjectHandler struct {
	backend storage.Backend
	commit  UsageCommitter
	quota   QuotaManager
	hooks   EventEmitter
	// telemetry 维护节点级存储计数(可选依赖,仅 managed 节点注入)。
	telemetry TelemetryRecorder
}

func NewObjectHandlerWithQuotaManager(backend storage.Backend, manager QuotaManager, emitter EventEmitter) *ObjectHandler {
	return &ObjectHandler{backend: backend, quota: manager, hooks: emitter}
}

// SetTelemetryRecorder 注入节点级遥测计数器(仅 managed 节点;standalone 保持
// nil,所有记账调用是 nil 安全的)。必须在开始服务前调用。
func (h *ObjectHandler) SetTelemetryRecorder(recorder TelemetryRecorder) {
	h.telemetry = recorder
}

type EventEmitter interface {
	Emit(hooks.Event)
}

func NewObjectHandler(backend storage.Backend, commit UsageCommitter) *ObjectHandler {
	return NewObjectHandlerWithHooks(backend, commit, nil)
}

func NewObjectHandlerWithHooks(backend storage.Backend, commit UsageCommitter, emitter EventEmitter) *ObjectHandler {
	return &ObjectHandler{backend: backend, commit: commit, hooks: emitter}
}

func (h *ObjectHandler) Put(w http.ResponseWriter, r *http.Request, bucket, key string) {
	// The node-wide telemetry gate prevents a rebuild scan from overlapping
	// native writes; the key shard keeps same-key head/write/accounting atomic.
	unlock := lockTelemetryObject(h.telemetry, bucket, key)
	defer unlock()

	// The conditional check, quota accounting and the actual object write all
	// happen while holding the per-key lock, so a concurrent writer cannot
	// change the ETag between the check and the mutation.
	existing, exists, ok := h.lookupExisting(w, r, bucket, key)
	if !ok {
		return
	}
	var current *storage.ObjectInfo
	if exists {
		current = &existing
	}
	if outcome := evaluateConditions(r, current, http.MethodPut); outcome != conditionProceed {
		writeConditionOutcome(w, r, current, outcome)
		return
	}

	reservation, replacedBytes, replaced, ok := h.reserveDeclaredWrite(w, r, existing.Size, exists)
	if !ok {
		return
	}
	settled := false
	if reservation != nil {
		defer func() {
			if !settled {
				if err := h.quota.Release(reservation); err != nil {
					slog.Warn("release quota reservation", "credential_id", reservation.CredentialID, "bytes", reservation.Bytes, "error", err)
				}
			}
		}()
	}
	var info storage.ObjectInfo
	metadata := extractUserMetadata(r.Header)
	putOptions, err := parsePutObjectOptions(r, metadata)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	if backend, ok := h.backend.(interface {
		PutObjectWithOptions(string, string, io.Reader, storage.PutObjectOptions) (storage.ObjectInfo, error)
	}); ok {
		info, err = backend.PutObjectWithOptions(bucket, key, r.Body, putOptions)
	} else if backend, ok := h.backend.(interface {
		PutObjectWithMetadata(string, string, io.Reader, string, map[string]string) (storage.ObjectInfo, error)
	}); ok {
		info, err = backend.PutObjectWithMetadata(bucket, key, r.Body, r.Header.Get("Content-Type"), metadata)
	} else {
		info, err = h.backend.PutObject(bucket, key, r.Body, r.Header.Get("Content-Type"))
	}
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	// 原生存储已提交:节点级计数按实际写入推进(覆盖记大小差,零大小新对象
	// 仍 +1)。即使后续配额结算失败,对象已经存在,不能漏记。
	recordTelemetry(h.telemetry, info.Size-replacedBytes, telemetryPutObjectDelta(replaced))
	if reservation != nil {
		if err := h.quota.Settle(reservation, info.Size, replacedBytes, quota.OpPut); err != nil {
			settled = true
			writeStorageError(w, err, r.URL.Path)
			return
		}
		settled = true
	}
	SetStandardHeaders(w)
	w.Header().Set("ETag", quoteETag(info.ETag))
	writePutChecksumHeaders(w, info)
	w.WriteHeader(http.StatusOK)
	if reservation == nil {
		h.commitUsage(r, info.Size, quota.OpPut)
	}
	h.emitObjectEvent(r, hooks.ObjectCreated, bucket, key, info)
}

// lookupExisting reads the current object under the per-key lock. A missing
// key (or bucket, which standalone mode auto-creates) is reported as
// exists=false with ok=true. ok=false means an error response was written.
func (h *ObjectHandler) lookupExisting(w http.ResponseWriter, r *http.Request, bucket, key string) (storage.ObjectInfo, bool, bool) {
	existing, err := h.backend.HeadObject(bucket, key)
	if err == nil {
		return existing, true, true
	}
	if errors.Is(err, storage.ErrNoSuchKey) || errors.Is(err, storage.ErrNoSuchBucket) {
		return storage.ObjectInfo{}, false, true
	}
	writeStorageError(w, err, r.URL.Path)
	return storage.ObjectInfo{}, false, false
}

// reserveDeclaredWrite reserves quota for the incoming object using the
// already-observed current object size. Caller holds the per-key lock.
func (h *ObjectHandler) reserveDeclaredWrite(w http.ResponseWriter, r *http.Request, replacedBytes int64, replaced bool) (*quota.Reservation, int64, bool, bool) {
	if h.quota == nil {
		return nil, replacedBytes, replaced, true
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil || auth.IsAnonymous(id) {
		WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
		return nil, 0, false, false
	}
	declared, ok := quota.DeclaredSizeFromContext(r.Context())
	if !ok || declared < 0 {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return nil, 0, false, false
	}
	reserveBytes := declared - replacedBytes
	if reserveBytes < 0 {
		reserveBytes = 0
	}
	reservation, err := h.quota.Reserve(id.CredentialID, reserveBytes)
	if err != nil {
		if errors.Is(err, quota.ErrQuotaExceeded) {
			WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, r.URL.Path)
		} else {
			WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
		}
		return nil, 0, false, false
	}
	return reservation, replacedBytes, replaced, true
}

func (h *ObjectHandler) Get(w http.ResponseWriter, r *http.Request, bucket, key string) {
	rng, hasRange, err := parseRangeHeader(r.Header.Get("Range"))
	if err != nil {
		WriteS3Error(w, "InvalidRange", http.StatusRequestedRangeNotSatisfiable, r.URL.Path)
		return
	}
	// Open the object and evaluate conditional headers while holding the
	// per-key lock, then release the lock before streaming the body so a slow
	// download cannot block other mutations of the same key.
	unlock := lockObjectKey(bucket, key)
	rc, info, err := h.backend.GetObject(bucket, key, rng)
	rangeUnsatisfiable := errors.Is(err, storage.ErrInvalidRange) && rng != nil
	if rangeUnsatisfiable {
		// An unsatisfiable range matters only after preconditions pass.
		rc, info, err = h.backend.GetObject(bucket, key, nil)
	}
	if err != nil {
		// If-Match (including "*") on a missing object is a failed
		// precondition, not a plain 404.
		if errors.Is(err, storage.ErrNoSuchKey) {
			if outcome := evaluateConditions(r, nil, r.Method); outcome == conditionPreconditionFailed {
				unlock()
				writeConditionOutcome(w, r, nil, outcome)
				return
			}
		}
		unlock()
		writeStorageError(w, err, r.URL.Path)
		return
	}
	if outcome := evaluateConditions(r, &info, r.Method); outcome != conditionProceed {
		_ = rc.Close()
		unlock()
		writeConditionOutcome(w, r, &info, outcome)
		return
	}
	if rangeUnsatisfiable {
		_ = rc.Close()
		unlock()
		writeStorageError(w, storage.ErrInvalidRange, r.URL.Path)
		return
	}

	SetStandardHeaders(w)
	writeObjectHeaders(w, info)
	status := http.StatusOK
	length := info.Size
	if hasRange && rng != nil {
		normalized, err := storage.NormalizeRange(info.Size, *rng)
		if err != nil {
			_ = rc.Close()
			unlock()
			WriteS3Error(w, "InvalidRange", http.StatusRequestedRangeNotSatisfiable, r.URL.Path)
			return
		}
		length = normalized.End - normalized.Start + 1
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", normalized.Start, normalized.End, info.Size))
		status = http.StatusPartialContent
	}
	// A 206 body is only part of the object; never advertise the full-object
	// checksum on a range response.
	writeObjectChecksumHeaders(w, r, info, status == http.StatusOK)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	unlock()
	w.WriteHeader(status)
	defer rc.Close()
	written, copyErr := io.Copy(w, rc)
	if copyErr != nil {
		slog.Warn("stream object", "bucket", bucket, "key", key, "error", copyErr)
		return
	}
	h.commitUsage(r, written, quota.OpGet)
}

func (h *ObjectHandler) Head(w http.ResponseWriter, r *http.Request, bucket, key string) {
	unlock := lockObjectKey(bucket, key)
	info, err := h.backend.HeadObject(bucket, key)
	if err != nil {
		if errors.Is(err, storage.ErrNoSuchKey) {
			if outcome := evaluateConditions(r, nil, r.Method); outcome == conditionPreconditionFailed {
				unlock()
				writeConditionOutcome(w, r, nil, outcome)
				return
			}
		}
		unlock()
		writeStorageError(w, err, r.URL.Path)
		return
	}
	if outcome := evaluateConditions(r, &info, r.Method); outcome != conditionProceed {
		unlock()
		writeConditionOutcome(w, r, &info, outcome)
		return
	}
	SetStandardHeaders(w)
	writeObjectHeaders(w, info)
	writeObjectChecksumHeaders(w, r, info, true)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	unlock()
	w.WriteHeader(http.StatusOK)
}

func (h *ObjectHandler) Delete(w http.ResponseWriter, r *http.Request, bucket, key string) {
	unlock := lockTelemetryObject(h.telemetry, bucket, key)
	defer unlock()
	deletedSize := int64(0)
	deleted := false
	info, headErr := h.backend.HeadObject(bucket, key)
	if headErr != nil && !errors.Is(headErr, storage.ErrNoSuchKey) {
		writeStorageError(w, headErr, r.URL.Path)
		return
	}
	var current *storage.ObjectInfo
	if headErr == nil {
		current = &info
		deletedSize = info.Size
		deleted = true
	}
	// The condition check and the delete happen under the same key lock.
	if outcome := evaluateConditions(r, current, http.MethodDelete); outcome != conditionProceed {
		writeConditionOutcome(w, r, current, outcome)
		return
	}
	if err := h.backend.DeleteObject(bucket, key); err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	SetStandardHeaders(w)
	w.WriteHeader(http.StatusNoContent)
	// 节点级计数:删除成功才扣减;对象不存在时存储层视为成功,但计数不动。
	recordTelemetry(h.telemetry, -deletedSize, telemetryDeleteObjectDelta(deleted))
	h.commitUsage(r, -deletedSize, quota.OpDelete)
	if deleted {
		h.emitObjectEvent(r, hooks.ObjectDeleted, bucket, key, storage.ObjectInfo{Key: key, Size: deletedSize, ETag: info.ETag, Metadata: info.Metadata})
	}
}

func (h *ObjectHandler) PutTagging(w http.ResponseWriter, r *http.Request, bucket, key string) {
	var req taggingRequest
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return
	}
	tags := make(map[string]string, len(req.TagSet.Tags))
	for _, tag := range req.TagSet.Tags {
		if tag.Key == "" {
			WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
			return
		}
		tags[tag.Key] = tag.Value
	}
	backend, ok := h.backend.(interface {
		PutObjectTags(string, string, map[string]string) error
	})
	if !ok {
		WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
		return
	}
	if err := backend.PutObjectTags(bucket, key, tags); err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	SetStandardHeaders(w)
	w.WriteHeader(http.StatusOK)
}

func (h *ObjectHandler) GetTagging(w http.ResponseWriter, r *http.Request, bucket, key string) {
	backend, ok := h.backend.(interface {
		GetObjectTags(string, string) (map[string]string, error)
	})
	if !ok {
		WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
		return
	}
	tags, err := backend.GetObjectTags(bucket, key)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	resp := taggingRequest{TagSet: tagSet{Tags: make([]tagEntry, 0, len(tags))}}
	for key, value := range tags {
		resp.TagSet.Tags = append(resp.TagSet.Tags, tagEntry{Key: key, Value: value})
	}
	WriteXML(w, http.StatusOK, resp)
}

func (h *ObjectHandler) DeleteTagging(w http.ResponseWriter, r *http.Request, bucket, key string) {
	backend, ok := h.backend.(interface {
		DeleteObjectTags(string, string) error
	})
	if !ok {
		WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
		return
	}
	if err := backend.DeleteObjectTags(bucket, key); err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	SetStandardHeaders(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *ObjectHandler) ListObjectsV2(w http.ResponseWriter, r *http.Request, bucket string) {
	query := r.URL.Query()
	maxKeys := 1000
	if raw := query.Get("max-keys"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
			return
		}
		maxKeys = parsed
	}

	result, err := h.backend.ListObjects(bucket, query.Get("prefix"), query.Get("delimiter"), query.Get("continuation-token"), maxKeys)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	contents := make([]listObjectContent, 0, len(result.Objects))
	for _, obj := range result.Objects {
		contents = append(contents, listObjectContent{
			Key:          obj.Key,
			LastModified: formatS3Time(obj.LastModified),
			ETag:         quoteETag(obj.ETag),
			Size:         obj.Size,
			StorageClass: "STANDARD",
		})
	}
	prefixes := make([]commonPrefix, 0, len(result.CommonPrefixes))
	for _, prefix := range result.CommonPrefixes {
		prefixes = append(prefixes, commonPrefix{Prefix: prefix})
	}
	WriteXML(w, http.StatusOK, listBucketResult{
		XMLNS:                 "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:                  bucket,
		Prefix:                query.Get("prefix"),
		Delimiter:             query.Get("delimiter"),
		MaxKeys:               maxKeys,
		KeyCount:              len(contents) + len(prefixes),
		IsTruncated:           result.IsTruncated,
		NextContinuationToken: result.NextToken,
		Contents:              contents,
		CommonPrefixes:        prefixes,
	})
}

type listBucketResult struct {
	XMLName               struct{}            `xml:"ListBucketResult"`
	XMLNS                 string              `xml:"xmlns,attr"`
	Name                  string              `xml:"Name"`
	Prefix                string              `xml:"Prefix"`
	Delimiter             string              `xml:"Delimiter,omitempty"`
	MaxKeys               int                 `xml:"MaxKeys"`
	KeyCount              int                 `xml:"KeyCount"`
	IsTruncated           bool                `xml:"IsTruncated"`
	NextContinuationToken string              `xml:"NextContinuationToken,omitempty"`
	Contents              []listObjectContent `xml:"Contents"`
	CommonPrefixes        []commonPrefix      `xml:"CommonPrefixes"`
}

type listObjectContent struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type taggingRequest struct {
	XMLName xml.Name `xml:"Tagging"`
	TagSet  tagSet   `xml:"TagSet"`
}

type tagSet struct {
	Tags []tagEntry `xml:"Tag"`
}

type tagEntry struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

func writeObjectHeaders(w http.ResponseWriter, info storage.ObjectInfo) {
	w.Header().Set("ETag", quoteETag(info.ETag))
	w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("Accept-Ranges", "bytes")
	for key, value := range info.Metadata {
		if key == "" {
			continue
		}
		w.Header().Set("x-amz-meta-"+key, value)
	}
}

func extractUserMetadata(header http.Header) map[string]string {
	metadata := map[string]string{}
	for key, values := range header {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "x-amz-meta-") || len(values) == 0 {
			continue
		}
		metadata[strings.TrimPrefix(lower, "x-amz-meta-")] = values[0]
	}
	return metadata
}

func parsePutObjectOptions(r *http.Request, metadata map[string]string) (storage.PutObjectOptions, error) {
	opts := storage.PutObjectOptions{
		ContentType: r.Header.Get("Content-Type"),
		Metadata:    metadata,
	}
	if raw := r.Header.Get("Content-MD5"); raw != "" {
		decoded, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(raw))
		if err != nil || len(decoded) != md5DigestSize {
			return storage.PutObjectOptions{}, storage.ErrInvalidDigest
		}
		opts.ContentMD5 = decoded
	}
	if raw := r.Header.Get("x-amz-content-sha256"); raw != "" && isConcretePayloadSHA256(raw) {
		opts.ContentSHA256 = strings.ToLower(raw)
	} else if raw != "" && !isIgnoredPayloadSHA256(raw) {
		return storage.PutObjectOptions{}, storage.ErrInvalidDigest
	}
	requestedChecksum, err := parseChecksumRequest(r)
	if err != nil {
		return storage.PutObjectOptions{}, err
	}
	if requestedChecksum.Algorithm != "" {
		opts.ChecksumAlgorithm = string(requestedChecksum.Algorithm)
		opts.ChecksumValue = requestedChecksum.Value
	}
	return opts, nil
}

// writePutChecksumHeaders returns the checksum the server actually computed
// and persisted for a successful PutObject/UploadPart.
func writePutChecksumHeaders(w http.ResponseWriter, info storage.ObjectInfo) {
	if info.ChecksumAlgorithm == "" || info.ChecksumValue == "" {
		return
	}
	algorithm, ok := checksum.ParseAlgorithm(info.ChecksumAlgorithm)
	if !ok {
		return
	}
	w.Header().Set(algorithm.HeaderName(), info.ChecksumValue)
	if info.ChecksumType == checksum.TypeFullObject {
		w.Header().Set("x-amz-checksum-type", info.ChecksumType)
	}
}

func isConcretePayloadSHA256(value string) bool {
	if len(value) != sha256HexSize {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func isIgnoredPayloadSHA256(value string) bool {
	switch value {
	case "UNSIGNED-PAYLOAD", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER":
		return true
	default:
		return false
	}
}

func parseRangeHeader(header string) (*storage.Range, bool, error) {
	if header == "" {
		return nil, false, nil
	}
	if !strings.HasPrefix(header, "bytes=") {
		return nil, true, storage.ErrInvalidRange
	}
	parts := strings.Split(strings.TrimPrefix(header, "bytes="), "-")
	if len(parts) != 2 || parts[0] == "" {
		return nil, true, storage.ErrInvalidRange
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return nil, true, err
	}
	end := int64(-1)
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil, true, err
		}
	}
	return &storage.Range{Start: start, End: end}, true, nil
}

// WriteStorageError maps storage/decoding errors to standard S3 XML errors.
// It is exported so the server middleware (quota spooling) can reuse the same
// mapping as object handlers.
func WriteStorageError(w http.ResponseWriter, err error, resource string) {
	writeStorageError(w, err, resource)
}

func writeStorageError(w http.ResponseWriter, err error, resource string) {
	var headerErr *s3HeaderError
	if errors.As(err, &headerErr) {
		WriteS3ErrorWithMessage(w, headerErr.code, headerErr.status, resource, headerErr.message)
		return
	}
	switch {
	case errors.Is(err, checksum.ErrUnsupportedAlgorithm):
		WriteS3Error(w, "InvalidRequest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidRequest):
		WriteS3Error(w, "InvalidRequest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidBucketName):
		WriteS3Error(w, "InvalidBucketName", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidPath):
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrNoSuchBucket):
		WriteS3Error(w, "NoSuchBucket", http.StatusNotFound, resource)
	case errors.Is(err, storage.ErrNoSuchKey):
		WriteS3Error(w, "NoSuchKey", http.StatusNotFound, resource)
	case errors.Is(err, storage.ErrInvalidRange):
		WriteS3Error(w, "InvalidRange", http.StatusRequestedRangeNotSatisfiable, resource)
	case errors.Is(err, storage.ErrBadDigest):
		WriteS3Error(w, "BadDigest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidDigest):
		WriteS3Error(w, "InvalidDigest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrBucketNotEmpty):
		WriteS3Error(w, "BucketNotEmpty", http.StatusConflict, resource)
	case errors.Is(err, storage.ErrObjectConflict):
		WriteS3Error(w, "Conflict", http.StatusConflict, resource)
	case errors.Is(err, storage.ErrInvalidObjectBody):
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, resource)
	case errors.Is(err, awschunked.ErrMalformedChunk), errors.Is(err, awschunked.ErrSizeMismatch):
		WriteS3Error(w, "IncompleteBody", http.StatusBadRequest, resource)
	case errors.Is(err, awschunked.ErrChecksumMismatch):
		WriteS3Error(w, "BadDigest", http.StatusBadRequest, resource)
	case errors.Is(err, awschunked.ErrInvalidChecksum):
		WriteS3Error(w, "InvalidDigest", http.StatusBadRequest, resource)
	case errors.Is(err, awschunked.ErrUnsupportedChecksum):
		WriteS3ErrorWithMessage(w, "InvalidRequest", http.StatusBadRequest, resource,
			"Unsupported checksum algorithm in aws-chunked trailer")
	case errors.Is(err, awschunked.ErrMissingChecksum):
		WriteS3ErrorWithMessage(w, "InvalidRequest", http.StatusBadRequest, resource,
			"A checksum declared in x-amz-trailer was missing from the aws-chunked trailer")
	case errors.Is(err, awschunked.ErrSignatureMismatch):
		WriteS3Error(w, auth.CodeSignatureDoesNotMatch, http.StatusForbidden, resource)
	case errors.Is(err, quota.ErrQuotaExceeded):
		WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, resource)
	default:
		WriteS3Error(w, "InternalError", http.StatusInternalServerError, resource)
	}
}

const (
	md5DigestSize = 16
	sha256HexSize = 64
)

func (h *ObjectHandler) commitUsage(r *http.Request, deltaBytes int64, op quota.Op) {
	if h.commit == nil && h.quota == nil {
		return
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil {
		return
	}
	if auth.IsAnonymous(id) {
		return
	}
	var err error
	if h.quota != nil {
		err = h.quota.Record(id.CredentialID, deltaBytes, op)
	} else {
		err = h.commit(id.CredentialID, deltaBytes, op)
	}
	if err != nil {
		slog.Warn("commit usage", "credential_id", id.CredentialID, "op", op, "delta_bytes", deltaBytes, "error", err)
	}
}

func (h *ObjectHandler) emitObjectEvent(r *http.Request, eventType hooks.EventType, bucket, key string, info storage.ObjectInfo) {
	if h.hooks == nil {
		return
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil {
		return
	}
	h.hooks.Emit(hooks.Event{
		Type:         eventType,
		Bucket:       bucket,
		Key:          key,
		Size:         info.Size,
		ETag:         info.ETag,
		Metadata:     info.Metadata,
		CredentialID: id.CredentialID,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	})
}

func quoteETag(etag string) string {
	if strings.HasPrefix(etag, "\"") && strings.HasSuffix(etag, "\"") {
		return etag
	}
	return "\"" + etag + "\""
}

func formatS3Time(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
