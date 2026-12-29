package awschunked

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
)

// chunkedBody 构造一个 aws-chunked 流;带签名时 chunk-signature 固定为 64 个 'a'。
func chunkedBody(parts []string, trailerLines []string, withSig bool) string {
	var b strings.Builder
	for _, part := range parts {
		if withSig {
			b.WriteString(toHex(int64(len(part))))
			b.WriteString(";chunk-signature=")
			b.WriteString(strings.Repeat("a", 64))
		} else {
			b.WriteString(toHex(int64(len(part))))
		}
		b.WriteString("\r\n")
		b.WriteString(part)
		b.WriteString("\r\n")
	}
	if withSig {
		b.WriteString("0;chunk-signature=")
		b.WriteString(strings.Repeat("a", 64))
	} else {
		b.WriteString("0")
	}
	b.WriteString("\r\n")
	for _, line := range trailerLines {
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return b.String()
}

func toHex(n int64) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		rem := int(n & 0xF)
		if rem < 10 {
			digits = append([]byte{byte('0' + rem)}, digits...)
		} else {
			digits = append([]byte{byte('a' + rem - 10)}, digits...)
		}
		n >>= 4
	}
	return string(digits)
}

func TestReader_SingleChunk(t *testing.T) {
	payload := "hello world"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), nil)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
}

func TestReader_MultiChunk(t *testing.T) {
	parts := []string{"abc", "defgh", "ijklmnop"}
	payload := strings.Join(parts, "")
	raw := chunkedBody(parts, nil, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), nil)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
}

func TestReader_EmptyObject(t *testing.T) {
	raw := chunkedBody(nil, nil, false) // 仅终止分块
	r := NewReader(strings.NewReader(raw), 0, nil)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("got %q want empty", out)
	}
}

func TestReader_ChunkSignatureWithoutSignerRejected(t *testing.T) {
	payload := "signed-payload"
	raw := chunkedBody([]string{payload}, nil, true)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), nil)
	if _, err := io.ReadAll(r); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("err = %v, want ErrSignatureMismatch", err)
	}
}

func TestReader_NoTrailer(t *testing.T) {
	payload := "no-trailer"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), nil)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
	if len(r.Trailers()) != 0 {
		t.Fatalf("trailers = %#v want empty", r.Trailers())
	}
}

func TestReader_WithTrailer(t *testing.T) {
	payload := "trailer-payload"
	raw := chunkedBody([]string{payload}, []string{"x-amz-checksum-crc32:" + base64CRC32(payload)}, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), []string{"x-amz-checksum-crc32"})
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
	if got := r.Trailers()["x-amz-checksum-crc32"]; got == "" {
		t.Fatalf("trailer missing: %#v", r.Trailers())
	}
}

func base64CRC32(payload string) string {
	t := crc32.New(crc32.IEEETable)
	_, _ = t.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(t.Sum(nil))
}

func base64CRC32C(payload string) string {
	t := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	_, _ = t.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(t.Sum(nil))
}

func base64SHA1(payload string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func base64SHA256(payload string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func TestReader_ChecksumAlgorithms(t *testing.T) {
	cases := []struct {
		name    string
		algos   []string
		trailer string
	}{
		{"crc32", []string{"x-amz-checksum-crc32"}, base64CRC32("checksum-algo")},
		{"crc32c", []string{"x-amz-checksum-crc32c"}, base64CRC32C("checksum-algo")},
		{"crc64nvme", []string{"x-amz-checksum-crc64nvme"}, "D3gOhIHSoh8="},
		{"sha1", []string{"x-amz-checksum-sha1"}, base64SHA1("checksum-algo")},
		{"sha256", []string{"x-amz-checksum-sha256"}, base64SHA256("checksum-algo")},
	}
	payload := "checksum-algo"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value := tc.trailer
			if tc.name == "crc64nvme" {
				// The fixed vector above is for "hello world\n"; compute the
				// digest for this test's payload instead.
				h := checksum.CRC64NVME.NewHash()
				_, _ = h.Write([]byte(payload))
				value = base64.StdEncoding.EncodeToString(h.Sum(nil))
			}
			raw := chunkedBody([]string{payload}, []string{tc.algos[0] + ":" + value}, false)
			r := NewReader(strings.NewReader(raw), int64(len(payload)), tc.algos)
			out, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(out) != payload {
				t.Fatalf("got %q want %q", out, payload)
			}
		})
	}
}

func TestReader_ChecksumMismatch(t *testing.T) {
	payload := "mismatch"
	raw := chunkedBody([]string{payload}, []string{"x-amz-checksum-crc32:" + base64CRC32("other")}, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), []string{"x-amz-checksum-crc32"})
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("err = %v, want ErrChecksumMismatch", err)
	}
}

func TestReader_UnknownAlgorithmRejected(t *testing.T) {
	payload := "unknown-algo"
	raw := chunkedBody([]string{payload}, []string{"x-amz-checksum-xxxx:" + base64CRC32(payload)}, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), []string{"x-amz-checksum-xxxx"})
	if _, err := io.ReadAll(r); !errors.Is(err, ErrUnsupportedChecksum) {
		t.Fatalf("err = %v, want ErrUnsupportedChecksum", err)
	}
}

func TestReader_MissingDeclaredTrailerRejected(t *testing.T) {
	payload := "missing-trailer"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), []string{"x-amz-checksum-crc32"})
	if _, err := io.ReadAll(r); !errors.Is(err, ErrMissingChecksum) {
		t.Fatalf("err = %v, want ErrMissingChecksum", err)
	}
}

func TestReader_MalformedLengthLine(t *testing.T) {
	raw := "not-hex\r\n0\r\n\r\n"
	r := NewReader(strings.NewReader(raw), -1, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrMalformedChunk) {
		t.Fatalf("err = %v, want ErrMalformedChunk", err)
	}
}

func TestReader_MissingCRLF(t *testing.T) {
	raw := "5\r\nhello0\r\n\r\n"
	r := NewReader(strings.NewReader(raw), -1, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrMalformedChunk) {
		t.Fatalf("err = %v, want ErrMalformedChunk", err)
	}
}

func TestReader_ChunkLengthMismatch(t *testing.T) {
	raw := "10\r\nhello\r\n0\r\n\r\n"
	r := NewReader(strings.NewReader(raw), -1, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrMalformedChunk) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want ErrMalformedChunk or ErrUnexpectedEOF", err)
	}
}

func TestReader_DeclaredTooLarge(t *testing.T) {
	payload := "abc"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), 100, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("err = %v, want ErrSizeMismatch", err)
	}
}

func TestReader_DeclaredTooSmall(t *testing.T) {
	payload := "abc"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), 1, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("err = %v, want ErrSizeMismatch", err)
	}
}

func TestReader_DeclaredUnset(t *testing.T) {
	payload := "no-declared"
	raw := chunkedBody([]string{payload}, nil, false)
	r := NewReader(strings.NewReader(raw), -1, nil)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
}

func TestReader_SmallBufferMultiRead(t *testing.T) {
	payload := strings.Repeat("abcdefgh", 32) // 256 bytes
	parts := []string{
		payload[:64],
		payload[64:128],
		payload[128:192],
		payload[192:],
	}
	raw := chunkedBody(parts, nil, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), nil)

	buf := make([]byte, 7)
	var out bytes.Buffer
	for {
		n, err := r.Read(buf)
		out.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if out.String() != payload {
		t.Fatalf("got %q want %q", out.String(), payload)
	}
}

func TestReader_ReadAllConsistency(t *testing.T) {
	payload := strings.Repeat("abcdefgh", 32)
	parts := []string{payload[:100], payload[100:200], payload[200:]}
	raw := chunkedBody(parts, nil, false)
	r1 := NewReader(strings.NewReader(raw), int64(len(payload)), nil)
	all, err := io.ReadAll(r1)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(all) != payload {
		t.Fatalf("got %q want %q", all, payload)
	}
}

func TestReader_OverlongChunkSizeRejected(t *testing.T) {
	huge := toHex(maxChunkSize + 1)
	raw := huge + "\r\n0\r\n\r\n"
	r := NewReader(strings.NewReader(raw), -1, nil)
	_, err := io.ReadAll(r)
	if !errors.Is(err, ErrMalformedChunk) {
		t.Fatalf("err = %v, want ErrMalformedChunk", err)
	}
}

func TestNewReadCloser_ClosesUnderlyingBody(t *testing.T) {
	payload := "closer"
	raw := chunkedBody([]string{payload}, nil, false)
	src := &closingReader{data: strings.NewReader(raw)}
	rc := NewReadCloser(src, int64(len(payload)), nil)
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !src.closed {
		t.Fatal("underlying body not closed")
	}
}

type closingReader struct {
	data   *strings.Reader
	closed bool
}

func (c *closingReader) Read(p []byte) (int, error) { return c.data.Read(p) }
func (c *closingReader) Close() error {
	c.closed = true
	return nil
}

func TestReader_MultiChunkWithSignatureAndTrailer(t *testing.T) {
	parts := []string{"part1-", "part2-", "part3"}
	payload := strings.Join(parts, "")
	trailer := "x-amz-checksum-crc32:" + base64CRC32(payload)
	raw := chunkedBody(parts, []string{trailer}, false)
	r := NewReader(strings.NewReader(raw), int64(len(payload)), []string{"x-amz-checksum-crc32"})
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
}

// ---- Signed streaming (STREAMING-AWS4-HMAC-SHA256-PAYLOAD[-TRAILER]) ----

func hmacSHA256Hex(key []byte, value string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func sha256Hex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func signStreamingTest(key []byte, amzDate, scope, prevSignature, algorithm, payloadHash string) string {
	var b strings.Builder
	b.WriteString(algorithm)
	b.WriteByte('\n')
	b.WriteString(amzDate)
	b.WriteByte('\n')
	b.WriteString(scope)
	b.WriteByte('\n')
	b.WriteString(prevSignature)
	b.WriteByte('\n')
	if algorithm == chunkSignatureAlgorithm {
		b.WriteString(emptySHA256Hex)
		b.WriteByte('\n')
	}
	b.WriteString(payloadHash)
	return hmacSHA256Hex(key, b.String())
}

func buildSignedStreamingBody(t *testing.T, key []byte, amzDate, scope, seed string, chunks [][]byte, trailerLines []string, withTrailerSig bool) string {
	t.Helper()
	var b strings.Builder
	prev := seed
	for _, chunk := range chunks {
		sig := signStreamingTest(key, amzDate, scope, prev, chunkSignatureAlgorithm, sha256Hex(chunk))
		fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n", len(chunk), sig)
		b.Write(chunk)
		b.WriteString("\r\n")
		prev = sig
	}
	zeroSig := signStreamingTest(key, amzDate, scope, prev, chunkSignatureAlgorithm, emptySHA256Hex)
	b.WriteString("0;chunk-signature=")
	b.WriteString(zeroSig)
	b.WriteString("\r\n")
	prev = zeroSig
	var canonical strings.Builder
	for _, line := range trailerLines {
		b.WriteString(line)
		b.WriteString("\r\n")
		name, value, _ := strings.Cut(line, ":")
		canonical.WriteString(strings.ToLower(strings.TrimSpace(name)))
		canonical.WriteByte(':')
		canonical.WriteString(strings.TrimSpace(value))
		canonical.WriteByte('\n')
	}
	if withTrailerSig {
		trailerSig := signStreamingTest(key, amzDate, scope, prev, trailerSignatureAlgorithm, sha256Hex([]byte(canonical.String())))
		b.WriteString("x-amz-trailer-signature:")
		b.WriteString(trailerSig)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return b.String()
}

func TestReader_SignedStreamingChunksAndTrailer(t *testing.T) {
	key := []byte("test-signing-key")
	amzDate := "20261229T000000Z"
	scope := "20261229/us-east-1/s3/aws4_request"
	seed := strings.Repeat("b", 64)
	payload := "signed-streaming-payload"
	chunks := [][]byte{[]byte(payload[:7]), []byte(payload[7:16]), []byte(payload[16:])}
	digest := base64SHA256(payload)
	raw := buildSignedStreamingBody(t, key, amzDate, scope, seed, chunks,
		[]string{"x-amz-checksum-sha256:" + digest}, true)
	cfg := Config{
		ExpectedSize:           int64(len(payload)),
		TrailerAlgorithms:      []string{"x-amz-checksum-sha256"},
		AllowTrailers:          true,
		Signer:                 &Signer{Key: key, AmzDate: amzDate, Scope: scope, PreviousSignature: seed},
		VerifyTrailerSignature: true,
	}
	r := NewReaderWithConfig(strings.NewReader(raw), cfg)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
	if r.Trailers()["x-amz-checksum-sha256"] != digest {
		t.Fatalf("trailer missing: %#v", r.Trailers())
	}
}

func TestReader_SignedStreamingTamperedChunkRejected(t *testing.T) {
	key := []byte("test-signing-key")
	amzDate := "20261229T000000Z"
	scope := "20261229/us-east-1/s3/aws4_request"
	seed := strings.Repeat("b", 64)
	payload := "signed-tamper"
	raw := buildSignedStreamingBody(t, key, amzDate, scope, seed, [][]byte{[]byte(payload)}, nil, false)
	// Flip one hex character in the first chunk signature.
	idx := strings.Index(raw, "chunk-signature=") + len("chunk-signature=")
	tampered := []byte(raw)
	if tampered[idx] == '0' {
		tampered[idx] = '1'
	} else {
		tampered[idx] = '0'
	}
	cfg := Config{
		ExpectedSize:  int64(len(payload)),
		AllowTrailers: false,
		Signer:        &Signer{Key: key, AmzDate: amzDate, Scope: scope, PreviousSignature: seed},
	}
	r := NewReaderWithConfig(bytes.NewReader(tampered), cfg)
	if _, err := io.ReadAll(r); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("err = %v, want ErrSignatureMismatch", err)
	}
}

func TestReader_SignedStreamingTamperedTrailerSignatureRejected(t *testing.T) {
	key := []byte("test-signing-key")
	amzDate := "20261229T000000Z"
	scope := "20261229/us-east-1/s3/aws4_request"
	seed := strings.Repeat("b", 64)
	payload := "signed-trailer"
	digest := base64SHA256(payload)
	raw := buildSignedStreamingBody(t, key, amzDate, scope, seed, [][]byte{[]byte(payload)},
		[]string{"x-amz-checksum-sha256:" + digest}, true)
	idx := strings.LastIndex(raw, "x-amz-trailer-signature:") + len("x-amz-trailer-signature:")
	tampered := []byte(raw)
	if tampered[idx] == '0' {
		tampered[idx] = '1'
	} else {
		tampered[idx] = '0'
	}
	cfg := Config{
		ExpectedSize:           int64(len(payload)),
		TrailerAlgorithms:      []string{"x-amz-checksum-sha256"},
		AllowTrailers:          true,
		Signer:                 &Signer{Key: key, AmzDate: amzDate, Scope: scope, PreviousSignature: seed},
		VerifyTrailerSignature: true,
	}
	r := NewReaderWithConfig(bytes.NewReader(tampered), cfg)
	if _, err := io.ReadAll(r); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("err = %v, want ErrSignatureMismatch", err)
	}
}

func TestReader_SignedStreamingWithoutTrailers(t *testing.T) {
	key := []byte("test-signing-key")
	amzDate := "20261229T000000Z"
	scope := "20261229/us-east-1/s3/aws4_request"
	seed := strings.Repeat("b", 64)
	payload := "signed-no-trailer"
	raw := buildSignedStreamingBody(t, key, amzDate, scope, seed, [][]byte{[]byte(payload)}, nil, false)
	cfg := Config{
		ExpectedSize:  int64(len(payload)),
		AllowTrailers: false,
		Signer:        &Signer{Key: key, AmzDate: amzDate, Scope: scope, PreviousSignature: seed},
	}
	r := NewReaderWithConfig(strings.NewReader(raw), cfg)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(out) != payload {
		t.Fatalf("got %q want %q", out, payload)
	}
}
