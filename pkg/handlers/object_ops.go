package handlers

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/hooks"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

// IsCopyRequest reports whether a PUT object request is a server-side copy
// (carries the x-amz-copy-source header) rather than a body upload.
func IsCopyRequest(r *http.Request) bool {
	return r.Header.Get("x-amz-copy-source") != ""
}

// CopySourceBucket decodes the source bucket using the same parser as Copy.
// Managed routing uses it to enforce that retained, undeclared bucket data
// cannot be read indirectly through server-side copy.
func CopySourceBucket(r *http.Request) (string, error) {
	bucket, _, err := parseCopySource(r.Header.Get("x-amz-copy-source"))
	return bucket, err
}

// Copy implements PUT Object - Copy (server-side copy). The source is given by
// the x-amz-copy-source header; metadata is copied from the source unless
// x-amz-metadata-directive is REPLACE.
func (h *ObjectHandler) Copy(w http.ResponseWriter, r *http.Request, bucket, key string) {
	unlock := lockTelemetryObject(h.telemetry, bucket, key)
	defer unlock()
	srcBucket, srcKey, err := parseCopySource(r.Header.Get("x-amz-copy-source"))
	if err != nil {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return
	}
	copyChecksum, err := parseCopyChecksumRequest(r)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}

	srcInfo, err := h.backend.HeadObject(srcBucket, srcKey)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}

	// Copying onto the exact same object is only valid when metadata is being
	// replaced; otherwise it is a no-op error per S3 semantics.
	replaceMeta := strings.EqualFold(r.Header.Get("x-amz-metadata-directive"), "REPLACE")
	if srcBucket == bucket && srcKey == key && !replaceMeta {
		WriteS3Error(w, "InvalidRequest", http.StatusBadRequest, r.URL.Path)
		return
	}

	id, ok := auth.IdentityFromContext(r.Context())
	if !ok || id == nil || auth.IsAnonymous(id) {
		WriteS3Error(w, auth.CodeAccessDenied, http.StatusForbidden, r.URL.Path)
		return
	}
	var reservation *quota.Reservation
	settled := false
	replacedBytes := int64(0)
	replaced := false
	var current *storage.ObjectInfo
	if existing, headErr := h.backend.HeadObject(bucket, key); headErr == nil {
		replacedBytes = existing.Size
		replaced = true
		current = &existing
	} else if !errors.Is(headErr, storage.ErrNoSuchKey) && !errors.Is(headErr, storage.ErrNoSuchBucket) {
		writeStorageError(w, headErr, r.URL.Path)
		return
	}
	// Copy is a PUT against the destination key; honor the same conditional
	// headers while holding the destination key lock.
	if outcome := evaluateConditions(r, current, http.MethodPut); outcome != conditionProceed {
		writeConditionOutcome(w, r, current, outcome)
		return
	}
	reserveBytes := srcInfo.Size - replacedBytes
	if reserveBytes < 0 {
		reserveBytes = 0
	}
	if h.quota != nil {
		reservation, err = h.quota.Reserve(id.CredentialID, reserveBytes)
	} else {
		err = quota.Check(id, srcInfo.Size)
	}
	if err != nil {
		if errors.Is(err, quota.ErrQuotaExceeded) {
			WriteS3Error(w, "QuotaExceeded", http.StatusForbidden, r.URL.Path)
		} else {
			WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
		}
		return
	}
	if reservation != nil {
		defer func() {
			if !settled {
				if releaseErr := h.quota.Release(reservation); releaseErr != nil {
					slog.Warn("release copy quota reservation", "credential_id", reservation.CredentialID, "bytes", reservation.Bytes, "error", releaseErr)
				}
			}
		}()
	}

	contentType := srcInfo.ContentType
	metadata := srcInfo.Metadata
	if replaceMeta {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			contentType = ct
		}
		metadata = extractUserMetadata(r.Header)
	}

	rc, source, err := h.backend.GetObject(srcBucket, srcKey, nil)
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	defer rc.Close()

	if copyChecksum.Algorithm == "" {
		// CopyObject produces a single-part object, so recompute the checksum
		// using the source algorithm even when the source was multipart.
		copyChecksum.Algorithm, _ = checksum.ParseAlgorithm(source.ChecksumAlgorithm)
	}
	putOptions := storage.PutObjectOptions{ContentType: contentType, Metadata: metadata}
	if copyChecksum.Algorithm != "" {
		putOptions.ChecksumAlgorithm = string(copyChecksum.Algorithm)
		putOptions.ChecksumValue = copyChecksum.Value
	}
	var info storage.ObjectInfo
	if backend, ok := h.backend.(interface {
		PutObjectWithOptions(string, string, io.Reader, storage.PutObjectOptions) (storage.ObjectInfo, error)
	}); ok {
		info, err = backend.PutObjectWithOptions(bucket, key, rc, putOptions)
	} else if copyChecksum.Algorithm != "" {
		WriteS3ErrorWithMessage(w, "NotImplemented", http.StatusNotImplemented, r.URL.Path,
			"CopyObject with a checksum algorithm is not supported by this backend")
		return
	} else {
		info, err = h.backend.PutObject(bucket, key, rc, contentType)
	}
	if err != nil {
		writeStorageError(w, err, r.URL.Path)
		return
	}
	// 目标对象已落盘:节点级计数按大小差与是否新建推进。
	recordTelemetry(h.telemetry, info.Size-replacedBytes, telemetryPutObjectDelta(replaced))
	if reservation != nil {
		if err := h.quota.Settle(reservation, info.Size, replacedBytes, quota.OpPut); err != nil {
			settled = true
			WriteS3Error(w, "InternalError", http.StatusInternalServerError, r.URL.Path)
			return
		}
		settled = true
	}
	if tagBackend, ok := h.backend.(interface {
		GetObjectTags(string, string) (map[string]string, error)
		PutObjectTags(string, string, map[string]string) error
	}); ok {
		tags, err := tagBackend.GetObjectTags(srcBucket, srcKey)
		if err != nil {
			writeStorageError(w, err, r.URL.Path)
			return
		}
		if err := tagBackend.PutObjectTags(bucket, key, tags); err != nil {
			writeStorageError(w, err, r.URL.Path)
			return
		}
	}

	if reservation == nil {
		h.commitUsage(r, info.Size, quota.OpPut)
	}
	h.emitObjectEvent(r, hooks.ObjectCreated, bucket, key, info)
	result := copyObjectResult{
		ETag:         quoteETag(info.ETag),
		LastModified: formatS3Time(info.LastModified),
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
}

// DeleteObjects implements POST /{bucket}?delete (multi-object delete).
func (h *ObjectHandler) DeleteObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	var req deleteRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		WriteS3Error(w, "InvalidArgument", http.StatusBadRequest, r.URL.Path)
		return
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		WriteS3Error(w, "MalformedXML", http.StatusBadRequest, r.URL.Path)
		return
	}
	if len(req.Objects) == 0 {
		WriteS3Error(w, "MalformedXML", http.StatusBadRequest, r.URL.Path)
		return
	}

	result := deleteResult{XMLNS: "http://s3.amazonaws.com/doc/2006-03-01/"}
	for _, obj := range req.Objects {
		if obj.Key == "" {
			result.Errors = append(result.Errors, deleteError{Key: obj.Key, Code: "InvalidArgument", Message: "missing key"})
			continue
		}
		// Capture size/existence before deletion so quota usage and node
		// telemetry can be decremented.
		if h.telemetry != nil {
			// Each key mutation holds both the rebuild gate and its key shard.
			unlock := lockTelemetryObject(h.telemetry, bucket, obj.Key)
			h.deleteOne(r, bucket, obj.Key, req.Quiet, &result)
			unlock()
			continue
		}
		h.deleteOne(r, bucket, obj.Key, req.Quiet, &result)
	}
	WriteXML(w, http.StatusOK, result)
}

// deleteOne 执行单个对象的 head -> 删除 -> 记账,结果写入 result。
func (h *ObjectHandler) deleteOne(r *http.Request, bucket, key string, quiet bool, result *deleteResult) {
	var deletedSize int64
	deleted := false
	if info, headErr := h.backend.HeadObject(bucket, key); headErr == nil {
		deletedSize = info.Size
		deleted = true
	} else if !errors.Is(headErr, storage.ErrNoSuchKey) {
		result.Errors = append(result.Errors, deleteError{Key: key, Code: deleteErrorCode(headErr), Message: "delete failed"})
		return
	}
	if err := h.backend.DeleteObject(bucket, key); err != nil {
		result.Errors = append(result.Errors, deleteError{Key: key, Code: deleteErrorCode(err), Message: "delete failed"})
		return
	}
	// 逐个对象推进节点级计数:只有真正删除已存在对象才扣减。
	recordTelemetry(h.telemetry, -deletedSize, telemetryDeleteObjectDelta(deleted))
	if deletedSize > 0 {
		h.commitUsage(r, -deletedSize, quota.OpDelete)
		h.emitObjectEvent(r, hooks.ObjectDeleted, bucket, key, storage.ObjectInfo{Key: key, Size: deletedSize})
	}
	if !quiet {
		result.Deleted = append(result.Deleted, deletedObject{Key: key})
	}
}

func parseCopySource(header string) (bucket, key string, err error) {
	if header == "" {
		return "", "", storage.ErrInvalidPath
	}
	// Strip optional leading slash and any ?versionId suffix.
	trimmed := strings.TrimPrefix(header, "/")
	if idx := strings.Index(trimmed, "?"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	decoded, decErr := url.QueryUnescape(trimmed)
	if decErr == nil {
		trimmed = decoded
	}
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", storage.ErrInvalidPath
	}
	return parts[0], parts[1], nil
}

func deleteErrorCode(err error) string {
	switch {
	case errors.Is(err, storage.ErrNoSuchBucket):
		return "NoSuchBucket"
	case errors.Is(err, storage.ErrInvalidPath):
		return "InvalidArgument"
	default:
		return "InternalError"
	}
}

type copyObjectResult struct {
	XMLName           xml.Name `xml:"CopyObjectResult"`
	ETag              string   `xml:"ETag"`
	LastModified      string   `xml:"LastModified"`
	ChecksumCRC32     string   `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string   `xml:"ChecksumCRC32C,omitempty"`
	ChecksumCRC64NVME string   `xml:"ChecksumCRC64NVME,omitempty"`
	ChecksumSHA1      string   `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string   `xml:"ChecksumSHA256,omitempty"`
	ChecksumType      string   `xml:"ChecksumType,omitempty"`
}

// parseCopyChecksumRequest parses CopyObject's checksum headers. CopyObject
// names the algorithm header x-amz-checksum-algorithm (not the SDK header used
// by PutObject), so both spellings are accepted here.
func parseCopyChecksumRequest(r *http.Request) (checksumRequest, error) {
	requested, err := parseChecksumRequest(r)
	if err != nil {
		return requested, err
	}
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-algorithm")); raw != "" {
		parsed, ok := checksum.ParseAlgorithm(raw)
		if !ok {
			return requested, newInvalidRequestError(fmt.Sprintf("Unsupported checksum algorithm %q", raw))
		}
		if requested.Algorithm != "" && requested.Algorithm != parsed {
			return requested, newInvalidRequestError("Conflicting checksum algorithm headers")
		}
		requested.Algorithm = parsed
	}
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-type")); raw != "" {
		if !strings.EqualFold(raw, checksum.TypeFullObject) {
			return requested, newInvalidRequestError("CopyObject only supports checksum type FULL_OBJECT")
		}
	}
	return requested, nil
}

type deleteRequest struct {
	XMLName xml.Name         `xml:"Delete"`
	Quiet   bool             `xml:"Quiet"`
	Objects []deleteReqEntry `xml:"Object"`
}

type deleteReqEntry struct {
	Key string `xml:"Key"`
}

type deleteResult struct {
	XMLName xml.Name        `xml:"DeleteResult"`
	XMLNS   string          `xml:"xmlns,attr"`
	Deleted []deletedObject `xml:"Deleted"`
	Errors  []deleteError   `xml:"Error"`
}

type deletedObject struct {
	Key string `xml:"Key"`
}

type deleteError struct {
	Key     string `xml:"Key"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}
