package m7s

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"m7s.live/v5/pkg/storage"
)

type StorageStatus struct {
	DesiredType    string    `json:"desiredType"`
	ActiveType     string    `json:"activeType"`
	Degraded       bool      `json:"degraded"`
	FallbackActive bool      `json:"fallbackActive"`
	LastCheckTime  time.Time `json:"lastCheckTime"`
	LastError      string    `json:"lastError,omitempty"`
}

type storageSnapshot struct {
	backend storage.Storage
	status  StorageStatus
}

type storageRuntime struct {
	snapshot atomic.Pointer[storageSnapshot]
	registry *storage.Registry
}

func (s *Server) activateStorage(backend storage.Storage, status StorageStatus) {
	if s.storageRuntime == nil {
		s.storageRuntime = &storageRuntime{}
	}
	s.storageRuntime.snapshot.Store(&storageSnapshot{backend: backend, status: status})
}

func (s *Server) loadStorageSnapshot() (storage.Storage, StorageStatus) {
	if s.storageRuntime == nil {
		return nil, StorageStatus{}
	}
	snapshot := s.storageRuntime.snapshot.Load()
	if snapshot == nil {
		return nil, StorageStatus{}
	}
	return snapshot.backend, snapshot.status
}

func (s *Server) GetStorage() storage.Storage {
	backend, _ := s.loadStorageSnapshot()
	return backend
}

func (s *Server) GetStorageStatus() StorageStatus {
	_, status := s.loadStorageSnapshot()
	return status
}

func normalizeRecordStorageType(storageType string) string {
	if storageType == "" {
		return string(storage.StorageTypeLocal)
	}
	return storageType
}

func (s *Server) GetStorageForType(storageType string) (storage.Storage, error) {
	normalized := normalizeRecordStorageType(storageType)
	if s.storageRuntime == nil || s.storageRuntime.registry == nil {
		return nil, storage.ErrStorageNotAvailable
	}
	resolved, err := s.storageRuntime.registry.GetOrCreate(normalized)
	if err != nil {
		return nil, fmt.Errorf("resolve record storage %s: %w", normalized, err)
	}
	return resolved, nil
}

const (
	storageUnsupportedBuildSummary  = "configured storage type is unavailable in this build"
	storageNotConfiguredSummary     = "record storage type is no longer configured"
	storageInvalidConfigSummary     = "configured storage settings are invalid"
	storageInvalidObjectPathSummary = "record storage rejected an invalid object path"
	storageAuthenticationSummary    = "configured storage authentication or settings are invalid"
	storageUnavailableSummary       = "configured storage is temporarily unavailable"
)

func storageErrorSummary(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, storage.ErrUnsupportedStorageType):
		return storageUnsupportedBuildSummary
	case errors.Is(err, storage.ErrStorageTypeNotConfigured):
		return storageNotConfiguredSummary
	case errors.Is(err, storage.ErrInvalidStorageConfig):
		return storageInvalidConfigSummary
	case errors.Is(err, storage.ErrInvalidObjectPath):
		// 路径非法是调用方/数据问题，不是存储不可用；独立文案避免误导排障。
		return storageInvalidObjectPathSummary
	case storage.IsPermanentConnectionError(err):
		return storageAuthenticationSummary
	default:
		return storageUnavailableSummary
	}
}

// StorageErrorSummary returns a bounded diagnostic safe for logs and HTTP-adjacent paths.
func StorageErrorSummary(err error) string {
	return storageErrorSummary(err)
}

type sanitizedStorageError struct {
	message string
	cause   error
}

func (e *sanitizedStorageError) Error() string { return e.message }
func (e *sanitizedStorageError) Unwrap() error { return e.cause }

func newSanitizedStorageError(message string, cause error) error {
	return &sanitizedStorageError{message: message, cause: cause}
}

func sanitizeStorageStatusForHTTP(current StorageStatus) StorageStatus {
	lastError := current.LastError
	switch lastError {
	case "",
		storageUnsupportedBuildSummary,
		storageNotConfiguredSummary,
		storageInvalidConfigSummary,
		storageInvalidObjectPathSummary,
		storageAuthenticationSummary,
		storageUnavailableSummary:
	default:
		lastError = storageUnavailableSummary
	}
	return StorageStatus{
		DesiredType:    current.DesiredType,
		ActiveType:     current.ActiveType,
		Degraded:       current.Degraded,
		FallbackActive: current.FallbackActive,
		LastCheckTime:  current.LastCheckTime,
		LastError:      lastError,
	}
}

func storageErrorCategory(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, storage.ErrUnsupportedStorageType):
		return "unsupported_build"
	case errors.Is(err, storage.ErrStorageTypeNotConfigured):
		return "not_configured"
	case errors.Is(err, storage.ErrInvalidStorageConfig):
		return "invalid_config"
	case errors.Is(err, storage.ErrInvalidObjectPath):
		return "invalid_path"
	case storage.IsPermanentConnectionError(err):
		return "permanent_connection"
	default:
		return "transient_connection"
	}
}

func newStorageStatus(desired, active string, degraded, fallback bool, checkedAt time.Time, err error) StorageStatus {
	return StorageStatus{
		DesiredType: desired, ActiveType: active, Degraded: degraded,
		FallbackActive: fallback, LastCheckTime: checkedAt, LastError: storageErrorSummary(err),
	}
}
