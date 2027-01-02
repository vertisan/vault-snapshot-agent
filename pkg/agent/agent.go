package agent

import (
	"bytes"
	"fmt"
	"time"

	"charm.land/log/v2"

	"github.com/vertisan/vault-snapshot-agent/internal/config"
	"github.com/vertisan/vault-snapshot-agent/internal/logger"
	"github.com/vertisan/vault-snapshot-agent/internal/snapshot"
	"github.com/vertisan/vault-snapshot-agent/internal/storage"
)

// The GCS client retries listing forever, so an outage would keep the process from exiting.
var cleanupTimeout = 2 * time.Minute

func Agent(configPath string) {
	logger.NewLogger()

	log.Debug("Loading configuration ...")

	c, err := config.LoadConfig(configPath)
	if err != nil {
		log.Fatal("Cannot load configuration!", "err", err)
	}

	storageManager, err := storage.NewStorageManager(&c.Storage)
	if err != nil {
		log.Fatal("Cannot initialize Storage Manager!", "err", err)
	}

	log.Info("Snapshot agent running")
	snapshotAgent, err := snapshot.NewSnapshot(c)
	if err != nil {
		log.Fatal("Cannot initialize Snapshot!", "err", err)
	}

	log.Info("Waiting to obtain leadership...")
	if snapshotAgent.IsOnLeader() {
		log.Info("Obtained leadership")

		var raftData bytes.Buffer
		err := snapshotAgent.SnapRaft(&raftData)
		if err != nil {
			log.Fatal("Unable to generate snapshot!", "err", err)
		}

		fileName, saveErr := storageManager.SaveFile(raftData.Bytes())
		if saveErr == nil {
			log.Info("Saved snapshot", "fileName", fileName)
		}

		if c.Storage.Retention > 0 {
			log.Info("Removing old snapshots...")

			if err := cleanup(storageManager, c.Storage.Retention); err != nil {
				log.Error("Cannot clean up storage(s) from older snapshots!", "err", err.Error())
			}
		}

		if saveErr != nil {
			log.Fatal("Snapshot is missing from at least one storage!", "fileName", fileName, "err", saveErr)
		}
	} else {
		log.Info("Snapshot agent is not running on leader node, skipping ...")
	}
}

func cleanup(storageManager *storage.Manager, retention int) error {
	done := make(chan error, 1)
	go func() {
		done <- storageManager.Cleanup(retention)
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(cleanupTimeout):
		return fmt.Errorf("cleanup did not finish within %s", cleanupTimeout)
	}
}
