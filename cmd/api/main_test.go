package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/config"
)

var discardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestNewStorage_Memory(t *testing.T) {
	store, err := newStorage(context.Background(), config.Config{StorageDriver: config.DriverMemory}, discardLogger)
	if err != nil {
		t.Fatalf("newStorage: %v", err)
	}
	if _, ok := store.(*memory.Storage); !ok {
		t.Fatalf("store = %T, want *memory.Storage", store)
	}
}

func TestNewStorage_UnknownDriver(t *testing.T) {
	if _, err := newStorage(context.Background(), config.Config{StorageDriver: "ftp"}, discardLogger); err == nil {
		t.Fatal("expected an error for an unknown driver")
	}
}
