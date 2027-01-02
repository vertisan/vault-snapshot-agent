package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	childConfigEnv         = "TEST_AGENT_CONFIG"
	childCleanupTimeoutEnv = "TEST_AGENT_CLEANUP_TIMEOUT"

	savedMessage  = "Saved snapshot"
	failedMessage = "Failed to save file to storage!"
)

// Agent ends the process on failure, so the tests run it in a child process.
func TestMain(m *testing.M) {
	configPath := os.Getenv(childConfigEnv)
	if configPath == "" {
		os.Exit(m.Run())
	}

	if value := os.Getenv(childCleanupTimeoutEnv); value != "" {
		timeout, err := time.ParseDuration(value)
		if err != nil {
			panic(err)
		}
		cleanupTimeout = timeout
	}

	Agent(configPath)
	os.Exit(0)
}

func TestAgent_AllStoragesSucceed(t *testing.T) {
	t.Parallel()

	gcs := newGCSStub(t, http.StatusOK, http.StatusOK)
	localDir := t.TempDir()

	exitCode, logs := runAgent(t, localDir, gcs)

	assert.Equal(t, 0, exitCode, logs)
	assert.Contains(t, logs, savedMessage)
	assert.NotContains(t, logs, failedMessage)
	assert.EqualValues(t, 1, gcs.uploads.Load())
	assert.Len(t, snapshotNames(t, localDir), 1)
}

func TestAgent_ExitsNonZeroWhenOneStorageFails(t *testing.T) {
	t.Parallel()

	gcs := newGCSStub(t, http.StatusForbidden, http.StatusOK)
	localDir := t.TempDir()
	oldest := seedOldSnapshots(t, localDir)

	exitCode, logs := runAgent(t, localDir, gcs)

	assert.Equal(t, 1, exitCode, logs)
	assert.NotContains(t, logs, savedMessage)
	assert.Regexp(t, failedMessage+".*storage=gcs.*err=", logs)
	assertPruned(t, localDir, oldest)
}

func TestAgent_LocalFailureDoesNotStopOtherStorages(t *testing.T) {
	t.Parallel()

	gcs := newGCSStub(t, http.StatusOK, http.StatusOK)

	exitCode, logs := runAgent(t, filepath.Join(t.TempDir(), "missing"), gcs)

	assert.Equal(t, 1, exitCode, logs)
	assert.NotContains(t, logs, savedMessage)
	assert.Regexp(t, failedMessage+".*storage=local.*err=", logs)
	assert.EqualValues(t, 1, gcs.uploads.Load())
	assert.Positive(t, gcs.lists.Load(), "cleanup must still run")
}

func TestAgent_ExitsNonZeroWhenCleanupHangs(t *testing.T) {
	t.Parallel()

	gcs := newGCSStub(t, http.StatusForbidden, http.StatusServiceUnavailable)
	localDir := t.TempDir()
	oldest := seedOldSnapshots(t, localDir)

	exitCode, logs := runAgent(t, localDir, gcs, childCleanupTimeoutEnv+"=2s")

	assert.Equal(t, 1, exitCode, logs)
	assert.NotContains(t, logs, savedMessage)
	assert.Contains(t, logs, "Cannot clean up storage(s) from older snapshots!")
	assertPruned(t, localDir, oldest)
}

func runAgent(t *testing.T, localDir string, gcs *gcsStub, extraEnv ...string) (int, string) {
	t.Helper()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := fmt.Sprintf(`vault:
  addr: %q
  roleId: role
  secretId: secret
storage:
  retention: 2
  local:
    path: %q
  gcs:
    bucket: bucket
`, newVaultStub(t).URL, localDir)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0600))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0])
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "VAULT_") && !strings.HasPrefix(entry, "GOOGLE_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, childConfigEnv+"="+configPath, "STORAGE_EMULATOR_HOST="+gcs.URL)
	cmd.Env = append(cmd.Env, extraEnv...)

	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "agent did not exit: %s", output)
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
	}

	return cmd.ProcessState.ExitCode(), string(output)
}

func newVaultStub(t *testing.T) *httptest.Server {
	t.Helper()

	snapshot := snapshotArchive(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/approle/login", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"auth":{"client_token":"token","lease_duration":3600}}`)
	})
	mux.HandleFunc("/v1/sys/leader", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ha_enabled":true,"is_self":true}`)
	})
	mux.HandleFunc("/v1/sys/storage/raft/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(snapshot)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// The Vault client rejects archives without a non-empty SHA256SUMS.sealed.
func snapshotArchive(t *testing.T) []byte {
	t.Helper()

	content := []byte("sealed")
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: "SHA256SUMS.sealed", Mode: 0600, Size: int64(len(content))}))
	_, err := tarWriter.Write(content)
	require.NoError(t, err)
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return archive.Bytes()
}

type gcsStub struct {
	*httptest.Server
	uploads atomic.Int32
	lists   atomic.Int32
}

func newGCSStub(t *testing.T, uploadStatus, listStatus int) *gcsStub {
	t.Helper()

	stub := &gcsStub{}
	respond := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/storage/v1/b/bucket/o", func(w http.ResponseWriter, r *http.Request) {
		stub.uploads.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		respond(w, uploadStatus, `{"bucket":"bucket","name":"snapshot"}`)
	})
	mux.HandleFunc("GET /storage/v1/b/bucket/o", func(w http.ResponseWriter, _ *http.Request) {
		stub.lists.Add(1)
		respond(w, listStatus, `{"items":[]}`)
	})

	stub.Server = httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return stub
}

// seedOldSnapshots creates two snapshots and returns the name of the oldest.
func seedOldSnapshots(t *testing.T, dir string) string {
	t.Helper()

	names := []string{"vault-snapshot-20240101120000.snap", "vault-snapshot-20240102120000.snap"}
	for i, name := range names {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
		modTime := time.Now().Add(time.Duration(i-len(names)) * time.Hour)
		require.NoError(t, os.Chtimes(path, modTime, modTime))
	}
	return names[0]
}

// assertPruned expects the new snapshot plus the newer of the two seeded ones.
func assertPruned(t *testing.T, dir, oldest string) {
	t.Helper()

	names := snapshotNames(t, dir)
	assert.Len(t, names, 2)
	assert.NotContains(t, names, oldest)
}

func snapshotNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
