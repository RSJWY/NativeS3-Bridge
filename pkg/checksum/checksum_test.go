package checksum

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func mustHex(t *testing.T, value string) []byte {
	t.Helper()
	b, err := hex.DecodeString(value)
	if err != nil {
		t.Fatalf("decode hex %q: %v", value, err)
	}
	return b
}

func TestKnownDigestVectors(t *testing.T) {
	tests := []struct {
		algo Algorithm
		data string
		hex  string
	}{
		{SHA256, "hello world\n", "a948904f2f0f479b8f8197694b30184b0d2ed1c1cd2a1ec0fb85d299a192a447"},
		{SHA1, "abc", "a9993e364706816aba3e25717850c26c9cd0d89d"},
		{CRC32, "123456789", "cbf43926"},
		{CRC32C, "123456789", "e3069283"},
		{CRC64NVME, "123456789", "ae8b14860a799888"},
	}
	for _, tc := range tests {
		h := tc.algo.NewHash()
		_, _ = h.Write([]byte(tc.data))
		got := h.Sum(nil)
		if gotHex := hex.EncodeToString(got); gotHex != tc.hex {
			t.Errorf("%s(%q) = %s, want %s", tc.algo, tc.data, gotHex, tc.hex)
		}
		if encoded := tc.algo.Encode(got); encoded != base64.StdEncoding.EncodeToString(mustHex(t, tc.hex)) {
			t.Errorf("%s encode = %s", tc.algo, encoded)
		}
	}
}

func TestCRC64NVMEWireValueMatchesAWSCLI(t *testing.T) {
	// Observed from aws-cli 2.34.62: x-amz-checksum-crc64nvme for "hello world\n".
	h := CRC64NVME.NewHash()
	_, _ = h.Write([]byte("hello world\n"))
	if got := CRC64NVME.Encode(h.Sum(nil)); got != "D3gOhIHSoh8=" {
		t.Fatalf("crc64nvme base64 = %q, want D3gOhIHSoh8=", got)
	}
}

func TestIncrementalHashMatchesOneShot(t *testing.T) {
	data := []byte(strings.Repeat("native-s3-checksum-", 1000))
	for _, algo := range []Algorithm{SHA256, SHA1, CRC32, CRC32C, CRC64NVME} {
		one := algo.NewHash()
		_, _ = one.Write(data)
		inc := algo.NewHash()
		for i := 0; i < len(data); i += 17 {
			end := i + 17
			if end > len(data) {
				end = len(data)
			}
			_, _ = inc.Write(data[i:end])
		}
		if !strings.EqualFold(hex.EncodeToString(one.Sum(nil)), hex.EncodeToString(inc.Sum(nil))) {
			t.Errorf("%s incremental hash differs from one-shot", algo)
		}
	}
}

func TestParseAlgorithmCaseInsensitive(t *testing.T) {
	for _, name := range []string{"sha256", "SHA256", "Sha256", " crc64nvme ", "CRC32c"} {
		if _, ok := ParseAlgorithm(name); !ok {
			t.Errorf("ParseAlgorithm(%q) should succeed", name)
		}
	}
	if _, ok := ParseAlgorithm("md5"); ok {
		t.Error("ParseAlgorithm(md5) should fail")
	}
	if _, ok := ParseAlgorithm(""); ok {
		t.Error("ParseAlgorithm(empty) should fail")
	}
	if (Algorithm("SHA512")).Valid() {
		t.Error("SHA512 must not be valid")
	}
}

func TestDecodeRejectsInvalidBase64AndLength(t *testing.T) {
	valid := SHA256.Encode([]byte(strings.Repeat("x", 32)))
	if _, err := SHA256.Decode(valid); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
	// Hex text instead of base64 of raw bytes must be rejected.
	if _, err := SHA256.Decode(strings.Repeat("ab", 32)); !errors.Is(err, ErrInvalidDigest) {
		t.Errorf("hex-looking value error = %v, want ErrInvalidDigest", err)
	}
	// Right base64 shape, wrong decoded length.
	short := base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := SHA256.Decode(short); !errors.Is(err, ErrInvalidDigest) {
		t.Errorf("short digest error = %v, want ErrInvalidDigest", err)
	}
	if _, err := CRC64NVME.Decode("D3gOhIHSoh8="); err != nil {
		t.Errorf("crc64nvme value rejected: %v", err)
	}
	if _, err := CRC64NVME.Decode("D3gOhIHSoh8"); !errors.Is(err, ErrInvalidDigest) {
		t.Errorf("unpadded crc64nvme error = %v, want ErrInvalidDigest", err)
	}
	if _, err := CRC32.Decode(""); !errors.Is(err, ErrInvalidDigest) {
		t.Errorf("empty value error = %v, want ErrInvalidDigest", err)
	}
	if _, err := CRC32.Decode("!!!!"); !errors.Is(err, ErrInvalidDigest) {
		t.Errorf("bad base64 error = %v, want ErrInvalidDigest", err)
	}
}

func TestHeaderAndElementNames(t *testing.T) {
	if got := SHA256.HeaderName(); got != "x-amz-checksum-sha256" {
		t.Errorf("SHA256 header = %q", got)
	}
	if got := CRC64NVME.HeaderName(); got != "x-amz-checksum-crc64nvme" {
		t.Errorf("CRC64NVME header = %q", got)
	}
	if got := CRC32C.ElementName(); got != "ChecksumCRC32C" {
		t.Errorf("CRC32C element = %q", got)
	}
	if got := CRC64NVME.ElementName(); got != "ChecksumCRC64NVME" {
		t.Errorf("CRC64NVME element = %q", got)
	}
}

func TestDefaultMultipartType(t *testing.T) {
	if CRC64NVME.DefaultType() != TypeFullObject {
		t.Error("CRC64NVME default type should be FULL_OBJECT")
	}
	for _, a := range []Algorithm{SHA256, SHA1, CRC32, CRC32C} {
		if a.DefaultType() != TypeComposite {
			t.Errorf("%s default type should be COMPOSITE", a)
		}
	}
	if !ValidType("full_object") || !ValidType("Composite") || ValidType("PART") {
		t.Error("ValidType mismatch")
	}
}
