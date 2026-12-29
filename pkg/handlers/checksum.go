package handlers

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/RSJWY/NativeS3-Bridge/pkg/awschunked"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

type checksumRequest struct {
	Algorithm checksum.Algorithm
	Value     string // standard-base64 value from a concrete header, if supplied
}

// checksumControlHeaders are x-amz-checksum-* headers that are not themselves
// checksum values.
var checksumControlHeaders = map[string]struct{}{
	"x-amz-checksum-mode":      {},
	"x-amz-checksum-algorithm": {},
	"x-amz-checksum-type":      {},
	"x-amz-checksum-location":  {},
}

// parseChecksumRequest parses the checksum related headers of PutObject and
// UploadPart:
//   - x-amz-sdk-checksum-algorithm (algorithm only; server computes)
//   - x-amz-checksum-<algo> (concrete expected value)
//   - x-amz-trailer: x-amz-checksum-<algo> (value arrives in the aws-chunked trailer)
//
// Unsupported or conflicting headers return an explicit 400 error; they are
// never ignored.
func parseChecksumRequest(r *http.Request) (checksumRequest, error) {
	var result checksumRequest

	var sdkAlgorithm checksum.Algorithm
	if raw := strings.TrimSpace(r.Header.Get("x-amz-sdk-checksum-algorithm")); raw != "" {
		parsed, ok := checksum.ParseAlgorithm(raw)
		if !ok {
			return result, newInvalidRequestError(fmt.Sprintf("Unsupported checksum algorithm %q", raw))
		}
		sdkAlgorithm = parsed
	}
	// CopyObject spells the algorithm request header x-amz-checksum-algorithm;
	// accept it on PutObject/UploadPart as well so it is never silently
	// ignored if a client sends it there.
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-algorithm")); raw != "" {
		parsed, ok := checksum.ParseAlgorithm(raw)
		if !ok {
			return result, newInvalidRequestError(fmt.Sprintf("Unsupported checksum algorithm %q", raw))
		}
		if sdkAlgorithm != "" && sdkAlgorithm != parsed {
			return result, newInvalidRequestError("Conflicting checksum algorithm headers")
		}
		sdkAlgorithm = parsed
	}
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-type")); raw != "" {
		if !strings.EqualFold(raw, checksum.TypeFullObject) {
			return result, newInvalidRequestError("PutObject and UploadPart only support checksum type FULL_OBJECT")
		}
	}

	concrete, err := parseChecksumValueHeader(r.Header, false)
	if err != nil {
		return result, err
	}

	if sdkAlgorithm != "" && concrete.Algorithm != "" && sdkAlgorithm != concrete.Algorithm {
		return result, newInvalidRequestError("The x-amz-sdk-checksum-algorithm header does not match the supplied checksum header")
	}

	// A trailer checksum is declared by header name; its value is sent after
	// the zero-length aws-chunked chunk.
	var trailerAlgorithm checksum.Algorithm
	trailerCount := 0
	if raw := strings.Join(r.Header.Values("x-amz-trailer"), ","); raw != "" {
		if !awschunked.HasDecodedBody(r.Context()) {
			return result, newInvalidRequestError("x-amz-trailer requires aws-chunked Content-Encoding or a STREAMING-* x-amz-content-sha256 value")
		}
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" || !strings.HasPrefix(name, "x-amz-checksum-") {
				continue
			}
			parsed, ok := checksum.ParseAlgorithm(strings.TrimPrefix(name, "x-amz-checksum-"))
			if !ok {
				return result, newInvalidRequestError(fmt.Sprintf("Unsupported checksum trailer %q", name))
			}
			trailerAlgorithm = parsed
			trailerCount++
		}
	}
	if trailerCount > 1 {
		return result, newInvalidRequestError("Multiple checksum trailers are not supported")
	}
	if trailerCount == 1 {
		if sdkAlgorithm != "" && sdkAlgorithm != trailerAlgorithm {
			return result, newInvalidRequestError("The x-amz-sdk-checksum-algorithm header does not match the trailer checksum")
		}
		if concrete.Algorithm != "" && concrete.Algorithm != trailerAlgorithm {
			return result, newInvalidRequestError("The supplied checksum header does not match the trailer checksum")
		}
	}

	switch {
	case concrete.Algorithm != "":
		result = concrete
	case sdkAlgorithm != "":
		result.Algorithm = sdkAlgorithm
	case trailerAlgorithm != "":
		result.Algorithm = trailerAlgorithm
	}
	return result, nil
}

// parseChecksumValueHeader parses the expected digest from a single checksum
// header. CompleteMultipartUpload also accepts the composite wire format.
func parseChecksumValueHeader(headers http.Header, allowPartCount bool) (checksumRequest, error) {
	var result checksumRequest
	for name, values := range headers {
		lower := strings.ToLower(name)
		algorithmName, isChecksum := strings.CutPrefix(lower, "x-amz-checksum-")
		if !isChecksum {
			continue
		}
		if _, isControl := checksumControlHeaders[lower]; isControl {
			continue
		}
		algorithm, ok := checksum.ParseAlgorithm(algorithmName)
		if !ok {
			return checksumRequest{}, newInvalidRequestError(fmt.Sprintf("Unsupported checksum header %q", name))
		}
		if result.Algorithm != "" || len(values) != 1 {
			return checksumRequest{}, newInvalidRequestError("Multiple checksum header values were provided")
		}
		value := strings.TrimSpace(values[0])
		digest := value
		if allowPartCount {
			if raw, count, ok := strings.Cut(value, "-"); ok {
				number, err := strconv.Atoi(count)
				if err != nil || number < 1 || number > 10000 || strconv.Itoa(number) != count {
					return checksumRequest{}, storage.ErrInvalidDigest
				}
				digest = raw
			}
		}
		if _, err := algorithm.Decode(digest); err != nil {
			return checksumRequest{}, &s3HeaderError{
				code:    "InvalidDigest",
				message: fmt.Sprintf("The %s checksum value is not valid standard base64 of a %d-byte digest", algorithm, algorithm.DigestSize()),
				status:  http.StatusBadRequest,
			}
		}
		result = checksumRequest{Algorithm: algorithm, Value: value}
	}
	return result, nil
}

// parseMultipartChecksumRequest parses CreateMultipartUpload's
// x-amz-checksum-algorithm and optional x-amz-checksum-type headers.
func parseMultipartChecksumRequest(r *http.Request) (checksum.Algorithm, string, error) {
	var algorithm checksum.Algorithm
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-algorithm")); raw != "" {
		parsed, ok := checksum.ParseAlgorithm(raw)
		if !ok {
			return "", "", newInvalidRequestError(fmt.Sprintf("Unsupported checksum algorithm %q", raw))
		}
		algorithm = parsed
	}
	checksumType := ""
	if raw := strings.TrimSpace(r.Header.Get("x-amz-checksum-type")); raw != "" {
		if algorithm == "" {
			return "", "", newInvalidRequestError("x-amz-checksum-type requires x-amz-checksum-algorithm")
		}
		if !checksum.ValidType(raw) {
			return "", "", newInvalidRequestError(fmt.Sprintf("Unsupported checksum type %q", raw))
		}
		checksumType = strings.ToUpper(raw)
	}
	return algorithm, checksumType, nil
}

// checksumModeEnabled reports whether x-amz-checksum-mode asks for persisted
// checksum headers. The value comparison must be case-insensitive because
// AWS SDKs send "ENABLED".
func checksumModeEnabled(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("x-amz-checksum-mode")), "ENABLED")
}

// writeObjectChecksumHeaders emits the persisted checksum on HeadObject and
// full-object GetObject responses when checksum mode is enabled.
func writeObjectChecksumHeaders(w http.ResponseWriter, r *http.Request, info storage.ObjectInfo, include bool) {
	if !include || !checksumModeEnabled(r) {
		return
	}
	if info.ChecksumAlgorithm == "" || info.ChecksumValue == "" {
		return
	}
	algorithm, ok := checksum.ParseAlgorithm(info.ChecksumAlgorithm)
	if !ok {
		return
	}
	w.Header().Set(algorithm.HeaderName(), info.ChecksumValue)
	if info.ChecksumType != "" {
		w.Header().Set("x-amz-checksum-type", info.ChecksumType)
	}
}
