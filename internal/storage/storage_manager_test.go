package storage_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vertisan/vault-snapshot-agent/internal/config"
	"github.com/vertisan/vault-snapshot-agent/internal/storage"
)

func TestNewStorageManager(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("Create manager with local storage", func(t *testing.T) {
		cfg := &config.StorageConfig{
			Local: config.LocalStorageConfig{
				Path: tempDir,
			},
		}

		manager, err := storage.NewStorageManager(cfg)
		assert.NoError(t, err)
		assert.NotNil(t, manager)
	})
}

func TestManager_SaveFile(t *testing.T) {
	tempDir := t.TempDir()
	cfg := &config.StorageConfig{
		Local: config.LocalStorageConfig{
			Path: tempDir,
		},
	}

	manager, err := storage.NewStorageManager(cfg)
	assert.NoError(t, err)

	t.Run("Save file successfully", func(t *testing.T) {
		data := []byte("test snapshot data")
		fileName, err := manager.SaveFile(data)

		assert.NoError(t, err)
		assert.NotEmpty(t, fileName)
		assert.Contains(t, fileName, "vault-snapshot-")
		assert.Contains(t, fileName, ".snap")

		// Verify file was created
		fullPath := filepath.Join(tempDir, fileName)
		content, err := os.ReadFile(fullPath)
		assert.NoError(t, err)
		assert.Equal(t, data, content)
	})
}

type fakeStorage struct {
	name     string
	writeErr error
	files    map[string][]byte
}

func newFakeStorage(name string, writeErr error) *fakeStorage {
	return &fakeStorage{name: name, writeErr: writeErr, files: map[string][]byte{}}
}

func (f *fakeStorage) Name() string { return f.name }

func (f *fakeStorage) Write(fileName string, data []byte) (string, error) {
	if f.writeErr != nil {
		return "", f.writeErr
	}
	f.files[fileName] = data
	return fileName, nil
}

func (f *fakeStorage) Remove(fileName string) error {
	delete(f.files, fileName)
	return nil
}

func (f *fakeStorage) List() ([]storage.FileInfo, error) { return nil, nil }

func TestManager_SaveFile_MultipleStorages(t *testing.T) {
	data := []byte("test snapshot data")
	errFirst := errors.New("disk full")
	errSecond := errors.New("access denied")

	t.Run("All storages succeed", func(t *testing.T) {
		first, second := newFakeStorage("first", nil), newFakeStorage("second", nil)

		fileName, err := storage.NewManagerWithStorages(first, second).SaveFile(data)

		require.NoError(t, err)
		assert.Equal(t, data, first.files[fileName])
		assert.Equal(t, data, second.files[fileName])
	})

	t.Run("One of two storages fails", func(t *testing.T) {
		broken, healthy := newFakeStorage("broken", errFirst), newFakeStorage("healthy", nil)

		fileName, err := storage.NewManagerWithStorages(broken, healthy).SaveFile(data)

		assert.Equal(t, data, healthy.files[fileName])
		require.ErrorIs(t, err, errFirst)
		assert.ErrorContains(t, err, "broken")
		assert.NotContains(t, err.Error(), "healthy")
	})

	t.Run("Both storages fail", func(t *testing.T) {
		first, second := newFakeStorage("first", errFirst), newFakeStorage("second", errSecond)

		_, err := storage.NewManagerWithStorages(first, second).SaveFile(data)

		require.ErrorIs(t, err, errFirst)
		require.ErrorIs(t, err, errSecond)
		assert.ErrorContains(t, err, "first")
		assert.ErrorContains(t, err, "second")
	})

	t.Run("Failure log line contains the error", func(t *testing.T) {
		var logs bytes.Buffer
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		_, _ = storage.NewManagerWithStorages(newFakeStorage("broken", errFirst)).SaveFile(data)

		assert.Contains(t, logs.String(), "Failed to save file to storage!")
		assert.Contains(t, logs.String(), `err="disk full"`)
	})
}

func TestManager_Cleanup(t *testing.T) {
	t.Run("Cleanup with retention policy", func(t *testing.T) {
		tempDir := t.TempDir()
		cfg := &config.StorageConfig{
			Retention: 2,
			Local: config.LocalStorageConfig{
				Path: tempDir,
			},
		}

		manager, err := storage.NewStorageManager(cfg)
		assert.NoError(t, err)

		// Create 5 snapshot files with different timestamps
		files := []string{
			"vault-snapshot-20240101120000.snap",
			"vault-snapshot-20240102120000.snap",
			"vault-snapshot-20240103120000.snap",
			"vault-snapshot-20240104120000.snap",
			"vault-snapshot-20240105120000.snap",
		}

		for i, fileName := range files {
			filePath := filepath.Join(tempDir, fileName)
			err := os.WriteFile(filePath, []byte("test"), 0644)
			assert.NoError(t, err)

			// Set different modification times
			modTime := time.Now().Add(time.Duration(i) * time.Hour)
			err = os.Chtimes(filePath, modTime, modTime)
			assert.NoError(t, err)
		}

		// Run cleanup
		err = manager.Cleanup(cfg.Retention)
		assert.NoError(t, err)

		// Verify only 2 files remain (the most recent ones)
		entries, err := os.ReadDir(tempDir)
		assert.NoError(t, err)
		assert.Len(t, entries, 2)
	})

	t.Run("Cleanup with no old files", func(t *testing.T) {
		tempDir := t.TempDir()
		cfg := &config.StorageConfig{
			Retention: 5,
			Local: config.LocalStorageConfig{
				Path: tempDir,
			},
		}

		manager, err := storage.NewStorageManager(cfg)
		assert.NoError(t, err)

		// Create only 3 files
		for i := 0; i < 3; i++ {
			fileName := filepath.Join(tempDir, "vault-snapshot-2024010"+string(rune('1'+i))+"120000.snap")
			err := os.WriteFile(fileName, []byte("test"), 0644)
			assert.NoError(t, err)
		}

		// Run cleanup
		err = manager.Cleanup(cfg.Retention)
		assert.NoError(t, err)

		// Verify all files remain
		entries, err := os.ReadDir(tempDir)
		assert.NoError(t, err)
		assert.Len(t, entries, 3)
	})

	t.Run("Cleanup with exact retention count", func(t *testing.T) {
		tempDir := t.TempDir()
		cfg := &config.StorageConfig{
			Retention: 3,
			Local: config.LocalStorageConfig{
				Path: tempDir,
			},
		}

		manager, err := storage.NewStorageManager(cfg)
		assert.NoError(t, err)

		// Create exactly 3 files
		for i := 0; i < 3; i++ {
			fileName := filepath.Join(tempDir, "vault-snapshot-2024010"+string(rune('1'+i))+"120000.snap")
			err := os.WriteFile(fileName, []byte("test"), 0644)
			assert.NoError(t, err)
		}

		// Run cleanup
		err = manager.Cleanup(cfg.Retention)
		assert.NoError(t, err)

		// Verify all files remain (exactly at retention count)
		entries, err := os.ReadDir(tempDir)
		assert.NoError(t, err)
		assert.Len(t, entries, 3)
	})
}
