//go:build integration

// Integration tests against real, disposable infrastructure started by
// scripts/backup-integration.sh: an S3-compatible server (SeaweedFS),
// PostgreSQL and MySQL, all on 127.0.0.1 with per-run synthetic credentials.
// Nothing here is mocked: uploads are SigV4-signed requests to a real object
// store and restores replay real dumps into real databases.
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type integrationEnv struct {
	s3Endpoint, s3Access, s3Secret string
	pgPort, mysqlPort              int
	pgPassword, mysqlPassword      string
	keyV1, keyV2                   string
}

func requireIntegrationEnv(t *testing.T) integrationEnv {
	t.Helper()
	get := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			t.Fatalf("%s is not set; start the disposable stack with scripts/backup-integration.sh up", name)
		}
		return value
	}
	port := func(name string) int {
		value, err := strconv.Atoi(get(name))
		if err != nil || value < 1024 || value > 65535 {
			t.Fatalf("%s must be a nonprivileged port", name)
		}
		return value
	}
	env := integrationEnv{
		s3Endpoint: get("CLOUDDECK_IT_S3_ENDPOINT"), s3Access: get("CLOUDDECK_IT_S3_ACCESS_KEY"), s3Secret: get("CLOUDDECK_IT_S3_SECRET_KEY"),
		pgPort: port("CLOUDDECK_IT_PG_PORT"), pgPassword: get("CLOUDDECK_IT_PG_PASSWORD"),
		mysqlPort: port("CLOUDDECK_IT_MYSQL_PORT"), mysqlPassword: get("CLOUDDECK_IT_MYSQL_PASSWORD"),
		keyV1: get("CLOUDDECK_IT_KEY_V1"), keyV2: get("CLOUDDECK_IT_KEY_V2"),
	}
	// The suite only ever talks to loopback, so it cannot reach shared infrastructure.
	endpoint, err := url.Parse(env.s3Endpoint)
	if err != nil || endpoint.Hostname() != "127.0.0.1" {
		t.Fatal("CLOUDDECK_IT_S3_ENDPOINT must point at 127.0.0.1")
	}
	return env
}

// useKeys configures the agent keyring: the active version plus any historical keys.
func useKeys(t *testing.T, active uint32, ring map[uint32]string) {
	t.Helper()
	t.Setenv("CLOUDDECK_BACKUP_ENCRYPTION_KEY_VERSION", strconv.FormatUint(uint64(active), 10))
	t.Setenv("CLOUDDECK_BACKUP_ENCRYPTION_KEY", ring[active])
	for _, version := range []uint32{1, 2} {
		name := "CLOUDDECK_BACKUP_ENCRYPTION_KEY_V" + strconv.FormatUint(uint64(version), 10)
		if version == active {
			t.Setenv(name, "")
			continue
		}
		t.Setenv(name, ring[version])
	}
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buffer)
}

func newBackupID(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	h := hex.EncodeToString(raw)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// deterministicBytes expands a seed into reproducible, incompressible test data.
func deterministicBytes(seed string, size int) []byte {
	out := make([]byte, 0, size+sha256.Size)
	for counter := 0; len(out) < size; counter++ {
		sum := sha256.Sum256([]byte(seed + ":" + strconv.Itoa(counter)))
		out = append(out, sum[:]...)
	}
	return out[:size]
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func useStaging(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLOUDDECK_BACKUP_DIR", dir)
	return dir
}

func requireOnlyEntries(t *testing.T, dir string, allowed ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	permitted := map[string]bool{}
	for _, name := range allowed {
		permitted[name] = true
	}
	for _, entry := range entries {
		if !permitted[entry.Name()] {
			t.Fatalf("unexpected leftover %q in %s", entry.Name(), dir)
		}
	}
}

func requireNoSecrets(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatal("error message exposes a credential")
		}
	}
}

func requireErrorContaining(t *testing.T, err error, fragment string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got success", fragment)
	}
	if !strings.Contains(err.Error(), fragment) {
		t.Fatalf("expected an error containing %q, got %q", fragment, err.Error())
	}
}

// ---- S3 helpers -------------------------------------------------------------

func (env integrationEnv) s3Config(bucket, prefix string) s3BackupConfig {
	return s3BackupConfig{Endpoint: env.s3Endpoint, Region: "us-east-1", Bucket: bucket, AccessKey: env.s3Access, SecretKey: env.s3Secret, Prefix: prefix}
}

// s3Do sends a SigV4-signed request with the agent's own signer.
func s3Do(t *testing.T, config s3BackupConfig, method, path string, body []byte, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequest(method, strings.TrimRight(config.Endpoint, "/")+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len(body))
	signS3Request(request, config, sha256Hex(body), time.Now(), headers)
	response, err := s3HTTPClient(time.Minute).Do(request)
	if err != nil {
		t.Fatalf("S3 %s %s failed: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, data
}

func objectPath(config s3BackupConfig, key string) string { return "/" + config.Bucket + "/" + key }

func objectStatus(t *testing.T, config s3BackupConfig, key string) int {
	t.Helper()
	status, _, _ := s3Do(t, config, http.MethodHead, objectPath(config, key), nil, nil)
	return status
}

func requireObjectAbsent(t *testing.T, config s3BackupConfig, key string) {
	t.Helper()
	if status := objectStatus(t, config, key); status != http.StatusNotFound {
		t.Fatalf("expected S3 object %s to be absent, HEAD returned HTTP %d", key, status)
	}
}

// newBucket creates a per-test bucket. Deleting it at the end fails when any
// object is left, which is how the suite detects remote leaks.
func newBucket(t *testing.T, env integrationEnv, prefix string) s3BackupConfig {
	t.Helper()
	config := env.s3Config("cd-it-"+randomHex(t, 6), prefix)
	if status, _, body := s3Do(t, config, http.MethodPut, "/"+config.Bucket, nil, nil); status != http.StatusOK {
		t.Fatalf("create bucket returned HTTP %d: %s", status, body)
	}
	t.Cleanup(func() {
		status, _, body := s3Do(t, config, http.MethodDelete, "/"+config.Bucket, nil, nil)
		if status != http.StatusNoContent && status != http.StatusOK {
			t.Errorf("bucket %s was not empty at the end of the test (HTTP %d): %s", config.Bucket, status, body)
		}
	})
	return config
}

func makeDirectorySource(t *testing.T, payloadBytes int) (string, string) {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	marker := "clouddeck-integration-plaintext-" + randomHex(t, 8)
	if err := os.WriteFile(filepath.Join(source, "payload.txt"), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "blob.bin"), deterministicBytes("directory-source", payloadBytes), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDDECK_BACKUP_SOURCE_ROOTS", root)
	return source, marker
}

func readArchiveFile(t *testing.T, archivePath, name string) []byte {
	t.Helper()
	file, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("archive does not contain %s", name)
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == name {
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
}

func metadataHeaders(headers http.Header) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"x-amz-meta-clouddeck-sha256", "x-amz-meta-clouddeck-cipher-sha256", "x-amz-meta-clouddeck-encryption", "x-amz-meta-clouddeck-key-version"} {
		out[name] = headers.Get(name)
	}
	return out
}

// ---- S3 scenarios -----------------------------------------------------------

func TestIntegrationS3EncryptedRoundTrip(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/roundtrip")
	source, marker := makeDirectorySource(t, 512*1024)
	id := newBackupID(t)

	result, err := executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &config})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Verified || result.Encryption == nil || result.Encryption.KeyVersion != 1 {
		t.Fatalf("backup was not reported as verified and encrypted: %+v", result)
	}
	if result.StorageKey != "it/roundtrip/"+id+".tar.gz" {
		t.Fatalf("unexpected storage key %q", result.StorageKey)
	}
	requireOnlyEntries(t, staging)

	status, headers, _ := s3Do(t, config, http.MethodHead, objectPath(config, result.StorageKey), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("HEAD returned HTTP %d", status)
	}
	meta := metadataHeaders(headers)
	if meta["x-amz-meta-clouddeck-sha256"] != result.SHA256 || meta["x-amz-meta-clouddeck-cipher-sha256"] != result.Encryption.CipherSHA256 ||
		meta["x-amz-meta-clouddeck-encryption"] != "aes-256-gcm-chunked-v2" || meta["x-amz-meta-clouddeck-key-version"] != "1" {
		t.Fatalf("stored metadata does not match the verified result: %v", meta)
	}

	status, _, ciphertext := s3Do(t, config, http.MethodGet, objectPath(config, result.StorageKey), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET returned HTTP %d", status)
	}
	if int64(len(ciphertext)) != result.SizeBytes || sha256Hex(ciphertext) != result.Encryption.CipherSHA256 {
		t.Fatal("stored ciphertext does not match the reported size and cipher checksum")
	}
	if !bytes.HasPrefix(ciphertext, backupEncryptionMagicV2) || bytes.Contains(ciphertext, []byte(marker)) {
		t.Fatal("stored object is not an encrypted format-2 payload")
	}

	restoreDir := t.TempDir()
	destination := filepath.Join(restoreDir, "restored.tar.gz")
	if err := downloadS3Backup(context.Background(), config, result.StorageKey, destination, result.SHA256); err != nil {
		t.Fatal(err)
	}
	requireOnlyEntries(t, restoreDir, "restored.tar.gz")
	restored, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if sha256Hex(restored) != result.SHA256 {
		t.Fatal("recovered plaintext archive checksum differs")
	}
	if string(readArchiveFile(t, destination, "data/payload.txt")) != marker {
		t.Fatal("recovered archive content differs")
	}
	if !bytes.Equal(readArchiveFile(t, destination, "data/nested/blob.bin"), deterministicBytes("directory-source", 512*1024)) {
		t.Fatal("recovered binary content differs")
	}

	// The bucket-empty check in newBucket is only meaningful if the server
	// refuses to delete a bucket that still holds objects.
	if status, _, _ := s3Do(t, config, http.MethodDelete, "/"+config.Bucket, nil, nil); status < 400 {
		t.Fatalf("S3 server deleted a non-empty bucket (HTTP %d); leak detection would be meaningless", status)
	}
	if err := deleteS3Backup(context.Background(), config, result.StorageKey); err != nil {
		t.Fatal(err)
	}
	requireObjectAbsent(t, config, result.StorageKey)
}

func TestIntegrationS3WrongCredentials(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/credentials")
	source, _ := makeDirectorySource(t, 64*1024)
	wrongSecret := config
	wrongSecret.SecretKey = "synthetic-wrong-secret-" + randomHex(t, 8)
	unknownKey := config
	unknownKey.AccessKey = "GKUNKNOWN" + randomHex(t, 6)

	for name, bad := range map[string]s3BackupConfig{"wrong secret": wrongSecret, "unknown access key": unknownKey} {
		t.Run("upload/"+name, func(t *testing.T) {
			id := newBackupID(t)
			_, err := executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &bad})
			requireErrorContaining(t, err, "HTTP 403")
			requireNoSecrets(t, err, bad.SecretKey, env.s3Secret)
			requireOnlyEntries(t, staging)
			requireObjectAbsent(t, config, "it/credentials/"+id+".tar.gz")
		})
	}

	id := newBackupID(t)
	result, err := executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &config})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("download", func(t *testing.T) {
		dir := t.TempDir()
		err := downloadS3Backup(context.Background(), wrongSecret, result.StorageKey, filepath.Join(dir, "restore.tar.gz"), result.SHA256)
		requireErrorContaining(t, err, "HTTP 403")
		requireNoSecrets(t, err, wrongSecret.SecretKey, env.s3Secret)
		requireOnlyEntries(t, dir)
		requireOnlyEntries(t, staging)
	})
	t.Run("delete", func(t *testing.T) {
		err := deleteS3Backup(context.Background(), wrongSecret, result.StorageKey)
		requireErrorContaining(t, err, "HTTP 403")
		if status := objectStatus(t, config, result.StorageKey); status != http.StatusOK {
			t.Fatalf("rejected delete still removed the object (HTTP %d)", status)
		}
	})
	if err := deleteS3Backup(context.Background(), config, result.StorageKey); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationS3MissingObject(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/missing")
	dir := t.TempDir()
	err := downloadS3Backup(context.Background(), config, "it/missing/"+newBackupID(t)+".tar.gz", filepath.Join(dir, "restore.tar.gz"), strings.Repeat("a", 64))
	requireErrorContaining(t, err, "HTTP 404")
	requireOnlyEntries(t, dir)
	requireOnlyEntries(t, staging)
}

func TestIntegrationS3CorruptedCiphertextIsRejected(t *testing.T) {
	env := requireIntegrationEnv(t)
	useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/corruption")
	source, _ := makeDirectorySource(t, 3*1024*1024)
	result, err := executeBackup(context.Background(), backupExecutePayload{BackupID: newBackupID(t), Kind: "directory", Source: source, TargetType: "s3", S3: &config})
	if err != nil {
		t.Fatal(err)
	}
	_, headers, original := s3Do(t, config, http.MethodGet, objectPath(config, result.StorageKey), nil, nil)
	meta := metadataHeaders(headers)

	flipped := bytes.Clone(original)
	flipped[len(flipped)/2] ^= 0x01
	cases := []struct {
		name     string
		body     []byte
		meta     func(map[string]string)
		expected string
	}{
		{"flipped byte with original metadata", flipped, func(map[string]string) {}, "cipher checksum mismatch"},
		{"flipped byte with recomputed cipher checksum", flipped, func(m map[string]string) { m["x-amz-meta-clouddeck-cipher-sha256"] = sha256Hex(flipped) }, ""},
		{"truncated ciphertext with recomputed cipher checksum", original[:len(original)-100], func(m map[string]string) {
			m["x-amz-meta-clouddeck-cipher-sha256"] = sha256Hex(original[:len(original)-100])
		}, ""},
		{"plaintext checksum metadata mismatch", original, func(m map[string]string) { m["x-amz-meta-clouddeck-sha256"] = strings.Repeat("f", 64) }, "checksum metadata mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			for key, value := range meta {
				headers[key] = value
			}
			tc.meta(headers)
			if status, _, body := s3Do(t, config, http.MethodPut, objectPath(config, result.StorageKey), tc.body, headers); status != http.StatusOK {
				t.Fatalf("tampering PUT returned HTTP %d: %s", status, body)
			}
			dir := t.TempDir()
			err := downloadS3Backup(context.Background(), config, result.StorageKey, filepath.Join(dir, "restore.tar.gz"), result.SHA256)
			if err == nil {
				t.Fatal("tampered backup was accepted")
			}
			if tc.expected != "" && !strings.Contains(err.Error(), tc.expected) {
				t.Fatalf("expected %q, got %q", tc.expected, err.Error())
			}
			requireOnlyEntries(t, dir)
		})
	}
	if err := deleteS3Backup(context.Background(), config, result.StorageKey); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationS3KeyRotation(t *testing.T) {
	env := requireIntegrationEnv(t)
	useStaging(t)
	config := newBucket(t, env, "it/rotation")
	source, _ := makeDirectorySource(t, 128*1024)

	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	before, err := executeBackup(context.Background(), backupExecutePayload{BackupID: newBackupID(t), Kind: "directory", Source: source, TargetType: "s3", S3: &config})
	if err != nil {
		t.Fatal(err)
	}

	download := func(key, sha string) error {
		dir := t.TempDir()
		err := downloadS3Backup(context.Background(), config, key, filepath.Join(dir, "restore.tar.gz"), sha)
		if err != nil {
			requireOnlyEntries(t, dir)
		}
		return err
	}

	useKeys(t, 2, map[uint32]string{1: env.keyV1, 2: env.keyV2})
	if err := download(before.StorageKey, before.SHA256); err != nil {
		t.Fatalf("historical key version 1 could not recover its backup after rotation: %v", err)
	}
	after, err := executeBackup(context.Background(), backupExecutePayload{BackupID: newBackupID(t), Kind: "directory", Source: source, TargetType: "s3", S3: &config})
	if err != nil {
		t.Fatal(err)
	}
	if after.Encryption.KeyVersion != 2 {
		t.Fatalf("new backup used key version %d after rotation", after.Encryption.KeyVersion)
	}
	_, headers, _ := s3Do(t, config, http.MethodHead, objectPath(config, after.StorageKey), nil, nil)
	if headers.Get("x-amz-meta-clouddeck-key-version") != "2" {
		t.Fatal("rotated backup does not record key version 2")
	}
	if err := download(after.StorageKey, after.SHA256); err != nil {
		t.Fatal(err)
	}

	useKeys(t, 2, map[uint32]string{2: env.keyV2})
	requireErrorContaining(t, download(before.StorageKey, before.SHA256), "requires key version 1")

	useKeys(t, 2, map[uint32]string{1: env.keyV2, 2: env.keyV2})
	if err := download(before.StorageKey, before.SHA256); err == nil {
		t.Fatal("a wrong historical key decrypted the backup")
	}

	for _, key := range []string{before.StorageKey, after.StorageKey} {
		if err := deleteS3Backup(context.Background(), config, key); err != nil {
			t.Fatal(err)
		}
	}
}

// startCuttingProxy forwards TCP to upstream but drops the connection once
// limit request bytes have passed, simulating a network failure mid-upload.
func startCuttingProxy(t *testing.T, upstream string, limit int64) (string, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var forwarded atomic.Int64
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				server, err := net.Dial("tcp", upstream)
				if err != nil {
					return
				}
				defer server.Close()
				go func() { _, _ = io.Copy(client, server) }()
				copied, _ := io.CopyN(server, client, limit)
				forwarded.Add(copied)
			}(client)
		}
	}()
	return "http://" + listener.Addr().String(), &forwarded
}

func TestIntegrationS3InterruptedUploadLeavesNothing(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/interrupted")
	source, _ := makeDirectorySource(t, 4*1024*1024)
	upstream, err := url.Parse(env.s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, forwarded := startCuttingProxy(t, upstream.Host, 1024*1024)
	viaProxy := config
	viaProxy.Endpoint = proxyURL
	id := newBackupID(t)

	_, err = executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &viaProxy})
	if err == nil {
		t.Fatal("interrupted upload reported success")
	}
	if forwarded.Load() < 1024*1024 {
		t.Fatalf("upload was not interrupted mid-body (forwarded %d bytes)", forwarded.Load())
	}
	requireOnlyEntries(t, staging)
	requireObjectAbsent(t, config, "it/interrupted/"+id+".tar.gz")
	t.Logf("interrupted upload error: %v", err)
}

func TestIntegrationS3RedirectIsNotFollowed(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/redirect")
	source, _ := makeDirectorySource(t, 64*1024)
	var hits atomic.Int32
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, env.s3Endpoint+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	redirected := config
	redirected.Endpoint = redirector.URL
	id := newBackupID(t)

	_, err := executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &redirected})
	requireErrorContaining(t, err, "HTTP 307")
	if hits.Load() == 0 {
		t.Fatal("redirecting endpoint was never contacted")
	}
	requireOnlyEntries(t, staging)
	requireObjectAbsent(t, config, "it/redirect/"+id+".tar.gz")

	dir := t.TempDir()
	err = downloadS3Backup(context.Background(), redirected, "it/redirect/"+id+".tar.gz", filepath.Join(dir, "restore.tar.gz"), strings.Repeat("a", 64))
	requireErrorContaining(t, err, "HTTP 307")
	requireOnlyEntries(t, dir)
}

// A PUT that the store accepts but that then fails HEAD verification must not
// leave an orphaned object that the control plane does not know about.
func TestIntegrationS3VerificationFailureRemovesUploadedObject(t *testing.T) {
	env := requireIntegrationEnv(t)
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	config := newBucket(t, env, "it/verification")
	source, _ := makeDirectorySource(t, 64*1024)
	target, err := url.Parse(env.s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.Method == http.MethodHead {
			response.Header.Set("x-amz-meta-clouddeck-key-version", "99")
		}
		return nil
	}
	var puts, deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			puts.Add(1)
		case http.MethodDelete:
			deletes.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	tampering := config
	tampering.Endpoint = server.URL
	id := newBackupID(t)

	_, err = executeBackup(context.Background(), backupExecutePayload{BackupID: id, Kind: "directory", Source: source, TargetType: "s3", S3: &tampering})
	requireErrorContaining(t, err, "key version mismatch")
	if puts.Load() != 1 || deletes.Load() != 1 {
		t.Fatalf("expected one upload and one cleanup delete, saw %d PUT and %d DELETE", puts.Load(), deletes.Load())
	}
	requireOnlyEntries(t, staging)
	requireObjectAbsent(t, config, "it/verification/"+id+".tar.gz")
}

func TestIntegrationS3DeletionIsScopedToPrefix(t *testing.T) {
	env := requireIntegrationEnv(t)
	useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	tenantA := newBucket(t, env, "tenant-a/app")
	tenantB := tenantA
	tenantB.Prefix = "tenant-b/app"
	source, _ := makeDirectorySource(t, 32*1024)
	a, err := executeBackup(context.Background(), backupExecutePayload{BackupID: newBackupID(t), Kind: "directory", Source: source, TargetType: "s3", S3: &tenantA})
	if err != nil {
		t.Fatal(err)
	}
	b, err := executeBackup(context.Background(), backupExecutePayload{BackupID: newBackupID(t), Kind: "directory", Source: source, TargetType: "s3", S3: &tenantB})
	if err != nil {
		t.Fatal(err)
	}

	requireErrorContaining(t, deleteS3Backup(context.Background(), tenantA, b.StorageKey), "outside configured prefix")
	traversal := "tenant-a/app/../../" + b.StorageKey
	if err := deleteS3Backup(context.Background(), tenantA, traversal); err == nil {
		t.Fatal("path traversal delete was accepted")
	}
	if status := objectStatus(t, tenantB, b.StorageKey); status != http.StatusOK {
		t.Fatalf("out-of-scope object was removed (HTTP %d)", status)
	}

	if err := deleteS3Backup(context.Background(), tenantA, a.StorageKey); err != nil {
		t.Fatal(err)
	}
	requireObjectAbsent(t, tenantA, a.StorageKey)
	if status := objectStatus(t, tenantB, b.StorageKey); status != http.StatusOK {
		t.Fatalf("scoped delete affected another prefix (HTTP %d)", status)
	}
	if err := deleteS3Backup(context.Background(), tenantB, b.StorageKey); err != nil {
		t.Fatal(err)
	}
}

// ---- Database scenarios -----------------------------------------------------

const (
	sourceDatabase  = "clouddeck_it_source"
	siblingDatabase = "clouddeck_it_sibling"
	databaseUser    = "clouddeck_it"
)

type databaseHarness struct {
	kind        string
	port        int
	password    string
	credentials string
	// restoreLockTable is replayed late by the restore tool, so holding a lock
	// on it interrupts a restore after earlier statements already ran.
	restoreLockTable string
}

func newDatabaseHarness(t *testing.T, env integrationEnv, kind string) databaseHarness {
	t.Helper()
	dir := t.TempDir()
	h := databaseHarness{kind: kind}
	var content string
	if kind == "postgres" {
		h.port, h.password, h.restoreLockTable = env.pgPort, env.pgPassword, "recovery_audit"
		h.credentials = filepath.Join(dir, ".pgpass")
		content = "127.0.0.1:" + strconv.Itoa(h.port) + ":*:" + databaseUser + ":" + pgpassEscape(h.password) + "\n"
	} else {
		h.port, h.password, h.restoreLockTable = env.mysqlPort, env.mysqlPassword, "recovery_ledger"
		h.credentials = filepath.Join(dir, "client.cnf")
		content = "[client]\npassword=\"" + mysqlOptionEscape(h.password) + "\"\n"
	}
	if err := writeCredentialFile(h.credentials, content); err != nil {
		t.Fatal(err)
	}
	return h
}

// sslMode is "require" for MySQL: 8.4's default caching_sha2_password
// authentication refuses unencrypted connections without RSA key exchange,
// so the agent's "disable" mode cannot authenticate such accounts.
func (h databaseHarness) sslMode() string {
	if h.kind == "mysql" {
		return "require"
	}
	return "disable"
}

func (h databaseHarness) config(password string) *databaseBackupConfig {
	return &databaseBackupConfig{Host: "127.0.0.1", Port: h.port, Username: databaseUser, Password: password, SSLMode: h.sslMode()}
}

func toolPath(envName, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
		return value
	}
	return fallback
}

// client returns a psql/mysql process whose password comes from a 0600 file.
func (h databaseHarness) client(database string, extra ...string) *exec.Cmd {
	if h.kind == "postgres" {
		args := append([]string{"-X", "-q", "-h", "127.0.0.1", "-p", strconv.Itoa(h.port), "-U", databaseUser, "-d", database, "-At", "-v", "ON_ERROR_STOP=1"}, extra...)
		command := exec.Command(toolPath("CLOUDDECK_IT_PSQL_BIN", "/usr/bin/psql"), args...)
		command.Env = commandEnvironment("PGPASSFILE="+h.credentials, "PGSSLMODE=disable")
		return command
	}
	args := append([]string{"--defaults-extra-file=" + h.credentials, "-h127.0.0.1", "-P" + strconv.Itoa(h.port), "-u" + databaseUser, "--ssl-mode=REQUIRED", "-N", "-B", "--unbuffered", "--database=" + database}, extra...)
	command := exec.Command(toolPath("CLOUDDECK_MYSQL_BIN", "/usr/bin/mysql"), args...)
	command.Env = commandEnvironment()
	return command
}

func (h databaseHarness) exec(t *testing.T, database, sql string) string {
	t.Helper()
	flag := "-c"
	if h.kind == "mysql" {
		flag = "-e"
	}
	var stderr bytes.Buffer
	command := h.client(database, flag, sql)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("%s query failed: %v: %s", h.kind, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(output))
}

func (h databaseHarness) seed(t *testing.T, database, label string, rows, ledger int) {
	t.Helper()
	if h.kind == "postgres" {
		h.exec(t, database, fmt.Sprintf(`
DROP TABLE IF EXISTS recovery_ledger, recovery_fixture, recovery_audit;
CREATE TABLE recovery_audit(note text NOT NULL);
INSERT INTO recovery_audit SELECT '%[1]s-audit-'||i FROM generate_series(1,25) i;
CREATE TABLE recovery_fixture(id integer PRIMARY KEY, label text NOT NULL, amount numeric(12,2) NOT NULL, payload bytea NOT NULL);
INSERT INTO recovery_fixture SELECT i, '%[1]s-'||i, ((i*37) %% 100000)/100.0, decode(md5('%[1]s-seed-'||i),'hex') FROM generate_series(1,%[2]d) i;
CREATE TABLE recovery_ledger(id integer PRIMARY KEY, fixture_id integer NOT NULL REFERENCES recovery_fixture(id), note text NOT NULL);
INSERT INTO recovery_ledger SELECT i, (i %% %[2]d)+1, '%[1]s-entry-'||i FROM generate_series(1,%[3]d) i;`, label, rows, ledger))
		return
	}
	h.exec(t, database, fmt.Sprintf(`
SET SESSION cte_max_recursion_depth = 100000;
DROP TABLE IF EXISTS recovery_ledger, recovery_fixture, recovery_audit;
CREATE TABLE recovery_audit(note VARCHAR(64) NOT NULL) ENGINE=InnoDB;
INSERT INTO recovery_audit WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<25) SELECT CONCAT('%[1]s-audit-',i) FROM seq;
CREATE TABLE recovery_fixture(id INT PRIMARY KEY, label VARCHAR(64) NOT NULL, amount DECIMAL(12,2) NOT NULL, payload VARBINARY(16) NOT NULL) ENGINE=InnoDB;
INSERT INTO recovery_fixture WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<%[2]d) SELECT i, CONCAT('%[1]s-',i), ((i*37) %% 100000)/100.0, UNHEX(MD5(CONCAT('%[1]s-seed-',i))) FROM seq;
CREATE TABLE recovery_ledger(id INT PRIMARY KEY, fixture_id INT NOT NULL, note VARCHAR(64) NOT NULL, FOREIGN KEY (fixture_id) REFERENCES recovery_fixture(id)) ENGINE=InnoDB;
INSERT INTO recovery_ledger WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<%[3]d) SELECT i, (i %% %[2]d)+1, CONCAT('%[1]s-entry-',i) FROM seq;`, label, rows, ledger))
}

// fingerprint returns per-table row counts and content hashes.
func (h databaseHarness) fingerprint(t *testing.T, database string) string {
	t.Helper()
	if h.kind == "postgres" {
		return h.exec(t, database, `SELECT concat_ws(':',
 (SELECT count(*) FROM recovery_audit), (SELECT md5(coalesce(string_agg(note, ',' ORDER BY note),'')) FROM recovery_audit),
 (SELECT count(*) FROM recovery_fixture), (SELECT md5(coalesce(string_agg(concat_ws('|',id,label,amount,encode(payload,'hex')), ',' ORDER BY id),'')) FROM recovery_fixture),
 (SELECT count(*) FROM recovery_ledger), (SELECT md5(coalesce(string_agg(concat_ws('|',id,fixture_id,note), ',' ORDER BY id),'')) FROM recovery_ledger))`)
	}
	return h.exec(t, database, `SET SESSION group_concat_max_len = 67108864;
SELECT CONCAT_WS(':',
 (SELECT COUNT(*) FROM recovery_audit), (SELECT MD5(COALESCE(GROUP_CONCAT(note ORDER BY note SEPARATOR ','),'')) FROM recovery_audit),
 (SELECT COUNT(*) FROM recovery_fixture), (SELECT MD5(COALESCE(GROUP_CONCAT(CONCAT_WS('|',id,label,amount,HEX(payload)) ORDER BY id SEPARATOR ','),'')) FROM recovery_fixture),
 (SELECT COUNT(*) FROM recovery_ledger), (SELECT MD5(COALESCE(GROUP_CONCAT(CONCAT_WS('|',id,fixture_id,note) ORDER BY id SEPARATOR ','),'')) FROM recovery_ledger));`)
}

// tables lists the fixture tables that exist, so partial restores are visible.
func (h databaseHarness) tables(t *testing.T, database string) string {
	t.Helper()
	if h.kind == "postgres" {
		return h.exec(t, database, `SELECT coalesce(string_agg(tablename, ',' ORDER BY tablename),'') FROM pg_tables WHERE schemaname='public'`)
	}
	return h.exec(t, database, `SELECT COALESCE(GROUP_CONCAT(table_name ORDER BY table_name SEPARATOR ','),'') FROM information_schema.tables WHERE table_schema=DATABASE()`)
}

func (h databaseHarness) mutate(t *testing.T, database string) {
	t.Helper()
	h.exec(t, database, `UPDATE recovery_fixture SET label='mutated' WHERE id<=10;
DELETE FROM recovery_ledger WHERE id>100;
INSERT INTO recovery_audit VALUES ('mutated-audit');`)
}

// lockSession holds a table lock in a separate client session until released.
type lockSession struct {
	command *exec.Cmd
	stdin   io.WriteCloser
	release string
}

func (h databaseHarness) lock(t *testing.T, database, table string) *lockSession {
	t.Helper()
	acquire := "BEGIN;\nLOCK TABLE " + table + " IN ACCESS EXCLUSIVE MODE;\nSELECT 'locked';\n"
	release := "ROLLBACK;\n"
	if h.kind == "mysql" {
		acquire = "LOCK TABLES " + table + " WRITE;\nSELECT 'locked';\n"
		release = "UNLOCK TABLES;\n"
	}
	command := h.client(database)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, acquire); err != nil {
		t.Fatal(err)
	}
	locked := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "locked" {
				locked <- true
				_, _ = io.Copy(io.Discard, stdout)
				return
			}
		}
		locked <- false
	}()
	select {
	case ok := <-locked:
		if !ok {
			t.Fatal("lock session ended before acquiring its lock")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("lock session did not acquire its lock")
	}
	session := &lockSession{command: command, stdin: stdin, release: release}
	t.Cleanup(func() { session.Release(t) })
	return session
}

func (s *lockSession) Release(t *testing.T) {
	t.Helper()
	if s.stdin == nil {
		return
	}
	_, _ = io.WriteString(s.stdin, s.release)
	_ = s.stdin.Close()
	s.stdin = nil
	_ = s.command.Wait()
}

// waitForIdle waits until no other session of the test role is connected, so
// that a killed client's server-side work has finished before assertions.
func (h databaseHarness) waitForIdle(t *testing.T, database string) {
	t.Helper()
	query := `SELECT count(*) FROM pg_stat_activity WHERE usename='` + databaseUser + `' AND pid<>pg_backend_pid()`
	if h.kind == "mysql" {
		query = `SELECT COUNT(*) FROM information_schema.processlist WHERE user='` + databaseUser + `' AND id<>CONNECTION_ID()`
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if h.exec(t, database, query) == "0" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("database sessions from an interrupted operation did not finish")
}

func writeTarGz(t *testing.T, path string, entries map[string][]byte) string {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "dump/", Mode: 0700, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return sha256Hex(buffer.Bytes())
}

func TestIntegrationPostgresRecovery(t *testing.T) {
	env := requireIntegrationEnv(t)
	runDatabaseRecovery(t, env, newDatabaseHarness(t, env, "postgres"))
}

func TestIntegrationMySQLRecovery(t *testing.T) {
	env := requireIntegrationEnv(t)
	runDatabaseRecovery(t, env, newDatabaseHarness(t, env, "mysql"))
}

func runDatabaseRecovery(t *testing.T, env integrationEnv, h databaseHarness) {
	staging := useStaging(t)
	useKeys(t, 1, map[uint32]string{1: env.keyV1})
	bucket := newBucket(t, env, "it/"+h.kind)
	good := h.config(h.password)
	wrong := h.config("synthetic-wrong-password-" + randomHex(t, 6))
	secrets := []string{h.password, wrong.Password, env.s3Secret, env.keyV1, env.keyV2}

	const rows, ledger = 5000, 1500
	h.seed(t, sourceDatabase, "source", rows, ledger)
	h.seed(t, siblingDatabase, "sibling", 50, 20)
	want := h.fingerprint(t, sourceDatabase)
	sibling := h.fingerprint(t, siblingDatabase)
	requireSiblingUntouched := func(t *testing.T) {
		t.Helper()
		if got := h.fingerprint(t, siblingDatabase); got != sibling {
			t.Fatalf("restore touched a database other than its target: %s != %s", got, sibling)
		}
	}
	requireSource := func(t *testing.T, expected, label string) {
		t.Helper()
		if got := h.fingerprint(t, sourceDatabase); got != expected {
			t.Fatalf("%s: source database is %s, expected %s", label, got, expected)
		}
	}
	backup := func(ctx context.Context, id, target string, config *databaseBackupConfig) (backupExecutionResult, error) {
		payload := backupExecutePayload{BackupID: id, Kind: h.kind, Source: sourceDatabase, TargetType: target, Database: config}
		if target == "s3" {
			payload.S3 = &bucket
		}
		return executeBackup(ctx, payload)
	}

	t.Run("backup with wrong credentials fails without leftovers", func(t *testing.T) {
		id := newBackupID(t)
		_, err := backup(context.Background(), id, "s3", wrong)
		requireErrorContaining(t, err, "database dump command failed")
		requireNoSecrets(t, err, secrets...)
		requireOnlyEntries(t, staging)
		requireObjectAbsent(t, bucket, "it/"+h.kind+"/"+id+".tar.gz")
	})

	t.Run("interrupted backup fails without leftovers", func(t *testing.T) {
		session := h.lock(t, sourceDatabase, "recovery_fixture")
		id := newBackupID(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := backup(ctx, id, "s3", good)
		cancel()
		session.Release(t)
		requireErrorContaining(t, err, "timed out or was cancelled")
		h.waitForIdle(t, sourceDatabase)
		requireOnlyEntries(t, staging)
		requireObjectAbsent(t, bucket, "it/"+h.kind+"/"+id+".tar.gz")
		requireSource(t, want, "interrupted backup")
	})

	start := time.Now()
	remote, err := backup(context.Background(), newBackupID(t), "s3", good)
	if err != nil {
		t.Fatal(err)
	}
	remoteDuration := time.Since(start)
	localID := newBackupID(t)
	local, err := backup(context.Background(), localID, "local", good)
	if err != nil {
		t.Fatal(err)
	}
	localKey := localID + ".tar.gz"
	requireOnlyEntries(t, staging, localKey)
	if !remote.Verified || remote.Encryption == nil || remote.Encryption.KeyVersion != 1 || !local.Verified || local.Encryption == nil {
		t.Fatal("database backups were not reported as verified and encrypted")
	}
	stored, err := os.ReadFile(filepath.Join(staging, localKey))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(stored, backupEncryptionMagicV2) || bytes.Contains(stored, []byte("source-entry-")) {
		t.Fatal("local database backup is not encrypted at rest")
	}

	h.mutate(t, sourceDatabase)
	current := h.fingerprint(t, sourceDatabase)
	if current == want {
		t.Fatal("mutation did not change the source database")
	}
	restorePayload := func(target string, config *databaseBackupConfig) databaseRestorePayload {
		if target == "s3" {
			return databaseRestorePayload{BackupID: filepath.Base(strings.TrimSuffix(remote.StorageKey, ".tar.gz")), Kind: h.kind, DatabaseName: sourceDatabase, TargetType: "s3", StorageKey: remote.StorageKey, ExpectedSHA256: remote.SHA256, Database: config, S3: &bucket}
		}
		return databaseRestorePayload{BackupID: localID, Kind: h.kind, DatabaseName: sourceDatabase, TargetType: "local", StorageKey: localKey, ExpectedSHA256: local.SHA256, Database: config}
	}

	t.Run("restore with wrong credentials leaves the target unchanged", func(t *testing.T) {
		for _, target := range []string{"s3", "local"} {
			err := restoreDatabase(context.Background(), restorePayload(target, wrong))
			requireErrorContaining(t, err, "restore command failed")
			requireNoSecrets(t, err, secrets...)
			requireSource(t, current, target+" wrong-credential restore")
		}
		requireOnlyEntries(t, staging, localKey)
	})

	t.Run("checksum mismatch is refused before the database is touched", func(t *testing.T) {
		for _, target := range []string{"s3", "local"} {
			payload := restorePayload(target, good)
			payload.ExpectedSHA256 = strings.Repeat("0", 64)
			requireErrorContaining(t, restoreDatabase(context.Background(), payload), "checksum")
			requireSource(t, current, target+" checksum mismatch")
		}
		requireOnlyEntries(t, staging, localKey)
	})

	t.Run("invalid archives are refused", func(t *testing.T) {
		dumpName := "dump/database.dump"
		if h.kind == "mysql" {
			dumpName = "dump/database.sql"
		}
		cases := map[string]func(path string) string{
			"not an archive": func(path string) string {
				data := deterministicBytes("garbage", 4096)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				return sha256Hex(data)
			},
			"path traversal entry": func(path string) string {
				return writeTarGz(t, path, map[string][]byte{"../escape.sql": []byte("DROP TABLE recovery_fixture;")})
			},
			"unexpected extra entry": func(path string) string {
				return writeTarGz(t, path, map[string][]byte{dumpName: []byte("SELECT 1;"), "dump/extra.sql": []byte("SELECT 1;")})
			},
			"corrupt dump content": func(path string) string {
				return writeTarGz(t, path, map[string][]byte{dumpName: []byte("this is not a database dump\n")})
			},
		}
		for name, build := range cases {
			t.Run(name, func(t *testing.T) {
				id := newBackupID(t)
				path := filepath.Join(staging, id+".tar.gz")
				sha := build(path)
				defer os.Remove(path)
				err := restoreDatabase(context.Background(), databaseRestorePayload{BackupID: id, Kind: h.kind, DatabaseName: sourceDatabase, TargetType: "local", StorageKey: id + ".tar.gz", ExpectedSHA256: sha, Database: good})
				if err == nil {
					t.Fatal("invalid archive was restored")
				}
				requireNoSecrets(t, err, secrets...)
				requireSource(t, current, name)
				requireOnlyEntries(t, staging, localKey, id+".tar.gz")
				if _, statErr := os.Stat(filepath.Join(filepath.Dir(staging), "escape.sql")); statErr == nil {
					t.Fatal("archive entry escaped the staging directory")
				}
			})
		}
	})

	t.Run("historical key missing from the keyring is refused", func(t *testing.T) {
		useKeys(t, 2, map[uint32]string{2: env.keyV2})
		for _, target := range []string{"s3", "local"} {
			err := restoreDatabase(context.Background(), restorePayload(target, good))
			if err == nil {
				t.Fatalf("%s restore succeeded without key version 1", target)
			}
			requireNoSecrets(t, err, secrets...)
			requireSource(t, current, target+" missing historical key")
		}
		requireOnlyEntries(t, staging, localKey)
	})

	useKeys(t, 2, map[uint32]string{1: env.keyV1, 2: env.keyV2})
	var remoteRestoreDuration time.Duration
	t.Run("S3 restore after key rotation recovers exact content", func(t *testing.T) {
		start := time.Now()
		if err := restoreDatabase(context.Background(), restorePayload("s3", good)); err != nil {
			t.Fatal(err)
		}
		remoteRestoreDuration = time.Since(start)
		requireSource(t, want, "S3 restore")
		h.requireRecoveryPoint(t, current)
		requireSiblingUntouched(t)
		requireOnlyEntries(t, staging, localKey)
	})

	t.Run("interrupted restore is reported as a failure", func(t *testing.T) {
		h.mutate(t, sourceDatabase)
		mutated := h.fingerprint(t, sourceDatabase)
		session := h.lock(t, sourceDatabase, h.restoreLockTable)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		err := restoreDatabase(ctx, restorePayload("local", good))
		cancel()
		session.Release(t)
		requireErrorContaining(t, err, "timed out or was cancelled")
		h.waitForIdle(t, sourceDatabase)
		requireOnlyEntries(t, staging, localKey)
		requireSiblingUntouched(t)
		// PostgreSQL restores in one transaction; MySQL replays into a staging
		// database and activates with one atomic RENAME TABLE. Either way an
		// interrupted restore leaves the target exactly as it was.
		requireSource(t, mutated, "interrupted restore")
		if h.kind == "mysql" {
			if got := h.restoreDatabases(t); got != "" {
				t.Fatalf("interrupted MySQL restore left staging databases: %s", got)
			}
		}
	})

	t.Run("local restore after key rotation recovers exact content", func(t *testing.T) {
		replaced := h.fingerprint(t, sourceDatabase)
		start := time.Now()
		if err := restoreDatabase(context.Background(), restorePayload("local", good)); err != nil {
			t.Fatal(err)
		}
		requireSource(t, want, "local restore")
		h.requireRecoveryPoint(t, replaced)
		requireSiblingUntouched(t)
		requireOnlyEntries(t, staging, localKey)
		t.Logf("%s rows=%d ledger=%d fingerprint=%s s3_backup=%s s3_restore=%s local_restore=%s cipher_bytes=%d plaintext_sha256=%s",
			h.kind, rows, ledger, want, remoteDuration.Round(time.Millisecond), remoteRestoreDuration.Round(time.Millisecond), time.Since(start).Round(time.Millisecond), remote.SizeBytes, remote.SHA256)
	})

	if h.kind == "mysql" {
		t.Run("a dump with triggers is refused without touching the target", func(t *testing.T) {
			useKeys(t, 1, map[uint32]string{1: env.keyV1})
			h.exec(t, sourceDatabase, "CREATE TRIGGER recovery_audit_guard BEFORE INSERT ON recovery_audit FOR EACH ROW SET NEW.note = NEW.note")
			id := newBackupID(t)
			withTrigger, err := backup(context.Background(), id, "local", good)
			h.exec(t, sourceDatabase, "DROP TRIGGER recovery_audit_guard")
			if err != nil {
				t.Fatal(err)
			}
			h.mutate(t, sourceDatabase)
			before := h.fingerprint(t, sourceDatabase)
			err = restoreDatabase(context.Background(), databaseRestorePayload{BackupID: id, Kind: "mysql", DatabaseName: sourceDatabase, TargetType: "local", StorageKey: withTrigger.StorageKey, ExpectedSHA256: withTrigger.SHA256, Database: good})
			requireErrorContaining(t, err, "views, routines, events or triggers")
			requireSource(t, before, "refused trigger restore")
			if got := h.restoreDatabases(t); got != "" {
				t.Fatalf("refused restore left staging databases: %s", got)
			}
			_ = os.Remove(filepath.Join(staging, withTrigger.StorageKey))
		})
	}

	if err := deleteS3Backup(context.Background(), bucket, remote.StorageKey); err != nil {
		t.Fatal(err)
	}
}

// restoreDatabases lists leftover MySQL staged-restore databases.
func (h databaseHarness) restoreDatabases(t *testing.T) string {
	t.Helper()
	return h.exec(t, sourceDatabase, `SELECT COALESCE(GROUP_CONCAT(schema_name ORDER BY schema_name),'') FROM information_schema.schemata WHERE schema_name LIKE 'clouddeck\\_restore\\_%'`)
}

// requireRecoveryPoint checks that a successful MySQL restore kept the replaced
// tables in exactly one clouddeck_restore_<id>_pre database holding the
// pre-restore state, then drops it. PostgreSQL has no recovery point.
func (h databaseHarness) requireRecoveryPoint(t *testing.T, previous string) {
	t.Helper()
	if h.kind != "mysql" {
		return
	}
	names := h.restoreDatabases(t)
	if strings.Contains(names, ",") || !mysqlStagingName.MatchString(names) || !strings.HasSuffix(names, "_pre") {
		t.Fatalf("expected exactly one pre-restore database, found %q", names)
	}
	if got := h.fingerprint(t, names); got != previous {
		t.Fatalf("pre-restore database %s holds %s, expected the replaced state %s", names, got, previous)
	}
	h.exec(t, sourceDatabase, "DROP DATABASE "+quoteMySQLIdentifier(names))
}
