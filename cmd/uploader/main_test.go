package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/apitest"
)

const mib = 1 << 20

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// uploadedID reads the file ID from the URL the CLI prints on its last line.
func uploadedID(t *testing.T, stdout string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	url := lines[len(lines)-1]
	id := url[strings.LastIndex(url, "/")+1:]
	if len(id) != 32 {
		t.Fatalf("no file URL in stdout %q", stdout)
	}
	return id
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestRun_UploadsTheFileAndRemovesTheStateFile(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	data := apitest.PDFFile(12*mib + 7)
	path := writeTemp(t, data)

	code, stdout, stderr := runCLI(t, "-api", h.URL(), "-quiet", path)
	if code != 0 {
		t.Fatalf("exit %d; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "uploaded ") || !strings.Contains(stdout, "application/pdf") {
		t.Fatalf("stdout = %q", stdout)
	}
	if exists(path + ".upload.json") {
		t.Fatal("state file should be removed after a successful upload")
	}
	if !bytes.Equal(h.Download(t, uploadedID(t, stdout)), data) {
		t.Fatal("uploaded file differs from the original")
	}
}

func TestRun_AnInterruptedUploadResumesOnTheNextRun(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	data := apitest.PDFFile(12*mib + 7)
	path := writeTemp(t, data)
	h.SetInject(func(part int32, _ int) int {
		if part == 3 {
			return http.StatusInternalServerError
		}
		return 0
	})

	code, _, stderr := runCLI(t, "-api", h.URL(), "-quiet", "-parallel", "1", "-attempts", "2", path)
	if code == 0 || !strings.Contains(stderr, "run the same command again to resume") {
		t.Fatalf("first run: exit %d, stderr %q; want a failure that can be resumed", code, stderr)
	}
	if !exists(path + ".upload.json") {
		t.Fatal("state file should be kept for resuming")
	}

	h.ResetAttempts() // network back
	code, stdout, stderr := runCLI(t, "-api", h.URL(), "-quiet", path)
	if code != 0 {
		t.Fatalf("second run: exit %d; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "resuming") {
		t.Errorf("stderr = %q, want a resume notice", stderr)
	}
	if h.AttemptsFor(1) != 0 || h.AttemptsFor(2) != 0 || h.AttemptsFor(3) != 1 {
		t.Fatalf("second run sent parts 1:%d 2:%d 3:%d, want only part 3", h.AttemptsFor(1), h.AttemptsFor(2), h.AttemptsFor(3))
	}
	if exists(path + ".upload.json") {
		t.Fatal("state file should be removed once the upload completes")
	}
	if !bytes.Equal(h.Download(t, uploadedID(t, stdout)), data) {
		t.Fatal("resumed file differs from the original")
	}
}

func TestRun_AFatalAPIErrorLeavesNoState(t *testing.T) {
	h := apitest.New(t, apitest.Options{MultipartMaxBytes: 6 * mib})
	path := writeTemp(t, apitest.PDFFile(12*mib))

	code, _, stderr := runCLI(t, "-api", h.URL(), "-quiet", path)
	if code == 0 || !strings.Contains(stderr, "413") {
		t.Fatalf("exit %d, stderr %q; want a 413 failure", code, stderr)
	}
	if exists(path + ".upload.json") {
		t.Fatal("no state file should remain after a fatal error")
	}
}

func TestRun_UsageErrors(t *testing.T) {
	if code, _, stderr := runCLI(t); code != 2 || !strings.Contains(stderr, "usage") {
		t.Errorf("no args: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := runCLI(t, filepath.Join(t.TempDir(), "missing.pdf")); code != 1 || !strings.Contains(stderr, "no such file") {
		t.Errorf("missing file: exit %d, stderr %q", code, stderr)
	}
}

func TestRun_AStateFileForAnotherFileIsRefused(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	path := writeTemp(t, apitest.PDFFile(12*mib))
	if err := os.WriteFile(path+".upload.json", []byte(`{"id":"0123456789abcdef0123456789abcdef","size":1,"partSize":5242880,"partCount":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	code, _, stderr := runCLI(t, "-api", h.URL(), "-quiet", path)
	if code == 0 || !strings.Contains(stderr, "does not match") {
		t.Fatalf("exit %d, stderr %q; want a refusal", code, stderr)
	}
}
