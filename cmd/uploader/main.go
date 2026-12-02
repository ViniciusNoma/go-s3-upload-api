// Command uploader sends a file to go-s3-upload-api as a multipart upload:
// split into parts, sent in parallel straight to the storage, retried and
// resumable.
//
//	go run ./cmd/uploader -api http://localhost:8080 ./video.mp4
//
// The upload state is saved next to the file (<file>.upload.json). If the
// run is interrupted (Ctrl+C, network failure), run the same command again to
// send only the missing parts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/client"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uploader", flag.ContinueOnError)
	fs.SetOutput(stderr)
	api := fs.String("api", envOr("UPLOADER_API", "http://localhost:8080"), "API base URL (env UPLOADER_API)")
	parallel := fs.Int("parallel", 4, "parts uploaded at the same time")
	attempts := fs.Int("attempts", 5, "attempts per part before giving up")
	statePath := fs.String("state", "", "state file for resuming (default <file>.upload.json)")
	quiet := fs.Bool("quiet", false, "no progress output")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: uploader [flags] <file>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	path := fs.Arg(0)
	if *statePath == "" {
		*statePath = path + ".upload.json"
	}

	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}

	u := &client.Uploader{
		Client:      &client.Client{BaseURL: *api, HTTP: &http.Client{Timeout: time.Minute}},
		Storage:     &http.Client{Timeout: 10 * time.Minute},
		Parallel:    *parallel,
		MaxAttempts: *attempts,
		OnStart: func(s client.State) {
			if err := saveState(*statePath, s); err != nil {
				fmt.Fprintln(stderr, "warning: cannot save state, resuming will not be possible:", err)
			}
		},
	}
	if !*quiet {
		u.OnProgress = progressPrinter(stderr)
	}

	var res client.Result
	if st, ok := loadState(*statePath); ok {
		fmt.Fprintf(stderr, "resuming upload %s (%d parts of %s)\n", st.Key, st.PartCount, humanBytes(st.PartSize))
		res, err = u.Resume(ctx, f, info.Size(), st)
	} else {
		if !*quiet {
			fmt.Fprintf(stderr, "uploading %s (%s)\n", info.Name(), humanBytes(info.Size()))
		}
		res, err = u.Upload(ctx, f, info.Size())
	}
	if !*quiet {
		fmt.Fprintln(stderr)
	}

	if err != nil {
		return handleError(err, u, *statePath, stderr)
	}
	_ = os.Remove(*statePath)
	fmt.Fprintf(stdout, "uploaded %s (%s, %d bytes, %d parts sent)\n%s/files/%s\n",
		res.File.Key, res.File.ContentType, res.File.Size, res.PartsUploaded, *api, res.File.Key)
	return 0
}

// handleError decides what to do with the state file:
//   - interrupted or transient failure: keep it, the next run resumes;
//   - the API refused the upload (4xx): it will not succeed by retrying, so
//     abort it (freeing the parts) and drop the state.
func handleError(err error, u *client.Uploader, statePath string, stderr io.Writer) int {
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(stderr, "interrupted: run the same command again to resume")
		return 130
	case errors.Is(err, client.ErrStateMismatch):
		fmt.Fprintf(stderr, "error: %s does not match this file; delete it to start over\n", statePath)
		return 1
	}

	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusTooManyRequests {
		if st, ok := loadState(statePath); ok {
			_ = u.Client.Abort(context.Background(), st.Key, st.UploadID)
		}
		_ = os.Remove(statePath)
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}

	fmt.Fprintf(stderr, "error: %v\nrun the same command again to resume\n", err)
	return 1
}

func saveState(path string, s client.State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func loadState(path string) (client.State, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return client.State{}, false
	}
	var s client.State
	if json.Unmarshal(b, &s) != nil || s.Key == "" || s.UploadID == "" {
		return client.State{}, false
	}
	return s, true
}

func progressPrinter(w io.Writer) func(client.Progress) {
	start := time.Now()
	return func(p client.Progress) {
		pct := float64(p.BytesDone) / float64(p.BytesTotal)
		rate := float64(p.BytesDone) / max(time.Since(start).Seconds(), 0.001)
		const width = 24
		filled := int(pct * width)
		bar := make([]byte, width)
		for i := range bar {
			bar[i] = '.'
			if i < filled {
				bar[i] = '#'
			}
		}
		fmt.Fprintf(w, "\r[%s] %3.0f%%  %d/%d parts  %s/s   ", bar, pct*100, p.PartsDone, p.PartsTotal, humanBytes(int64(rate)))
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
