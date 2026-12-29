package handlers

import (
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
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

type MultipartHandler struct {
	store  *storage.MultipartStore
	commit UsageCommitter
	quota  QuotaManager
	hooks  EventEmitter
	// telemetry 维护节点级存储计数(可选依赖,仅 managed 节点注入)。
	telemetry TelemetryRecorder
}

func NewMultipartHandler(store *storage.MultipartStore, commit UsageCommitter) *MultipartHandler {
	return NewMultipartHandlerWithHooks(store, commit, nil)
}

func NewMultipartHandlerWithHooks(store *storage.MultipartStore, commit UsageCommitter, emitter EventEmitter) *MultipartHandler {
	return &MultipartHandler{store: store, commit: commit, hooks: emitter}
}

func NewMultipartHandlerWithQuotaManager(store *storage.MultipartStore, manager QuotaManager, emitter EventEmitter) *MultipartHandler {
	return &MultipartHandler{store: store, quota: manager, hooks: emitter}
}

// SetTelemetryRecorder 注入节点级遥测计数器(仅 managed 节点;standalone 保持
// nil,所有记账调用是 nil 安全的)。必须在开始服务前调用。
func (h *MultipartHandler) SetTelemetryRecorder(recorder TelemetryRecorder) {
	h.telemetry = recorder
}

func (h *MultipartHandler) Create(w http.ResponseWriter, r *http.Request, bucket, key string) {
	algorithm, checksumType, err := parseMultipartChecksumRequest(r)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	uploadID, err := h.store.CreateWithChecksum(bucket, key, r.Header.Get("Content-Type"), extractUserMetadata(r.Header), parseTaggingHeader(r.Header.Get("x-amz-tagging")), string(algorithm), checksumType)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	WriteXML(w, http.StatusOK, initiateMultipartUploadResult{
		XMLNS:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:   bucket,
		Key:      key,
		UploadID: uploadID,
	})
}

func (h *MultipartHandler) UploadPart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if IsCopyRequest(r) {
		WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
			"UploadPartCopy is not implemented")
		return
	}
	partNumber, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return
	}
	uploadID := r.URL.Query().Get("uploadId")
	if err := h.store.ValidateTarget(uploadID, bucket, key); err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	requestedChecksum, err := parseChecksumRequest(r)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	part, err := h.store.StorePart(uploadID, partNumber, r.Body, string(requestedChecksum.Algorithm), requestedChecksum.Value)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	SetStandardHeaders(w)
	w.Header().Set("ETag", quoteETag(part.ETag))
	if part.ChecksumValue != "" {
		w.Header().Set(checksum.Algorithm(part.ChecksumAlgorithm).HeaderName(), part.ChecksumValue)
	}
	w.WriteHeader(http.StatusOK)
}

func (h *MultipartHandler) Complete(w http.ResponseWriter, r *http.Request, bucket, key string) {
	unlock := lockTelemetryObject(h.telemetry, bucket, key)
	defer unlock()
	expected, err := parseChecksumValueHeader(r.Header, true)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	checksumType := strings.ToUpper(strings.TrimSpace(r.Header.Get("x-amz-checksum-type")))
	if checksumType != "" && !checksum.ValidType(checksumType) {
		writeMultipartStorageError(w, storage.ErrInvalidRequest, r.URL.Path)
		return
	}
	var req completeMultipartUploadRequest
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return
	}
	parts := make([]storage.CompletedPart, 0, len(req.Parts))
	for _, part := range req.Parts {
		completed := storage.CompletedPart{PartNumber: part.PartNumber, ETag: part.ETag}
		for algorithm, value := range part.checksums() {
			algo, ok := checksum.ParseAlgorithm(algorithm)
			if !ok {
				writeMultipartStorageError(w, checksum.ErrUnsupportedAlgorithm, r.URL.Path)
				return
			}
			if _, err := algo.Decode(value); err != nil {
				writeMultipartStorageError(w, storage.ErrInvalidDigest, r.URL.Path)
				return
			}
			if completed.Checksums == nil {
				completed.Checksums = map[string]string{}
			}
			completed.Checksums[string(algo)] = value
		}
		parts = append(parts, completed)
	}
	uploadID := r.URL.Query().Get("uploadId")
	if err := h.store.ValidateTarget(uploadID, bucket, key); err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	total, err := h.store.CompleteSize(uploadID, parts)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil {
		WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
		return
	}
	var reservation *quota.Reservation
	settled := false
	replacedBytes, replaced, err := h.store.ExistingObject(uploadID)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	reserveBytes := total - replacedBytes
	if reserveBytes < 0 {
		reserveBytes = 0
	}
	if h.quota != nil {
		reservation, err = h.quota.Reserve(id.CredentialID, reserveBytes)
	} else {
		err = quota.Check(id, total)
	}
	if err != nil {
		if errors.Is(err, quota.ErrQuotaExceeded) {
			if abortErr := h.store.Abort(uploadID); abortErr != nil {
				slog.Warn("abort quota-exceeded multipart", "upload_id", uploadID, "error", abortErr)
			}
			WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, r.URL.Path)
			return
		}
		WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
		return
	}
	if reservation != nil {
		defer func() {
			if !settled {
				if releaseErr := h.quota.Release(reservation); releaseErr != nil {
					slog.Warn("release multipart quota reservation", "credential_id", reservation.CredentialID, "bytes", reservation.Bytes, "error", releaseErr)
				}
			}
		}()
	}
	info, err := h.store.CompleteWithChecksum(uploadID, parts, storage.MultipartChecksum{
		Algorithm: expected.Algorithm,
		Value:     expected.Value,
		Type:      checksumType,
	})
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	// 对象已合并落盘:节点级计数按大小差与是否覆盖推进。
	recordTelemetry(h.telemetry, info.Size-replacedBytes, telemetryPutObjectDelta(replaced))
	if reservation != nil {
		if err := h.quota.Settle(reservation, info.Size, replacedBytes, quota.OpPut); err != nil {
			settled = true
			WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
			return
		}
		settled = true
	}
	result := completeMultipartUploadResult{
		XMLNS:        "http://s3.amazonaws.com/doc/2006-03-01/",
		Location:     r.URL.Path,
		Bucket:       bucket,
		Key:          key,
		ETag:         quoteETag(info.ETag),
		ChecksumType: info.ChecksumType,
	}
	switch checksum.Algorithm(info.ChecksumAlgorithm) {
	case checksum.CRC32:
		result.ChecksumCRC32 = info.ChecksumValue
	case checksum.CRC32C:
		result.ChecksumCRC32C = info.ChecksumValue
	case checksum.CRC64NVME:
		result.ChecksumCRC64NVME = info.ChecksumValue
	case checksum.SHA1:
		result.ChecksumSHA1 = info.ChecksumValue
	case checksum.SHA256:
		result.ChecksumSHA256 = info.ChecksumValue
	}
	WriteXML(w, http.StatusOK, result)
	if reservation == nil {
		h.commitUsage(r, info.Size, quota.OpPut)
	}
	h.emitObjectCreated(r, bucket, key, info)
}

func (h *MultipartHandler) Abort(w http.ResponseWriter, r *http.Request, bucket, key string) {
	uploadID := r.URL.Query().Get("uploadId")
	if err := h.store.ValidateTarget(uploadID, bucket, key); err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	if err := h.store.Abort(uploadID); err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	SetStandardHeaders(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *MultipartHandler) ListParts(w http.ResponseWriter, r *http.Request, bucket, key string) {
	uploadID := r.URL.Query().Get("uploadId")
	if err := h.store.ValidateTarget(uploadID, bucket, key); err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	parts, err := h.store.ListParts(uploadID)
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	respParts := make([]listPartItem, 0, len(parts))
	for _, part := range parts {
		item := listPartItem{
			PartNumber:   part.PartNumber,
			LastModified: formatS3Time(part.LastModified),
			ETag:         quoteETag(part.ETag),
			Size:         part.Size,
		}
		switch checksum.Algorithm(part.ChecksumAlgorithm) {
		case checksum.CRC32:
			item.ChecksumCRC32 = part.ChecksumValue
		case checksum.CRC32C:
			item.ChecksumCRC32C = part.ChecksumValue
		case checksum.CRC64NVME:
			item.ChecksumCRC64NVME = part.ChecksumValue
		case checksum.SHA1:
			item.ChecksumSHA1 = part.ChecksumValue
		case checksum.SHA256:
			item.ChecksumSHA256 = part.ChecksumValue
		}
		respParts = append(respParts, item)
	}
	WriteXML(w, http.StatusOK, listPartsResult{
		XMLNS:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:   bucket,
		Key:      key,
		UploadID: uploadID,
		Parts:    respParts,
	})
}

func (h *MultipartHandler) ListUploads(w http.ResponseWriter, r *http.Request, bucket string) {
	uploads, err := h.store.ListMultipartUploads(bucket, r.URL.Query().Get("prefix"))
	if err != nil {
		writeMultipartStorageError(w, err, r.URL.Path)
		return
	}
	items := make([]multipartUploadItem, 0, len(uploads))
	for _, upload := range uploads {
		items = append(items, multipartUploadItem{Key: upload.Key, UploadID: upload.UploadID, Initiated: formatS3Time(upload.CreatedAt)})
	}
	WriteXML(w, http.StatusOK, listMultipartUploadsResult{
		XMLNS:   "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:  bucket,
		Uploads: items,
	})
}

func (h *MultipartHandler) commitUsage(r *http.Request, deltaBytes int64, op quota.Op) {
	if h.commit == nil && h.quota == nil {
		return
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil {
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

func (h *MultipartHandler) emitObjectCreated(r *http.Request, bucket, key string, info storage.ObjectInfo) {
	if h.hooks == nil {
		return
	}
	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil {
		return
	}
	h.hooks.Emit(hooks.Event{
		Type:         hooks.ObjectCreated,
		Bucket:       bucket,
		Key:          key,
		Size:         info.Size,
		ETag:         info.ETag,
		Metadata:     info.Metadata,
		CredentialID: id.CredentialID,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
	})
}

func writeMultipartStorageError(w http.ResponseWriter, err error, resource string) {
	var headerErr *s3HeaderError
	if errors.As(err, &headerErr) {
		WriteS3ErrorWithMessage(w, headerErr.code, headerErr.status, resource, headerErr.message)
		return
	}
	switch {
	case errors.Is(err, checksum.ErrUnsupportedAlgorithm):
		WriteS3Error(w, "InvalidRequest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrChecksumAlgorithmMismatch), errors.Is(err, storage.ErrInvalidRequest):
		WriteS3Error(w, "InvalidRequest", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrNoSuchUpload):
		WriteS3Error(w, "NoSuchUpload", http.StatusNotFound, resource)
	case errors.Is(err, storage.ErrInvalidPartNumber):
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidPartOrder):
		WriteS3Error(w, "InvalidPartOrder", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrInvalidPart):
		WriteS3Error(w, "InvalidPart", http.StatusBadRequest, resource)
	case errors.Is(err, storage.ErrMultipartStorageLimit):
		WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, resource)
	case errors.Is(err, awschunked.ErrMalformedChunk), errors.Is(err, awschunked.ErrSizeMismatch):
		WriteS3Error(w, "IncompleteBody", http.StatusBadRequest, resource)
	case errors.Is(err, awschunked.ErrChecksumMismatch):
		WriteS3Error(w, "BadDigest", http.StatusBadRequest, resource)
	default:
		writeStorageError(w, err, resource)
	}
}

func parseTaggingHeader(raw string) map[string]string {
	tags := map[string]string{}
	if raw == "" {
		return tags
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return tags
	}
	for key, value := range values {
		if key == "" || len(value) == 0 {
			continue
		}
		tags[key] = value[0]
	}
	return tags
}

type initiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	XMLNS    string   `xml:"xmlns,attr"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

type completeMultipartUploadRequest struct {
	XMLName xml.Name               `xml:"CompleteMultipartUpload"`
	Parts   []completedPartRequest `xml:"Part"`
}

type completedPartRequest struct {
	PartNumber        int    `xml:"PartNumber"`
	ETag              string `xml:"ETag"`
	ChecksumCRC32     string `xml:"ChecksumCRC32"`
	ChecksumCRC32C    string `xml:"ChecksumCRC32C"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME"`
	ChecksumSHA1      string `xml:"ChecksumSHA1"`
	ChecksumSHA256    string `xml:"ChecksumSHA256"`
}

// checksums returns the non-empty checksum elements declared for this part.
func (p completedPartRequest) checksums() map[string]string {
	out := map[string]string{}
	if p.ChecksumCRC32 != "" {
		out[string(checksum.CRC32)] = p.ChecksumCRC32
	}
	if p.ChecksumCRC32C != "" {
		out[string(checksum.CRC32C)] = p.ChecksumCRC32C
	}
	if p.ChecksumCRC64NVME != "" {
		out[string(checksum.CRC64NVME)] = p.ChecksumCRC64NVME
	}
	if p.ChecksumSHA1 != "" {
		out[string(checksum.SHA1)] = p.ChecksumSHA1
	}
	if p.ChecksumSHA256 != "" {
		out[string(checksum.SHA256)] = p.ChecksumSHA256
	}
	return out
}

type completeMultipartUploadResult struct {
	XMLName           xml.Name `xml:"CompleteMultipartUploadResult"`
	XMLNS             string   `xml:"xmlns,attr"`
	Location          string   `xml:"Location"`
	Bucket            string   `xml:"Bucket"`
	Key               string   `xml:"Key"`
	ETag              string   `xml:"ETag"`
	ChecksumCRC32     string   `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string   `xml:"ChecksumCRC32C,omitempty"`
	ChecksumCRC64NVME string   `xml:"ChecksumCRC64NVME,omitempty"`
	ChecksumSHA1      string   `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string   `xml:"ChecksumSHA256,omitempty"`
	ChecksumType      string   `xml:"ChecksumType,omitempty"`
}

type listPartsResult struct {
	XMLName  xml.Name       `xml:"ListPartsResult"`
	XMLNS    string         `xml:"xmlns,attr"`
	Bucket   string         `xml:"Bucket"`
	Key      string         `xml:"Key"`
	UploadID string         `xml:"UploadId"`
	Parts    []listPartItem `xml:"Part"`
}

type listPartItem struct {
	PartNumber        int    `xml:"PartNumber"`
	LastModified      string `xml:"LastModified"`
	ETag              string `xml:"ETag"`
	Size              int64  `xml:"Size"`
	ChecksumCRC32     string `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string `xml:"ChecksumCRC32C,omitempty"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME,omitempty"`
	ChecksumSHA1      string `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string `xml:"ChecksumSHA256,omitempty"`
}

type listMultipartUploadsResult struct {
	XMLName xml.Name              `xml:"ListMultipartUploadsResult"`
	XMLNS   string                `xml:"xmlns,attr"`
	Bucket  string                `xml:"Bucket"`
	Uploads []multipartUploadItem `xml:"Upload"`
}

type multipartUploadItem struct {
	Key       string `xml:"Key"`
	UploadID  string `xml:"UploadId"`
	Initiated string `xml:"Initiated"`
}

func queryHas(r *http.Request, key string) bool {
	_, ok := r.URL.Query()[key]
	return ok
}

func hasUploadID(r *http.Request) bool {
	return strings.TrimSpace(r.URL.Query().Get("uploadId")) != ""
}
