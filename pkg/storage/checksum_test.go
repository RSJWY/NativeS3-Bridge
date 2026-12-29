package storage

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
)

func TestFileBackendChecksumPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	backend, err := NewFileBackend(root)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	payload := "persisted-checksum"
	sum := sha256.Sum256([]byte(payload))
	want := base64.StdEncoding.EncodeToString(sum[:])
	info, err := backend.PutObjectWithOptions("test-bucket", "dir/obj.bin", strings.NewReader(payload), PutObjectOptions{
		ContentType:       "application/octet-stream",
		ChecksumAlgorithm: "SHA256",
		ChecksumValue:     want,
	})
	if err != nil {
		t.Fatalf("put with checksum: %v", err)
	}
	if info.ChecksumAlgorithm != "SHA256" || info.ChecksumValue != want || info.ChecksumType != checksum.TypeFullObject {
		t.Fatalf("returned checksum = %q/%q/%q", info.ChecksumAlgorithm, info.ChecksumValue, info.ChecksumType)
	}

	// Reopen the backend to prove checksums live in the sidecar and survive a
	// restart, rather than only in memory.
	reopened, err := NewFileBackend(root)
	if err != nil {
		t.Fatalf("reopen backend: %v", err)
	}
	head, err := reopened.HeadObject("test-bucket", "dir/obj.bin")
	if err != nil {
		t.Fatalf("head after reopen: %v", err)
	}
	if head.ChecksumAlgorithm != "SHA256" || head.ChecksumValue != want || head.ChecksumType != checksum.TypeFullObject {
		t.Fatalf("persisted checksum = %q/%q/%q, want SHA256/%s/%s", head.ChecksumAlgorithm, head.ChecksumValue, head.ChecksumType, want, checksum.TypeFullObject)
	}
	sidecarBytes, err := os.ReadFile(filepath.Join(root, "test-bucket", "dir", "obj.bin.s3meta"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if !strings.Contains(string(sidecarBytes), `"checksum_algorithm":"SHA256"`) || !strings.Contains(string(sidecarBytes), want) {
		t.Fatalf("sidecar does not persist checksum: %s", sidecarBytes)
	}
}

func TestFileBackendChecksumAlgorithmOnlyServerComputes(t *testing.T) {
	backend, err := NewFileBackend(t.TempDir())
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	payload := "server-computed"
	sum := sha256.Sum256([]byte(payload))
	want := base64.StdEncoding.EncodeToString(sum[:])
	info, err := backend.PutObjectWithOptions("test-bucket", "auto.bin", strings.NewReader(payload), PutObjectOptions{
		ChecksumAlgorithm: "sha256",
	})
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if info.ChecksumAlgorithm != "SHA256" || info.ChecksumValue != want || info.ChecksumType != checksum.TypeFullObject {
		t.Fatalf("computed checksum = %q/%q/%q, want SHA256/%s/FULL_OBJECT", info.ChecksumAlgorithm, info.ChecksumValue, info.ChecksumType, want)
	}
	head, err := backend.HeadObject("test-bucket", "auto.bin")
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if head.ChecksumValue != want {
		t.Fatalf("head checksum = %q, want %q", head.ChecksumValue, want)
	}
}

func TestFileBackendReadsLegacyCompositeChecksum(t *testing.T) {
	root := t.TempDir()
	backend, err := NewFileBackend(root)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	const bucket, key = "test-bucket", "legacy.bin"
	if _, err := backend.PutObject(bucket, key, strings.NewReader("part 1part 2"), ""); err != nil {
		t.Fatalf("seed object: %v", err)
	}
	part1 := sha256.Sum256([]byte("part 1"))
	part2 := sha256.Sum256([]byte("part 2"))
	composite := sha256.Sum256(append(part1[:], part2[:]...))
	digest := checksum.SHA256.Encode(composite[:])
	target := filepath.Join(root, bucket, key)
	if err := WriteSidecar(target, DefaultMetadataSuffix, Sidecar{
		ETag:              "6f90812654b94fcbf0962a09624fac63-2",
		Size:              12,
		ChecksumAlgorithm: string(checksum.SHA256),
		ChecksumType:      checksum.TypeComposite,
		ChecksumValue:     digest,
	}); err != nil {
		t.Fatalf("write legacy sidecar: %v", err)
	}
	head, err := backend.HeadObject(bucket, key)
	if err != nil {
		t.Fatalf("head legacy object: %v", err)
	}
	if head.ChecksumValue != digest+"-2" {
		t.Fatalf("legacy checksum = %q, want %q", head.ChecksumValue, digest+"-2")
	}
}

func TestFileBackendChecksumBadDigestPreservesExistingObject(t *testing.T) {
	root := t.TempDir()
	backend, err := NewFileBackend(root)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	original := "original-bytes"
	sum := sha256.Sum256([]byte(original))
	originalDigest := base64.StdEncoding.EncodeToString(sum[:])
	if _, err := backend.PutObjectWithOptions("test-bucket", "keep.bin", strings.NewReader(original), PutObjectOptions{
		ChecksumAlgorithm: "SHA256",
		ChecksumValue:     originalDigest,
	}); err != nil {
		t.Fatalf("seed put: %v", err)
	}

	wrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	_, err = backend.PutObjectWithOptions("test-bucket", "keep.bin", strings.NewReader("overwrite"), PutObjectOptions{
		ChecksumAlgorithm: "SHA256",
		ChecksumValue:     wrong,
	})
	if !errors.Is(err, ErrBadDigest) {
		t.Fatalf("bad checksum overwrite error = %v, want ErrBadDigest", err)
	}

	info, err := backend.HeadObject("test-bucket", "keep.bin")
	if err != nil {
		t.Fatalf("head after failed overwrite: %v", err)
	}
	if info.Size != int64(len(original)) || info.ChecksumValue != originalDigest {
		t.Fatalf("object changed after failed overwrite: size=%d checksum=%q", info.Size, info.ChecksumValue)
	}
	rc, _, err := backend.GetObject("test-bucket", "keep.bin", nil)
	if err != nil {
		t.Fatalf("get after failed overwrite: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != original {
		t.Fatalf("bytes after failed overwrite = %q, want %q", data, original)
	}
	entries, err := os.ReadDir(filepath.Join(root, "test-bucket"))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestFileBackendChecksumInvalidAndUnsupportedValues(t *testing.T) {
	backend, err := NewFileBackend(t.TempDir())
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	cases := []struct {
		name string
		opts PutObjectOptions
		want error
	}{
		{
			name: "invalid base64",
			opts: PutObjectOptions{ChecksumAlgorithm: "SHA256", ChecksumValue: "not-base64!!!"},
			want: ErrInvalidDigest,
		},
		{
			name: "wrong digest length",
			opts: PutObjectOptions{ChecksumAlgorithm: "SHA256", ChecksumValue: base64.StdEncoding.EncodeToString([]byte("short"))},
			want: ErrInvalidDigest,
		},
		{
			name: "unsupported algorithm",
			opts: PutObjectOptions{ChecksumAlgorithm: "SHA512"},
			want: checksum.ErrUnsupportedAlgorithm,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := backend.PutObjectWithOptions("test-bucket", "bad.bin", strings.NewReader("payload"), tc.opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if _, err := backend.HeadObject("test-bucket", "bad.bin"); !errors.Is(err, ErrNoSuchKey) && !errors.Is(err, ErrNoSuchBucket) {
				t.Fatalf("object exists after rejected put: %v", err)
			}
		})
	}
}
