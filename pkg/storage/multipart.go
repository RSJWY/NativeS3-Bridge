package storage

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/google/uuid"
)

var (
	ErrNoSuchUpload              = errors.New("no such multipart upload")
	ErrInvalidPartNumber         = errors.New("invalid part number")
	ErrInvalidPart               = errors.New("invalid part")
	ErrInvalidPartOrder          = errors.New("invalid part order")
	ErrMultipartStorageLimit     = errors.New("multipart pending storage limit exceeded")
	ErrChecksumAlgorithmMismatch = errors.New("checksum algorithm does not match multipart upload")
	ErrInvalidRequest            = errors.New("invalid request")
)

type CompletedPart struct {
	PartNumber int
	ETag       string
	// Checksums holds checksum values declared by the client in the
	// CompleteMultipartUpload XML, keyed by canonical algorithm name.
	Checksums map[string]string
}

// MultipartChecksum carries the checksum expectations supplied at completion.
type MultipartChecksum struct {
	Algorithm checksum.Algorithm
	Value     string
	Type      string
}

type PartInfo struct {
	PartNumber        int
	ETag              string
	Size              int64
	LastModified      time.Time
	ChecksumAlgorithm string
	ChecksumValue     string
}

type MultipartUploadInfo struct {
	UploadID  string
	Bucket    string
	Key       string
	CreatedAt time.Time
}

type MultipartStore struct {
	root            string
	tmpRoot         string
	metadataSuffix  string
	maxPendingBytes int64
	mu              sync.Mutex
}

func (s *MultipartStore) SetMaxPendingBytes(limit int64) {
	s.mu.Lock()
	s.maxPendingBytes = limit
	s.mu.Unlock()
}

type multipartManifest struct {
	Bucket            string                   `json:"bucket"`
	Key               string                   `json:"key"`
	ContentType       string                   `json:"content_type"`
	Metadata          map[string]string        `json:"metadata"`
	Tags              map[string]string        `json:"tags"`
	CreatedAt         string                   `json:"created_at"`
	ChecksumAlgorithm string                   `json:"checksum_algorithm,omitempty"`
	ChecksumType      string                   `json:"checksum_type,omitempty"`
	Parts             map[string]multipartPart `json:"parts,omitempty"`
}

type multipartPart struct {
	ETag          string `json:"etag,omitempty"`
	Size          int64  `json:"size,omitempty"`
	ChecksumValue string `json:"checksum_value,omitempty"`
}

func NewMultipartStore(root, tmpRoot, metadataSuffix string) (*MultipartStore, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	tmpAbs, err := filepath.Abs(tmpRoot)
	if err != nil {
		return nil, err
	}
	if metadataSuffix == "" {
		metadataSuffix = DefaultMetadataSuffix
	}
	if err := os.MkdirAll(tmpAbs, 0o755); err != nil {
		return nil, err
	}
	return &MultipartStore{root: rootAbs, tmpRoot: tmpAbs, metadataSuffix: metadataSuffix}, nil
}

func (s *MultipartStore) Create(bucket, key, contentType string, meta map[string]string, tags map[string]string) (string, error) {
	return s.CreateWithChecksum(bucket, key, contentType, meta, tags, "", "")
}

// CreateWithChecksum creates a multipart upload session and records the
// checksum algorithm/type that every uploaded part and the final object must
// use. An empty algorithm means the session has no checksum.
func (s *MultipartStore) CreateWithChecksum(bucket, key, contentType string, meta map[string]string, tags map[string]string, algorithm, checksumType string) (string, error) {
	if _, err := ResolveObjectPath(s.root, bucket, key); err != nil {
		return "", err
	}
	canonicalAlgorithm := ""
	canonicalType := ""
	if algorithm != "" || checksumType != "" {
		parsed, ok := checksum.ParseAlgorithm(algorithm)
		if !ok {
			return "", checksum.ErrUnsupportedAlgorithm
		}
		canonicalAlgorithm = string(parsed)
		if checksumType == "" {
			canonicalType = parsed.DefaultType()
		} else {
			canonicalType = strings.ToUpper(strings.TrimSpace(checksumType))
			if !checksum.ValidType(canonicalType) {
				return "", ErrInvalidRequest
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	uploadID := uuid.NewString()
	dir := s.uploadDir(uploadID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	manifest := multipartManifest{
		Bucket:            bucket,
		Key:               filepath.ToSlash(key),
		ContentType:       normalizeContentType(contentType, key),
		Metadata:          cloneStringMap(meta),
		Tags:              cloneStringMap(tags),
		CreatedAt:         time.Now().UTC().Format(time.RFC3339),
		ChecksumAlgorithm: canonicalAlgorithm,
		ChecksumType:      canonicalType,
		Parts:             map[string]multipartPart{},
	}
	if err := s.writeManifest(uploadID, manifest); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return uploadID, nil
}

func (s *MultipartStore) UploadPart(uploadID string, partNumber int, r io.Reader) (string, error) {
	etag, _, err := s.UploadPartWithChecksum(uploadID, partNumber, r, "", "")
	return etag, err
}

func (s *MultipartStore) UploadPartWithChecksum(uploadID string, partNumber int, r io.Reader, requestedAlgorithm, expectedValue string) (string, string, error) {
	part, err := s.StorePart(uploadID, partNumber, r, requestedAlgorithm, expectedValue)
	return part.ETag, part.ChecksumValue, err
}

// StorePart stores one part and returns its ETag and checksum. If the
// session already specifies an algorithm, any algorithm supplied by the
// request must match it. The computed checksum is saved with the part.
func (s *MultipartStore) StorePart(uploadID string, partNumber int, r io.Reader, requestedAlgorithm, expectedValue string) (PartInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if partNumber < 1 || partNumber > 10000 {
		return PartInfo{}, ErrInvalidPartNumber
	}
	manifest, err := s.readManifest(uploadID)
	if err != nil {
		return PartInfo{}, err
	}
	algo := checksum.Algorithm(manifest.ChecksumAlgorithm)
	if requestedAlgorithm != "" {
		parsed, ok := checksum.ParseAlgorithm(requestedAlgorithm)
		if !ok {
			return PartInfo{}, checksum.ErrUnsupportedAlgorithm
		}
		if algo != "" && parsed != algo {
			return PartInfo{}, ErrChecksumAlgorithmMismatch
		}
		algo = parsed
		if manifest.ChecksumAlgorithm == "" {
			manifest.ChecksumAlgorithm = string(parsed)
			if manifest.ChecksumType == "" {
				manifest.ChecksumType = parsed.DefaultType()
			}
		}
	}
	var expectedDigest []byte
	if expectedValue != "" {
		if algo == "" {
			return PartInfo{}, ErrInvalidDigest
		}
		expectedDigest, err = algo.Decode(expectedValue)
		if err != nil {
			return PartInfo{}, ErrInvalidDigest
		}
	}
	path := s.partPath(uploadID, partNumber)
	oldSize := int64(0)
	if info, err := os.Stat(path); err == nil {
		oldSize = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return PartInfo{}, err
	}
	available := int64(-1)
	if s.maxPendingBytes > 0 {
		pending, err := s.pendingBytesLocked()
		if err != nil {
			return PartInfo{}, err
		}
		available = s.maxPendingBytes - pending + oldSize
		if available < 0 {
			return PartInfo{}, ErrMultipartStorageLimit
		}
	}
	tmp := path + ".tmp-" + randomHex(8)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return PartInfo{}, err
	}
	h := md5.New()
	var checksumHasher hash.Hash
	writers := []io.Writer{f, h}
	if algo != "" {
		checksumHasher = algo.NewHash()
		writers = append(writers, checksumHasher)
	}
	reader := r
	if available >= 0 {
		reader = io.LimitReader(r, available+1)
	}
	written, copyErr := io.Copy(io.MultiWriter(writers...), reader)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		return PartInfo{}, firstErr(copyErr, syncErr, closeErr)
	}
	if available >= 0 && written > available {
		_ = os.Remove(tmp)
		return PartInfo{}, ErrMultipartStorageLimit
	}
	checksumValue := ""
	if algo != "" {
		sum := checksumHasher.Sum(nil)
		if expectedDigest != nil && !bytes.Equal(sum, expectedDigest) {
			_ = os.Remove(tmp)
			return PartInfo{}, ErrBadDigest
		}
		checksumValue = algo.Encode(sum)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return PartInfo{}, err
	}
	etag := hex.EncodeToString(h.Sum(nil))
	if manifest.Parts == nil {
		manifest.Parts = map[string]multipartPart{}
	}
	manifest.Parts[strconv.Itoa(partNumber)] = multipartPart{ETag: etag, Size: written, ChecksumValue: checksumValue}
	if err := s.writeManifest(uploadID, manifest); err != nil {
		return PartInfo{}, err
	}
	return PartInfo{
		PartNumber: partNumber, ETag: etag, Size: written,
		ChecksumAlgorithm: string(algo), ChecksumValue: checksumValue,
	}, nil
}

func (s *MultipartStore) pendingBytesLocked() (int64, error) {
	var total int64
	err := filepath.WalkDir(s.tmpRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "part-") || strings.Contains(entry.Name(), ".tmp-") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (s *MultipartStore) ValidateTarget(uploadID, bucket, key string) error {
	manifest, err := s.readManifest(uploadID)
	if err != nil {
		return err
	}
	if manifest.Bucket != bucket || manifest.Key != filepath.ToSlash(key) {
		return ErrNoSuchUpload
	}
	return nil
}

func (s *MultipartStore) CompleteSize(uploadID string, parts []CompletedPart) (int64, error) {
	_, err := s.validateParts(uploadID, parts)
	if err != nil {
		return 0, err
	}
	total := int64(0)
	for _, part := range parts {
		info, err := os.Stat(s.partPath(uploadID, part.PartNumber))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return 0, ErrInvalidPart
			}
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}

func (s *MultipartStore) ExistingObjectSize(uploadID string) (int64, error) {
	size, _, err := s.ExistingObject(uploadID)
	return size, err
}

// ExistingObject 返回 multipart 目标对象当前的大小与是否已存在。两者必须一起
// 返回:零字节的已存在对象与"不存在"都是 size=0,但节点遥测的对象数语义不同。
func (s *MultipartStore) ExistingObject(uploadID string) (size int64, exists bool, err error) {
	manifest, err := s.readManifest(uploadID)
	if err != nil {
		return 0, false, err
	}
	target, err := ResolveObjectPath(s.root, manifest.Bucket, manifest.Key)
	if err != nil {
		return 0, false, err
	}
	info, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return info.Size(), true, nil
}

func (s *MultipartStore) prepareTarget(bucket, key string) (string, bool, error) {
	isMarker := isMarkerKey(key)
	resolveKey := key
	if isMarker {
		resolveKey = strings.TrimSuffix(key, "/")
		if resolveKey == "" {
			return "", false, ErrInvalidPath
		}
	}
	target, err := ResolveObjectPath(s.root, bucket, resolveKey)
	if err != nil {
		return "", false, err
	}
	bucketDir, err := ResolveBucketPath(s.root, bucket)
	if err != nil {
		return "", false, err
	}

	sep := string(filepath.Separator)
	for p := filepath.Dir(target); p != bucketDir && strings.HasPrefix(p, bucketDir+sep); p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err == nil && info.Mode().IsRegular() {
			return "", false, ErrObjectConflict
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
	}

	info, err := os.Stat(target)
	if err == nil {
		if isMarker && info.Mode().IsRegular() {
			return "", false, ErrObjectConflict
		}
		if !isMarker && info.IsDir() {
			return "", false, ErrObjectConflict
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	return target, isMarker, nil
}

func (s *MultipartStore) Complete(uploadID string, parts []CompletedPart) (ObjectInfo, error) {
	return s.CompleteWithChecksum(uploadID, parts, MultipartChecksum{})
}

func (s *MultipartStore) CompleteWithChecksum(uploadID string, parts []CompletedPart, expected MultipartChecksum) (ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	manifest, err := s.validateParts(uploadID, parts)
	if err != nil {
		return ObjectInfo{}, err
	}
	target, isMarker, err := s.prepareTarget(manifest.Bucket, manifest.Key)
	if err != nil {
		return ObjectInfo{}, err
	}

	checksumAlgo := checksum.Algorithm(manifest.ChecksumAlgorithm)
	checksumType := strings.ToUpper(strings.TrimSpace(manifest.ChecksumType))
	if checksumAlgo != "" {
		if !checksumAlgo.Valid() {
			return ObjectInfo{}, checksum.ErrUnsupportedAlgorithm
		}
		if checksumType == "" {
			checksumType = checksumAlgo.DefaultType()
		}
		if !checksum.ValidType(checksumType) {
			return ObjectInfo{}, ErrInvalidRequest
		}
	}
	if expected.Algorithm != "" && expected.Algorithm != checksumAlgo {
		return ObjectInfo{}, ErrChecksumAlgorithmMismatch
	}
	if expected.Type != "" && expected.Type != checksumType {
		return ObjectInfo{}, ErrBadDigest
	}
	var compositeHasher hash.Hash
	if checksumAlgo != "" && checksumType == checksum.TypeComposite {
		compositeHasher = checksumAlgo.NewHash()
	}

	var partMD5s []byte
	total := int64(0)
	for _, part := range parts {
		partPath := s.partPath(uploadID, part.PartNumber)
		partETag, md5Bytes, size, err := partDigest(partPath)
		if err != nil {
			return ObjectInfo{}, err
		}
		if normalizeETag(part.ETag) != partETag {
			return ObjectInfo{}, ErrInvalidPart
		}
		partMD5s = append(partMD5s, md5Bytes...)
		total += size
		if compositeHasher != nil {
			raw, err := s.partChecksumDigest(uploadID, manifest, part.PartNumber, checksumAlgo)
			if err != nil {
				return ObjectInfo{}, err
			}
			_, _ = compositeHasher.Write(raw)
		}
	}
	objectChecksumValue := ""
	if compositeHasher != nil {
		rawValue := checksumAlgo.Encode(compositeHasher.Sum(nil))
		objectChecksumValue = rawValue + "-" + strconv.Itoa(len(parts))
		if expected.Value != "" && expected.Value != rawValue && expected.Value != objectChecksumValue {
			return ObjectInfo{}, ErrBadDigest
		}
	}

	if isMarker {
		if total != 0 {
			return ObjectInfo{}, ErrInvalidObjectBody
		}
		if checksumAlgo != "" && objectChecksumValue == "" {
			empty := checksumAlgo.NewHash()
			objectChecksumValue = checksumAlgo.Encode(empty.Sum(nil))
			if expected.Value != "" && expected.Value != objectChecksumValue {
				return ObjectInfo{}, ErrBadDigest
			}
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return ObjectInfo{}, err
		}
		contentType := normalizeContentType(manifest.ContentType, manifest.Key)
		metadata := cloneStringMap(manifest.Metadata)
		if err := WriteSidecar(target, s.metadataSuffix, Sidecar{
			ETag:              emptyETag,
			ContentType:       contentType,
			Metadata:          metadata,
			Tags:              cloneStringMap(manifest.Tags),
			Size:              0,
			Directory:         true,
			UploadedAt:        time.Now().UTC().Format(time.RFC3339),
			ChecksumAlgorithm: string(checksumAlgo),
			ChecksumValue:     objectChecksumValue,
			ChecksumType:      checksumType,
		}); err != nil {
			return ObjectInfo{}, err
		}
		if err := os.RemoveAll(s.uploadDir(uploadID)); err != nil {
			return ObjectInfo{}, err
		}
		stat, err := os.Stat(target)
		if err != nil {
			return ObjectInfo{}, err
		}
		return ObjectInfo{
			Key:               filepath.ToSlash(manifest.Key),
			Size:              0,
			ETag:              emptyETag,
			LastModified:      stat.ModTime().UTC(),
			ContentType:       contentType,
			Metadata:          metadata,
			ChecksumAlgorithm: string(checksumAlgo),
			ChecksumValue:     objectChecksumValue,
			ChecksumType:      checksumType,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return ObjectInfo{}, err
	}
	tmp := target + ".merge-" + uploadID
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer os.Remove(tmp)
	var fullHasher hash.Hash
	writers := []io.Writer{out}
	if checksumAlgo != "" && checksumType == checksum.TypeFullObject {
		fullHasher = checksumAlgo.NewHash()
		writers = append(writers, fullHasher)
	}
	for _, part := range parts {
		partPath := s.partPath(uploadID, part.PartNumber)
		in, err := os.Open(partPath)
		if err != nil {
			_ = out.Close()
			return ObjectInfo{}, err
		}
		_, copyErr := io.Copy(io.MultiWriter(writers...), in)
		closeErr := in.Close()
		if copyErr != nil || closeErr != nil {
			_ = out.Close()
			return ObjectInfo{}, firstErr(copyErr, closeErr)
		}
	}
	if fullHasher != nil {
		objectChecksumValue = checksumAlgo.Encode(fullHasher.Sum(nil))
		if expected.Value != "" && expected.Value != objectChecksumValue {
			_ = out.Close()
			return ObjectInfo{}, ErrBadDigest
		}
	}
	syncErr := out.Sync()
	closeErr := out.Close()
	if syncErr != nil || closeErr != nil {
		return ObjectInfo{}, firstErr(syncErr, closeErr)
	}

	if err := os.Rename(tmp, target); err != nil {
		return ObjectInfo{}, err
	}
	stat, err := os.Stat(target)
	if err != nil {
		return ObjectInfo{}, err
	}
	etagSum := md5.Sum(partMD5s)
	etag := hex.EncodeToString(etagSum[:]) + "-" + strconv.Itoa(len(parts))
	metadata := cloneStringMap(manifest.Metadata)
	if err := WriteSidecar(target, s.metadataSuffix, Sidecar{
		ETag:              etag,
		ContentType:       normalizeContentType(manifest.ContentType, manifest.Key),
		Metadata:          metadata,
		Tags:              cloneStringMap(manifest.Tags),
		Size:              total,
		UploadedAt:        time.Now().UTC().Format(time.RFC3339),
		ChecksumAlgorithm: string(checksumAlgo),
		ChecksumValue:     objectChecksumValue,
		ChecksumType:      checksumType,
	}); err != nil {
		return ObjectInfo{}, err
	}
	if err := os.RemoveAll(s.uploadDir(uploadID)); err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{
		Key:               filepath.ToSlash(manifest.Key),
		Size:              total,
		ETag:              etag,
		LastModified:      stat.ModTime().UTC(),
		ContentType:       normalizeContentType(manifest.ContentType, manifest.Key),
		Metadata:          metadata,
		ChecksumAlgorithm: string(checksumAlgo),
		ChecksumValue:     objectChecksumValue,
		ChecksumType:      checksumType,
	}, nil
}

// partChecksumDigest returns the raw digest of a part for composite checksum
// computation. It prefers the digest persisted at UploadPart time and falls
// back to hashing the part file for older manifests.
func (s *MultipartStore) partChecksumDigest(uploadID string, manifest multipartManifest, partNumber int, algo checksum.Algorithm) ([]byte, error) {
	if record, ok := manifest.Parts[strconv.Itoa(partNumber)]; ok && record.ChecksumValue != "" {
		if raw, err := algo.Decode(record.ChecksumValue); err == nil {
			return raw, nil
		}
	}
	f, err := os.Open(s.partPath(uploadID, partNumber))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrInvalidPart
		}
		return nil, err
	}
	defer f.Close()
	h := algo.NewHash()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func (s *MultipartStore) Abort(uploadID string) error {
	if err := validateUploadID(uploadID); err != nil {
		return err
	}
	dir := s.uploadDir(uploadID)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNoSuchUpload
		}
		return err
	}
	return os.RemoveAll(dir)
}

func (s *MultipartStore) ListParts(uploadID string) ([]PartInfo, error) {
	manifest, err := s.readManifest(uploadID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.uploadDir(uploadID))
	if err != nil {
		return nil, err
	}
	parts := make([]PartInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "part-") || strings.Contains(entry.Name(), ".tmp-") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "part-"))
		if err != nil {
			continue
		}
		path := filepath.Join(s.uploadDir(uploadID), entry.Name())
		etag, _, size, err := partDigest(path)
		if err != nil {
			return nil, err
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		part := PartInfo{
			PartNumber: n, ETag: etag, Size: size, LastModified: info.ModTime().UTC(),
			ChecksumAlgorithm: manifest.ChecksumAlgorithm,
		}
		if record, ok := manifest.Parts[strconv.Itoa(n)]; ok {
			part.ChecksumValue = record.ChecksumValue
		}
		parts = append(parts, part)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNumber < parts[j].PartNumber })
	return parts, nil
}

func (s *MultipartStore) ListMultipartUploads(bucket, prefix string) ([]MultipartUploadInfo, error) {
	entries, err := os.ReadDir(s.tmpRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	uploads := make([]MultipartUploadInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifest, err := s.readManifest(entry.Name())
		if err != nil {
			continue
		}
		if manifest.Bucket != bucket || (prefix != "" && !strings.HasPrefix(manifest.Key, prefix)) {
			continue
		}
		createdAt, _ := time.Parse(time.RFC3339, manifest.CreatedAt)
		uploads = append(uploads, MultipartUploadInfo{UploadID: entry.Name(), Bucket: manifest.Bucket, Key: manifest.Key, CreatedAt: createdAt.UTC()})
	}
	sort.Slice(uploads, func(i, j int) bool {
		if uploads[i].Key == uploads[j].Key {
			return uploads[i].UploadID < uploads[j].UploadID
		}
		return uploads[i].Key < uploads[j].Key
	})
	return uploads, nil
}

func (s *MultipartStore) CleanupExpired(ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	entries, err := os.ReadDir(s.tmpRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	now := time.Now().UTC()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		uploadID := entry.Name()
		createdAt := time.Time{}
		manifest, err := s.readManifest(uploadID)
		if err == nil {
			createdAt, _ = time.Parse(time.RFC3339, manifest.CreatedAt)
		}
		if createdAt.IsZero() {
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			createdAt = info.ModTime().UTC()
		}
		if now.Sub(createdAt.UTC()) > ttl {
			if err := os.RemoveAll(s.uploadDir(uploadID)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *MultipartStore) StartGC(ctx <-chan struct{}, interval, ttl time.Duration) {
	if interval <= 0 || ttl <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx:
				return
			case <-ticker.C:
				if err := s.CleanupExpired(ttl); err != nil {
					slog.Warn("multipart gc", "error", err)
				}
			}
		}
	}()
}

func (s *MultipartStore) validateParts(uploadID string, parts []CompletedPart) (multipartManifest, error) {
	manifest, err := s.readManifest(uploadID)
	if err != nil {
		return multipartManifest{}, err
	}
	if len(parts) == 0 {
		return multipartManifest{}, ErrInvalidPart
	}
	last := 0
	for _, part := range parts {
		if part.PartNumber < 1 || part.PartNumber > 10000 {
			return multipartManifest{}, ErrInvalidPartNumber
		}
		if part.PartNumber != last+1 {
			return multipartManifest{}, ErrInvalidPartOrder
		}
		if part.ETag == "" {
			return multipartManifest{}, ErrInvalidPart
		}
		if _, err := os.Stat(s.partPath(uploadID, part.PartNumber)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return multipartManifest{}, ErrInvalidPart
			}
			return multipartManifest{}, err
		}
		record := manifest.Parts[strconv.Itoa(part.PartNumber)]
		for algoName, declared := range part.Checksums {
			algo, ok := checksum.ParseAlgorithm(algoName)
			if !ok {
				return multipartManifest{}, checksum.ErrUnsupportedAlgorithm
			}
			if manifest.ChecksumAlgorithm != "" && string(algo) != manifest.ChecksumAlgorithm {
				return multipartManifest{}, ErrInvalidPart
			}
			if record.ChecksumValue == "" || strings.TrimSpace(declared) != record.ChecksumValue {
				return multipartManifest{}, ErrInvalidPart
			}
		}
		last = part.PartNumber
	}
	return manifest, nil
}

func (s *MultipartStore) readManifest(uploadID string) (multipartManifest, error) {
	if err := validateUploadID(uploadID); err != nil {
		return multipartManifest{}, err
	}
	data, err := os.ReadFile(filepath.Join(s.uploadDir(uploadID), "manifest.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return multipartManifest{}, ErrNoSuchUpload
		}
		return multipartManifest{}, err
	}
	var manifest multipartManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return multipartManifest{}, err
	}
	if manifest.Metadata == nil {
		manifest.Metadata = map[string]string{}
	}
	if manifest.Tags == nil {
		manifest.Tags = map[string]string{}
	}
	if manifest.Parts == nil {
		manifest.Parts = map[string]multipartPart{}
	}
	return manifest, nil
}

func (s *MultipartStore) writeManifest(uploadID string, manifest multipartManifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.uploadDir(uploadID), "manifest.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *MultipartStore) uploadDir(uploadID string) string {
	return filepath.Join(s.tmpRoot, filepath.Base(uploadID))
}

func (s *MultipartStore) partPath(uploadID string, partNumber int) string {
	return filepath.Join(s.uploadDir(uploadID), fmt.Sprintf("part-%05d", partNumber))
}

func validateUploadID(uploadID string) error {
	trimmed := strings.TrimSpace(uploadID)
	parsed, err := uuid.Parse(trimmed)
	if err != nil || parsed.String() != strings.ToLower(trimmed) {
		return ErrNoSuchUpload
	}
	return nil
}

func partDigest(path string) (string, []byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, 0, ErrInvalidPart
		}
		return "", nil, 0, err
	}
	defer f.Close()
	h := md5.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", nil, 0, err
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum), sum, size, nil
}

func normalizeETag(etag string) string {
	etag = strings.TrimSpace(etag)
	etag = strings.Trim(etag, "\"")
	return strings.ToLower(etag)
}
