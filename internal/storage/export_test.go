package storage

func NewManagerWithStorages(storages ...Storage) *Manager {
	return &Manager{storages: storages}
}
