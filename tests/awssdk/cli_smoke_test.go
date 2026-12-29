package awssdk_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RSJWY/NativeS3-Bridge/pkg/auth"
	"github.com/RSJWY/NativeS3-Bridge/pkg/checksum"
	"github.com/RSJWY/NativeS3-Bridge/pkg/config"
	dbpkg "github.com/RSJWY/NativeS3-Bridge/pkg/db"
	"github.com/RSJWY/NativeS3-Bridge/pkg/quota"
	"github.com/RSJWY/NativeS3-Bridge/pkg/server"
	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

func newCLITestEnv(t *testing.T) (string, []string) {
	t.Helper()
	gdb, err := dbpkg.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := dbpkg.Migrate(gdb); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	cred := &dbpkg.Credential{AccessKey: "CLITEST", SecretKey: "CLITESTSECRET", Status: "enabled"}
	if err := gdb.Create(cred).Error; err != nil {
		t.Fatalf("create credential: %v", err)
	}
	dataRoot := t.TempDir()
	backend, err := storage.NewFileBackend(dataRoot)
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	multipartStore, err := storage.NewMultipartStore(dataRoot, t.TempDir(), storage.DefaultMetadataSuffix)
	if err != nil {
		t.Fatalf("new multipart store: %v", err)
	}
	bucketStore := storage.NewBucketStore(gdb, dataRoot, storage.DefaultBucketACLCacheTTL)
	if err := bucketStore.Create("cli-bucket"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	credentialStore := auth.NewCredentialStore(gdb, auth.DefaultCredentialCacheTTL)
	authenticator := auth.NewLocalSigV4Authenticator(credentialStore, "us-east-1")
	handler := server.NewRouter(backend, multipartStore, bucketStore, authenticator,
		func(uint, int64, quota.Op) error { return nil }, nil, config.RateLimitConfig{})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"LANG=C.UTF-8",
		"AWS_ACCESS_KEY_ID=CLITEST",
		"AWS_SECRET_ACCESS_KEY=CLITESTSECRET",
		"AWS_DEFAULT_REGION=us-east-1",
		"AWS_REGION=us-east-1",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_PAGER=",
		"AWS_MAX_ATTEMPTS=1",
		"AWS_CLI_AUTO_PROMPT=off",
	}
	return srv.URL, env
}

func runCLI(t *testing.T, env []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("aws", args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func runShell(t *testing.T, env []string, script string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-c", "set -o pipefail\n"+script)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestAWSCLISmoke(t *testing.T) {
	if _, err := exec.LookPath("aws"); err != nil {
		t.Skip("aws CLI not installed")
	}
	endpoint, env := newCLITestEnv(t)
	work := t.TempDir()
	csFile := filepath.Join(work, "cs.bin")
	payload := []byte("hello world\n")
	if err := os.WriteFile(csFile, payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	sum := sha256.Sum256(payload)
	wantSHA := base64.StdEncoding.EncodeToString(sum[:])

	// 1. put-object --checksum-algorithm SHA256
	stdout, stderr, err := runCLI(t, env, "s3api", "put-object", "--bucket", "cli-bucket", "--key", "test/cs.bin",
		"--body", csFile, "--checksum-algorithm", "SHA256", "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("put-object --checksum-algorithm SHA256 failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var putResult map[string]any
	if err := json.Unmarshal([]byte(stdout), &putResult); err != nil {
		t.Fatalf("parse put-object output: %v output=%s", err, stdout)
	}
	gotSHA, _ := putResult["ChecksumSHA256"].(string)
	if gotSHA != wantSHA {
		t.Fatalf("put-object ChecksumSHA256 = %q, want %q", gotSHA, wantSHA)
	}
	opensslOut, err := exec.Command("bash", "-c", fmt.Sprintf("openssl dgst -sha256 -binary %q | base64 -w0", csFile)).Output()
	if err != nil {
		t.Logf("openssl unavailable, using Go sha256 as reference: %v", err)
		opensslOut = []byte(wantSHA)
	}
	if strings.TrimSpace(string(opensslOut)) != gotSHA {
		t.Fatalf("CLI checksum %q != openssl %q", gotSHA, strings.TrimSpace(string(opensslOut)))
	}
	t.Logf("PASS put-object: ChecksumSHA256=%s (openssl matches)", gotSHA)

	// 2. head-object --checksum-mode enabled
	stdout, stderr, err = runCLI(t, env, "s3api", "head-object", "--bucket", "cli-bucket", "--key", "test/cs.bin",
		"--checksum-mode", "enabled", "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("head-object --checksum-mode enabled failed: %v\nstderr=%s", err, stderr)
	}
	var headResult map[string]any
	if err := json.Unmarshal([]byte(stdout), &headResult); err != nil {
		t.Fatalf("parse head-object output: %v output=%s", err, stdout)
	}
	if headResult["ChecksumSHA256"] != wantSHA {
		t.Fatalf("head-object ChecksumSHA256 = %v, want %q", headResult["ChecksumSHA256"], wantSHA)
	}
	t.Logf("PASS head-object: ChecksumSHA256=%v", headResult["ChecksumSHA256"])

	// 3. wrong --checksum-sha256 -> BadDigest, then head-object -> 404
	wrong := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	stdout, stderr, err = runCLI(t, env, "s3api", "put-object", "--bucket", "cli-bucket", "--key", "test/bad.bin",
		"--body", csFile, "--checksum-algorithm", "SHA256", "--checksum-sha256", wrong, "--endpoint-url", endpoint)
	if err == nil {
		t.Fatalf("put-object with wrong checksum unexpectedly succeeded: %s", stdout)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "BadDigest") {
		t.Fatalf("wrong checksum error does not contain BadDigest:\n%s", combined)
	}
	_, stderr, err = runCLI(t, env, "s3api", "head-object", "--bucket", "cli-bucket", "--key", "test/bad.bin", "--endpoint-url", endpoint)
	if err == nil {
		t.Fatalf("head-object after BadDigest succeeded, want 404")
	}
	if !strings.Contains(stderr, "404") && !strings.Contains(stderr, "NotFound") && !strings.Contains(stderr, "NoSuchKey") {
		t.Fatalf("head-object after BadDigest stderr = %s, want 404/NotFound", stderr)
	}
	t.Logf("PASS wrong checksum: BadDigest; subsequent head-object returned 404")

	// 4. conditional delete/get with bogus If-Match -> PreconditionFailed, object stays
	_, stderr, err = runCLI(t, env, "s3api", "put-object", "--bucket", "cli-bucket", "--key", "test/cond.bin",
		"--body", csFile, "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("seed conditional object failed: %v\n%s", err, stderr)
	}
	getOutFile := filepath.Join(work, "cond-get.bin")
	stdout, stderr, err = runCLI(t, env, "s3api", "get-object", "--bucket", "cli-bucket", "--key", "test/cond.bin",
		"--if-match", "bogus-etag", getOutFile, "--endpoint-url", endpoint)
	if err == nil || !strings.Contains(stdout+stderr, "PreconditionFailed") {
		t.Fatalf("get-object bogus If-Match = %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	t.Logf("PASS get-object --if-match bogus -> PreconditionFailed")

	stdout, stderr, err = runCLI(t, env, "s3api", "delete-object", "--bucket", "cli-bucket", "--key", "test/cond.bin",
		"--if-match", "bogus-etag", "--endpoint-url", endpoint)
	if err == nil || !strings.Contains(stdout+stderr, "PreconditionFailed") {
		t.Fatalf("delete-object bogus If-Match = %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	stdout, stderr, err = runCLI(t, env, "s3api", "head-object", "--bucket", "cli-bucket", "--key", "test/cond.bin", "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("object disappeared after bogus conditional delete: %v\n%s", err, stderr)
	}
	t.Logf("PASS delete-object --if-match bogus -> PreconditionFailed; object still exists")

	// 5. stdin pipe upload and stdout pipe download compare bytes
	stdout, stderr, err = runShell(t, env, fmt.Sprintf("cat %q | aws --endpoint-url %q s3 cp - s3://cli-bucket/test/stdin.bin", csFile, endpoint))
	if err != nil {
		t.Fatalf("stdin pipe upload failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	stdinDownload := filepath.Join(work, "stdin-download.bin")
	stdout, stderr, err = runShell(t, env, fmt.Sprintf("aws --endpoint-url %q s3 cp s3://cli-bucket/test/stdin.bin - > %q", endpoint, stdinDownload))
	if err != nil {
		t.Fatalf("stdout pipe download failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	downloaded, err := os.ReadFile(stdinDownload)
	if err != nil {
		t.Fatalf("read downloaded stdin file: %v", err)
	}
	if !bytes.Equal(downloaded, payload) {
		t.Fatalf("stdin round-trip bytes differ: got %q want %q", downloaded, payload)
	}
	t.Logf("PASS stdin pipe round-trip: %d bytes identical", len(downloaded))

	// 6. >10MB upload/download via aws s3 cp (multipart)
	bigFile := filepath.Join(work, "big.bin")
	bigPayload := bytes.Repeat([]byte("0123456789abcdef-native-s3-multipart-"), 350000) // ~14.7 MB
	if err := os.WriteFile(bigFile, bigPayload, 0o644); err != nil {
		t.Fatalf("write big file: %v", err)
	}
	stdout, stderr, err = runCLI(t, env, "--endpoint-url", endpoint, "s3", "cp", bigFile, "s3://cli-bucket/test/big.bin")
	if err != nil {
		t.Fatalf("aws s3 cp big upload failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	bigDownload := filepath.Join(work, "big-download.bin")
	stdout, stderr, err = runCLI(t, env, "--endpoint-url", endpoint, "s3", "cp", "s3://cli-bucket/test/big.bin", bigDownload)
	if err != nil {
		t.Fatalf("aws s3 cp big download failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	gotBig, err := os.ReadFile(bigDownload)
	if err != nil {
		t.Fatalf("read big download: %v", err)
	}
	if !bytes.Equal(gotBig, bigPayload) {
		t.Fatalf("big multipart round-trip bytes differ: got %d bytes want %d", len(gotBig), len(bigPayload))
	}
	stdout, stderr, err = runCLI(t, env, "s3api", "head-object", "--bucket", "cli-bucket", "--key", "test/big.bin", "--checksum-mode", "enabled", "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("head-object big.bin failed: %v\n%s", err, stderr)
	}
	var bigHead map[string]any
	if err := json.Unmarshal([]byte(stdout), &bigHead); err != nil {
		t.Fatalf("parse big head output: %v output=%s", err, stdout)
	}
	if int64(bigHead["ContentLength"].(float64)) != int64(len(bigPayload)) {
		t.Fatalf("big object ContentLength = %v, want %d", bigHead["ContentLength"], len(bigPayload))
	}
	crcHash := checksum.CRC64NVME.NewHash()
	_, _ = crcHash.Write(bigPayload)
	wantCRC := checksum.CRC64NVME.Encode(crcHash.Sum(nil))
	if got := bigHead["ChecksumCRC64NVME"]; got != wantCRC {
		t.Fatalf("big object ChecksumCRC64NVME = %v, want full-object %q", got, wantCRC)
	}
	if got := bigHead["ChecksumType"]; got != "FULL_OBJECT" {
		t.Fatalf("big object ChecksumType = %v, want FULL_OBJECT", got)
	}
	t.Logf("PASS >10MB multipart round-trip: %d bytes identical; ETag=%v ChecksumCRC64NVME=%v ChecksumType=%v", len(gotBig), bigHead["ETag"], bigHead["ChecksumCRC64NVME"], bigHead["ChecksumType"])

	// 7. clean up all objects and verify listing is empty
	stdout, stderr, err = runCLI(t, env, "--endpoint-url", endpoint, "s3", "rm", "s3://cli-bucket/test/", "--recursive")
	if err != nil {
		t.Fatalf("cleanup s3 rm failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	stdout, stderr, err = runCLI(t, env, "s3api", "list-objects-v2", "--bucket", "cli-bucket", "--prefix", "test/", "--endpoint-url", endpoint)
	if err != nil {
		t.Fatalf("list after cleanup failed: %v\n%s", err, stderr)
	}
	var listed map[string]any
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("parse list output: %v output=%s", err, stdout)
	}
	if contents, ok := listed["Contents"].([]any); ok && len(contents) > 0 {
		t.Fatalf("objects remain after cleanup: %v", contents)
	}
	t.Logf("PASS cleanup: list-objects-v2 prefix test/ is empty")
}
