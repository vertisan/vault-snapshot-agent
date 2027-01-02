//go:build unix

package storage_test

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vertisan/vault-snapshot-agent/internal/storage"
)

const partialWriteDirEnv = "TEST_PARTIAL_WRITE_DIR"

func TestLocalStorageDriver_Write_RemovesPartialFile(t *testing.T) {
	// The file size limit applies to the whole process, so the write runs in a child.
	if dir := os.Getenv(partialWriteDirEnv); dir != "" {
		require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1024, Max: 1024}))

		driver := &storage.LocalStorageDriver{Path: dir}
		_, err := driver.Write("vault-snapshot-20240101120000.snap", make([]byte, 4096))

		require.ErrorIs(t, err, syscall.EFBIG)
		return
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLocalStorageDriver_Write_RemovesPartialFile$")
	cmd.Env = append(os.Environ(), partialWriteDirEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	assert.NoError(t, err, string(output))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
