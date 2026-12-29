// Package awschunked decodes AWS S3 "aws-chunked" transfer encoding.
//
// AWS SDKs and the CLI send PutObject/UploadPart bodies in this framing when a
// streaming checksum is used:
//
//	Content-Encoding: aws-chunked
//	x-amz-content-sha256: STREAMING-UNSIGNED-PAYLOAD-TRAILER
//	x-amz-decoded-content-length: <decoded byte count>
//	x-amz-trailer: x-amz-checksum-<algo>
//
//	<hex-len>[;chunk-signature=<64 hex>]\r\n<data>\r\n
//	0[;chunk-signature=<64 hex>]\r\n
//	[<trailer-name>:<trailer-value>\r\n]...
//	\r\n
//
// Trailer checksums (CRC32, CRC32C, CRC64NVME, SHA1, SHA256) are verified
// against the decoded object bytes. Signed streaming modes
// (STREAMING-AWS4-HMAC-SHA256-PAYLOAD[-TRAILER]) verify the SigV4 chained
// chunk signature of every chunk and, in trailer mode, the trailer signature.
package awschunked

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"strconv"
	"strings"

	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
)

// Errors surfaced while decoding. Callers map these to S3 XML error codes.
var (
	ErrMalformedChunk      = errors.New("malformed aws-chunked encoding")
	ErrSizeMismatch        = errors.New("decoded length does not match declared length")
	ErrChecksumMismatch    = errors.New("trailer checksum mismatch")
	ErrUnsupportedChecksum = errors.New("unsupported checksum algorithm in aws-chunked trailer")
	ErrMissingChecksum     = errors.New("declared trailer checksum missing")
	ErrInvalidChecksum     = errors.New("invalid checksum value in aws-chunked trailer")
	ErrSignatureMismatch   = errors.New("aws-chunked chunk or trailer signature mismatch")
)

const (
	// maxChunkSize bounds signed chunks (SigV4 streaming uses small chunks).
	maxChunkSize = 64 << 20 // 64 MiB
	// maxUnsignedChunkSize bounds unsigned chunks. AWS SDK for Go v2 can send
	// a whole known-length PutObject body as one unsigned chunk, so this
	// follows the maximum S3 object size instead of the signed chunk limit.
	maxUnsignedChunkSize = 5 << 40 // 5 TiB
	// maxChunkHeaderLine bounds one chunk header line.
	maxChunkHeaderLine = 16 * 1024
	// maxTrailers bounds the number of trailing headers.
	maxTrailers = 64
	// maxTrailerLine bounds one trailer line.
	maxTrailerLine = 8 * 1024
)

const (
	chunkSignatureAlgorithm   = "AWS4-HMAC-SHA256-PAYLOAD"
	trailerSignatureAlgorithm = "AWS4-HMAC-SHA256-TRAILER"
	trailerSignatureHeader    = "x-amz-trailer-signature"
	emptySHA256Hex            = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// Signer carries the SigV4 material needed to verify the chained chunk
// signatures of a signed aws-chunked body. It is initialized with the seed
// signature from the Authorization header and advances after every verified
// chunk.
type Signer struct {
	Key               []byte
	AmzDate           string
	Scope             string
	PreviousSignature string
}

func (s *Signer) verify(algorithm, hashHex, provided string) error {
	var builder strings.Builder
	builder.WriteString(algorithm)
	builder.WriteByte('\n')
	builder.WriteString(s.AmzDate)
	builder.WriteByte('\n')
	builder.WriteString(s.Scope)
	builder.WriteByte('\n')
	builder.WriteString(s.PreviousSignature)
	builder.WriteByte('\n')
	if algorithm == chunkSignatureAlgorithm {
		builder.WriteString(emptySHA256Hex)
		builder.WriteByte('\n')
	}
	builder.WriteString(hashHex)
	mac := hmac.New(sha256.New, s.Key)
	_, _ = mac.Write([]byte(builder.String()))
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(provided)) {
		return ErrSignatureMismatch
	}
	s.PreviousSignature = want
	return nil
}

// Config controls aws-chunked decoding and verification.
type Config struct {
	// ExpectedSize is x-amz-decoded-content-length; -1 means not declared.
	ExpectedSize int64
	// TrailerAlgorithms lists the trailer names declared by x-amz-trailer.
	TrailerAlgorithms []string
	// AllowTrailers permits a trailer section after the zero-length chunk.
	AllowTrailers bool
	// Signer, when non-nil, requires and verifies a chunk-signature on every
	// chunk (STREAMING-AWS4-HMAC-SHA256-PAYLOAD[-TRAILER]).
	Signer *Signer
	// VerifyTrailerSignature requires x-amz-trailer-signature and verifies it
	// against the canonical trailer headers (signed trailer mode).
	VerifyTrailerSignature bool
}

type readerState int

const (
	stateChunkHeader readerState = iota
	stateChunkData
	stateFinalized
)

// Reader decodes an aws-chunked stream into the original object bytes.
type Reader struct {
	src          *bufio.Reader
	expectedSize int64
	bytesRead    int64
	algos        map[string]hash.Hash
	algoOrder    []string
	unsupported  []string
	trailers     map[string]string

	allowTrailers          bool
	signer                 *Signer
	verifyTrailerSignature bool
	chunkHasher            hash.Hash
	chunkSig               string
	trailerSig             string
	canonicalTrailers      strings.Builder

	state          readerState
	chunkRemaining int64
	err            error
}

// NewReader returns a Reader for unsigned aws-chunked streams (trailers
// allowed). expectedSize < 0 skips the decoded-length check.
func NewReader(r io.Reader, expectedSize int64, algos []string) *Reader {
	return NewReaderWithConfig(r, Config{
		ExpectedSize:      expectedSize,
		TrailerAlgorithms: algos,
		AllowTrailers:     true,
	})
}

// NewReaderWithConfig returns a Reader configured for signed/unsigned and
// trailer/signature modes.
func NewReaderWithConfig(r io.Reader, cfg Config) *Reader {
	rd := &Reader{
		src:                    bufio.NewReader(r),
		expectedSize:           cfg.ExpectedSize,
		algos:                  map[string]hash.Hash{},
		trailers:               map[string]string{},
		allowTrailers:          cfg.AllowTrailers,
		signer:                 cfg.Signer,
		verifyTrailerSignature: cfg.VerifyTrailerSignature,
		state:                  stateChunkHeader,
	}
	if rd.signer != nil {
		rd.chunkHasher = sha256.New()
	}
	for _, name := range cfg.TrailerAlgorithms {
		normalized := strings.ToLower(strings.TrimSpace(name))
		if normalized == "" || !strings.HasPrefix(normalized, "x-amz-checksum-") {
			continue
		}
		if _, exists := rd.algos[normalized]; exists {
			continue
		}
		algorithm, ok := checksum.ParseAlgorithm(strings.TrimPrefix(normalized, "x-amz-checksum-"))
		if !ok {
			rd.unsupported = append(rd.unsupported, normalized)
			continue
		}
		rd.algos[normalized] = algorithm.NewHash()
		rd.algoOrder = append(rd.algoOrder, normalized)
	}
	return rd
}

// Trailers returns the parsed trailer headers after Read reached io.EOF.
func (r *Reader) Trailers() map[string]string {
	return r.trailers
}

// Read implements io.Reader, returning decoded object bytes.
func (r *Reader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.state == stateFinalized {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.unsupported) > 0 {
		return 0, r.fail(ErrUnsupportedChecksum)
	}

	for {
		switch r.state {
		case stateChunkHeader:
			line, err := readLine(r.src, maxChunkHeaderLine)
			if err != nil {
				return 0, r.fail(err)
			}
			size, signature, hasSignature, err := parseChunkHeader(line)
			if err != nil {
				return 0, r.fail(err)
			}
			if r.signer != nil {
				if !hasSignature {
					return 0, r.fail(ErrSignatureMismatch)
				}
				if !isLowerHexSHA256(signature) {
					return 0, r.fail(ErrSignatureMismatch)
				}
				if size > maxChunkSize {
					return 0, r.fail(ErrMalformedChunk)
				}
			} else if hasSignature {
				// A signature we cannot verify must never be silently ignored.
				return 0, r.fail(ErrSignatureMismatch)
			} else if size > maxUnsignedChunkSize {
				return 0, r.fail(ErrMalformedChunk)
			}
			if r.expectedSize >= 0 && r.bytesRead+size > r.expectedSize {
				return 0, r.fail(ErrSizeMismatch)
			}
			if size == 0 {
				if r.signer != nil {
					r.chunkSig = signature
					if err := r.signer.verify(chunkSignatureAlgorithm, emptySHA256Hex, r.chunkSig); err != nil {
						return 0, r.fail(err)
					}
				}
				if err := r.readTrailers(); err != nil {
					return 0, r.fail(err)
				}
				if err := r.finalize(); err != nil {
					return 0, r.fail(err)
				}
				r.state = stateFinalized
				return 0, io.EOF
			}
			r.chunkRemaining = size
			r.chunkSig = signature
			if r.chunkHasher != nil {
				r.chunkHasher.Reset()
			}
			r.state = stateChunkData

		case stateChunkData:
			if r.chunkRemaining == 0 {
				r.state = stateChunkHeader
				continue
			}
			toRead := int64(len(p))
			if toRead > r.chunkRemaining {
				toRead = r.chunkRemaining
			}
			n, err := io.ReadFull(r.src, p[:toRead])
			for _, h := range r.algos {
				_, _ = h.Write(p[:n])
			}
			if r.chunkHasher != nil {
				_, _ = r.chunkHasher.Write(p[:n])
			}
			r.chunkRemaining -= int64(n)
			r.bytesRead += int64(n)
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return n, r.fail(ErrMalformedChunk)
				}
				return n, r.fail(err)
			}
			if r.expectedSize >= 0 && r.bytesRead > r.expectedSize {
				return n, r.fail(ErrSizeMismatch)
			}
			if r.chunkRemaining == 0 {
				if err := r.finishChunk(); err != nil {
					return 0, r.fail(err)
				}
				r.state = stateChunkHeader
			}
			return n, nil

		case stateFinalized:
			return 0, io.EOF
		}
	}
}

func (r *Reader) fail(err error) error {
	r.err = err
	return err
}

// finishChunk consumes the CRLF after chunk data and verifies the chunk
// signature (when signed) before the chunk's final bytes are released.
func (r *Reader) finishChunk() error {
	if err := readCRLF(r.src); err != nil {
		return err
	}
	if r.signer != nil {
		return r.signer.verify(chunkSignatureAlgorithm, hex.EncodeToString(r.chunkHasher.Sum(nil)), r.chunkSig)
	}
	return nil
}

func (r *Reader) readTrailers() error {
	for i := 0; i < maxTrailers; i++ {
		line, err := readLine(r.src, maxTrailerLine)
		if err != nil {
			return err
		}
		if line == "" {
			return nil
		}
		if !r.allowTrailers {
			return ErrMalformedChunk
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			return ErrMalformedChunk
		}
		name := strings.ToLower(strings.TrimSpace(line[:colon]))
		value := strings.TrimSpace(line[colon+1:])
		if name == "" {
			return ErrMalformedChunk
		}
		if name == trailerSignatureHeader {
			if r.verifyTrailerSignature {
				r.trailerSig = value
			}
			continue
		}
		if _, duplicate := r.trailers[name]; duplicate {
			return ErrMalformedChunk
		}
		r.trailers[name] = value
		if r.verifyTrailerSignature {
			r.canonicalTrailers.WriteString(name)
			r.canonicalTrailers.WriteByte(':')
			r.canonicalTrailers.WriteString(value)
			r.canonicalTrailers.WriteByte('\n')
		}
	}
	return ErrMalformedChunk
}

func (r *Reader) finalize() error {
	if r.expectedSize >= 0 && r.bytesRead != r.expectedSize {
		return ErrSizeMismatch
	}
	if r.verifyTrailerSignature {
		if r.signer == nil || r.trailerSig == "" {
			return ErrSignatureMismatch
		}
		sum := sha256.Sum256([]byte(r.canonicalTrailers.String()))
		if err := r.signer.verify(trailerSignatureAlgorithm, hex.EncodeToString(sum[:]), r.trailerSig); err != nil {
			return err
		}
	}
	for _, name := range r.algoOrder {
		expected, present := r.trailers[name]
		if !present {
			return ErrMissingChecksum
		}
		algorithm, ok := checksum.ParseAlgorithm(strings.TrimPrefix(name, "x-amz-checksum-"))
		if !ok {
			return ErrUnsupportedChecksum
		}
		decoded, err := algorithm.Decode(expected)
		if err != nil {
			return ErrInvalidChecksum
		}
		sum := r.algos[name].Sum(nil)
		if !hmac.Equal(decoded, sum) {
			return ErrChecksumMismatch
		}
	}
	return nil
}

// parseChunkHeader parses "<hex-size>[;chunk-signature=<64 hex>][;...]".
func parseChunkHeader(line string) (int64, string, bool, error) {
	sizePart := line
	extensions := ""
	if semi := strings.IndexByte(line, ';'); semi >= 0 {
		sizePart = line[:semi]
		extensions = line[semi+1:]
	}
	sizePart = strings.TrimSpace(sizePart)
	if sizePart == "" || len(sizePart) > 16 {
		return 0, "", false, ErrMalformedChunk
	}
	size, err := strconv.ParseInt(sizePart, 16, 64)
	if err != nil || size < 0 {
		return 0, "", false, ErrMalformedChunk
	}
	signature := ""
	hasSignature := false
	for extensions != "" {
		var part string
		part, extensions, _ = strings.Cut(extensions, ";")
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(key) == "chunk-signature" {
			signature = strings.TrimSpace(value)
			hasSignature = true
		}
	}
	return size, signature, hasSignature, nil
}

func isLowerHexSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

// readLine reads a CRLF-terminated line (without CRLF) of at most maxLen
// bytes. Any truncation or missing CRLF is reported as ErrMalformedChunk.
func readLine(r *bufio.Reader, maxLen int) (string, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return "", ErrMalformedChunk
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", ErrMalformedChunk
	}
	body := line[:len(line)-2]
	if len(body) > maxLen {
		return "", ErrMalformedChunk
	}
	return string(body), nil
}

// readCRLF reads and discards exactly "\r\n".
func readCRLF(r *bufio.Reader) error {
	first, err := r.ReadByte()
	if err != nil || first != '\r' {
		return ErrMalformedChunk
	}
	second, err := r.ReadByte()
	if err != nil || second != '\n' {
		return ErrMalformedChunk
	}
	return nil
}

// readCloser combines a Reader with the underlying body closer.
type readCloser struct {
	*Reader
	closer io.Closer
}

// NewReadCloser returns an io.ReadCloser for unsigned aws-chunked decoding.
func NewReadCloser(r io.ReadCloser, expectedSize int64, algos []string) io.ReadCloser {
	return NewReadCloserWithConfig(r, Config{
		ExpectedSize:      expectedSize,
		TrailerAlgorithms: algos,
		AllowTrailers:     true,
	})
}

// NewReadCloserWithConfig returns an io.ReadCloser for the given mode.
func NewReadCloserWithConfig(r io.ReadCloser, cfg Config) io.ReadCloser {
	return &readCloser{Reader: NewReaderWithConfig(r, cfg), closer: r}
}

func (rc *readCloser) Close() error {
	return rc.closer.Close()
}
