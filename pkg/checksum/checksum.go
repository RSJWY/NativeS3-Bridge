// Package checksum implements the additional checksum algorithms supported by
// the S3 API. Values on the wire are always standard base64 (with padding) of
// the raw, big-endian binary digest.
package checksum

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"strings"
)

// Algorithm is the canonical upper-case S3 checksum algorithm name.
type Algorithm string

const (
	SHA256    Algorithm = "SHA256"
	SHA1      Algorithm = "SHA1"
	CRC32     Algorithm = "CRC32"
	CRC32C    Algorithm = "CRC32C"
	CRC64NVME Algorithm = "CRC64NVME"
)

const (
	TypeComposite  = "COMPOSITE"
	TypeFullObject = "FULL_OBJECT"
)

var (
	// ErrInvalidDigest reports a malformed checksum value (bad base64 or a
	// decoded length that does not match the algorithm).
	ErrInvalidDigest = errors.New("invalid checksum digest")
	// ErrUnsupportedAlgorithm reports an algorithm this server does not
	// implement. Callers must surface it instead of ignoring the checksum.
	ErrUnsupportedAlgorithm = errors.New("unsupported checksum algorithm")
)

var byName = map[string]Algorithm{
	"SHA256":    SHA256,
	"SHA1":      SHA1,
	"CRC32":     CRC32,
	"CRC32C":    CRC32C,
	"CRC64NVME": CRC64NVME,
}

// ParseAlgorithm resolves an algorithm name case-insensitively.
func ParseAlgorithm(value string) (Algorithm, bool) {
	a, ok := byName[strings.ToUpper(strings.TrimSpace(value))]
	return a, ok
}

// Valid reports whether a is one of the supported algorithms.
func (a Algorithm) Valid() bool {
	_, ok := byName[string(a)]
	return ok
}

// HeaderName is the lower-case x-amz-checksum-<algo> header name.
func (a Algorithm) HeaderName() string {
	return "x-amz-checksum-" + strings.ToLower(string(a))
}

// ElementName is the XML element name used by S3 responses
// (for example ChecksumSHA256 or ChecksumCRC64NVME).
func (a Algorithm) ElementName() string {
	return "Checksum" + string(a)
}

// DigestSize is the raw digest length in bytes.
func (a Algorithm) DigestSize() int {
	switch a {
	case SHA256:
		return sha256.Size
	case SHA1:
		return sha1.Size
	case CRC32, CRC32C:
		return 4
	case CRC64NVME:
		return 8
	default:
		return 0
	}
}

// NewHash returns a fresh hash.Hash for the algorithm.
func (a Algorithm) NewHash() hash.Hash {
	switch a {
	case SHA256:
		return sha256.New()
	case SHA1:
		return sha1.New()
	case CRC32:
		return crc32.NewIEEE()
	case CRC32C:
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case CRC64NVME:
		return &crc64NVMEHash{}
	default:
		return nil
	}
}

// Encode converts a raw digest to the S3 wire representation.
func (a Algorithm) Encode(sum []byte) string {
	return base64.StdEncoding.EncodeToString(sum)
}

// Decode validates and decodes a wire checksum value. Both the base64 syntax
// and the decoded length are checked; any problem returns ErrInvalidDigest.
func (a Algorithm) Decode(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ErrInvalidDigest
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return nil, ErrInvalidDigest
	}
	if len(decoded) != a.DigestSize() {
		return nil, ErrInvalidDigest
	}
	// Reject non-canonical encodings (for example non-zero unused bits).
	if base64.StdEncoding.EncodeToString(decoded) != value {
		return nil, ErrInvalidDigest
	}
	return decoded, nil
}

// DefaultType is the checksum type S3 uses for multipart uploads when the
// client does not specify x-amz-checksum-type.
func (a Algorithm) DefaultType() string {
	if a == CRC64NVME {
		return TypeFullObject
	}
	return TypeComposite
}

// ValidType reports whether value is a known checksum type.
func ValidType(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case TypeComposite, TypeFullObject:
		return true
	default:
		return false
	}
}

// crc64NVMEHash implements CRC-64/NVME (reflected polynomial
// 0x9A6C9329AC4BC9B5, init 0xFFFFFFFFFFFFFFFF, xorout 0xFFFFFFFFFFFFFFFF).
// Go's hash/crc64.Update performs the required inversion internally, so
// Update(0, table, p) produces the NVMe CRC directly.
type crc64NVMEHash struct {
	crc uint64
}

var crc64NVMETable = crc64.MakeTable(0x9A6C9329AC4BC9B5)

func (h *crc64NVMEHash) Write(p []byte) (int, error) {
	h.crc = crc64.Update(h.crc, crc64NVMETable, p)
	return len(p), nil
}

func (h *crc64NVMEHash) Sum(b []byte) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], h.crc)
	return append(b, buf[:]...)
}

func (h *crc64NVMEHash) Reset()         { h.crc = 0 }
func (h *crc64NVMEHash) Size() int      { return 8 }
func (h *crc64NVMEHash) BlockSize() int { return 1 }
