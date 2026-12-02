package domain_test

import (
	"errors"
	"strings"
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

func TestValidateID(t *testing.T) {
	valid := "3ec50658d24d9953662f78b15af7482c"
	tests := map[string]error{
		valid:                   nil,
		"":                      domain.ErrInvalidID,
		valid[:31]:              domain.ErrInvalidID,
		valid + "0":             domain.ErrInvalidID,
		strings.ToUpper(valid):  domain.ErrInvalidID,
		valid[:28] + ".png":     domain.ErrInvalidID, // a key is not an ID
		"../" + valid[:29]:      domain.ErrInvalidID,
		strings.Repeat("g", 32): domain.ErrInvalidID,
	}
	for id, want := range tests {
		if err := domain.ValidateID(id); !errors.Is(err, want) {
			t.Errorf("ValidateID(%q) = %v, want %v", id, err, want)
		}
	}
}

func TestSanitizeName(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"plain name", "report.pdf", "report.pdf"},
		{"keeps spaces and unicode", "Relatório final ção.pdf", "Relatório final ção.pdf"},
		{"drops a unix path", "/home/me/docs/report.pdf", "report.pdf"},
		{"drops a windows path", `C:\Users\me\report.pdf`, "report.pdf"},
		{"drops traversal", "../../etc/passwd", "passwd"},
		{"dot names become empty", "..", ""},
		{"single dot becomes empty", ".", ""},
		{"strips control characters", "re\x00port\r\n.pdf", "report.pdf"},
		{"strips quotes that break headers", `my "best" file.pdf`, "my best file.pdf"},
		{"trims spaces", "  report.pdf  ", "report.pdf"},
		{"empty stays empty", "", ""},
		{"invalid UTF-8 is replaced", "a\xffb.txt", "a\uFFFDb.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := domain.SanitizeName(tt.in); got != tt.want {
				t.Fatalf("SanitizeName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSanitizeName_CapsLengthOnARuneBoundary(t *testing.T) {
	long := strings.Repeat("ç", domain.MaxNameBytes) + ".pdf" // 2 bytes per rune
	got := domain.SanitizeName(long)
	if len(got) > domain.MaxNameBytes {
		t.Fatalf("len = %d, want at most %d", len(got), domain.MaxNameBytes)
	}
	if !strings.HasPrefix(long, got) || strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("cut in the middle of a rune: %q", got[len(got)-4:])
	}
}
