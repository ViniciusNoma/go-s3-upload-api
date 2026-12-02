package domain_test

import (
	"errors"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func TestValidateTransition(t *testing.T) {
	const (
		pending   = domain.StatusPending
		uploading = domain.StatusUploading
		ready     = domain.StatusReady
		failed    = domain.StatusFailed
		deleted   = domain.StatusDeleted
	)
	tests := []struct {
		from, to domain.Status
		wantErr  error
	}{
		// Allowed: the lifecycle of a file.
		{pending, uploading, nil}, // multipart upload opened
		{pending, ready, nil},     // simple upload stored
		{pending, failed, nil},    // storage write never happened
		{uploading, ready, nil},   // multipart upload completed
		{uploading, failed, nil},  // multipart upload aborted or abandoned
		{ready, deleted, nil},     // soft delete

		// Rejected: going back, skipping steps or leaving a final state.
		{uploading, pending, domain.ErrInvalidTransition},
		{ready, uploading, domain.ErrInvalidTransition},
		{ready, failed, domain.ErrInvalidTransition},
		{pending, deleted, domain.ErrInvalidTransition},
		{uploading, deleted, domain.ErrInvalidTransition},
		{failed, ready, domain.ErrInvalidTransition},
		{failed, deleted, domain.ErrInvalidTransition},
		{deleted, ready, domain.ErrInvalidTransition},

		// A transition must change the status.
		{ready, ready, domain.ErrInvalidTransition},

		// Unknown statuses are never valid.
		{"archived", ready, domain.ErrInvalidStatus},
		{ready, "archived", domain.ErrInvalidStatus},
		{"", pending, domain.ErrInvalidStatus},
	}
	for _, tt := range tests {
		t.Run(string(tt.from)+"->"+string(tt.to), func(t *testing.T) {
			err := domain.ValidateTransition(tt.from, tt.to)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidateTransition(%q, %q) = %v, want %v", tt.from, tt.to, err, tt.wantErr)
			}
		})
	}
}

func TestStatus_Valid(t *testing.T) {
	for _, s := range domain.Statuses() {
		if !s.Valid() {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range []domain.Status{"", "READY", "archived"} {
		if s.Valid() {
			t.Errorf("%q should be invalid", s)
		}
	}
}

func TestStatus_Final(t *testing.T) {
	tests := map[domain.Status]bool{
		domain.StatusPending:   false,
		domain.StatusUploading: false,
		domain.StatusReady:     false, // can still be deleted
		domain.StatusFailed:    true,
		domain.StatusDeleted:   true,
	}
	for s, want := range tests {
		if got := s.Final(); got != want {
			t.Errorf("%q.Final() = %v, want %v", s, got, want)
		}
	}
}
