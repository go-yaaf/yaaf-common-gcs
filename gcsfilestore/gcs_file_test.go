package gcsfilestore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
)

type trackingWriteCloser struct {
	bytes.Buffer
	closed   bool
	closeErr error
}

func (w *trackingWriteCloser) Close() error {
	w.closed = true
	return w.closeErr
}

func TestParseURIAndObjectURI(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantBucket string
		wantObject string
		wantURIErr bool
		wantObjErr bool
	}{
		{name: "gs bucket only", raw: "gs://my-bucket", wantBucket: "my-bucket", wantObject: "", wantObjErr: true},
		{name: "gs bucket trailing slash", raw: "gs://my-bucket/", wantBucket: "my-bucket", wantObject: "", wantObjErr: true},
		{name: "gcs bucket and nested object", raw: "gcs://my-bucket/a/b.txt", wantBucket: "my-bucket", wantObject: "a/b.txt"},
		{name: "empty uri", raw: "", wantURIErr: true, wantObjErr: true},
		{name: "unsupported scheme", raw: "http://my-bucket/a.txt", wantURIErr: true, wantObjErr: true},
		{name: "missing bucket", raw: "gs:///a.txt", wantURIErr: true, wantObjErr: true},
		{name: "null byte in object", raw: "gs://my-bucket/a\x00b.txt", wantURIErr: true, wantObjErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bucket, obj, err := parseURI(tc.raw)
			if tc.wantURIErr {
				if err == nil {
					t.Fatalf("parseURI(%q) expected error, got nil", tc.raw)
				}
			} else {
				if err != nil {
					t.Fatalf("parseURI(%q) unexpected error: %v", tc.raw, err)
				}
				if bucket != tc.wantBucket || obj != tc.wantObject {
					t.Fatalf("parseURI(%q) = (%q, %q), want (%q, %q)", tc.raw, bucket, obj, tc.wantBucket, tc.wantObject)
				}
			}

			bucket, obj, err = parseObjectURI(tc.raw)
			if tc.wantObjErr {
				if err == nil {
					t.Fatalf("parseObjectURI(%q) expected error, got nil", tc.raw)
				}
			} else {
				if err != nil {
					t.Fatalf("parseObjectURI(%q) unexpected error: %v", tc.raw, err)
				}
				if bucket != tc.wantBucket || obj != tc.wantObject {
					t.Fatalf("parseObjectURI(%q) = (%q, %q), want (%q, %q)", tc.raw, bucket, obj, tc.wantBucket, tc.wantObject)
				}
			}
		})
	}
}

func TestGcsFile_WriteReadExistsDelete(t *testing.T) {
	_ = newMockGCSServer(t)
	ctx := context.Background()

	f := NewGcsFile("gs://test-bucket/dir/hello.txt")
	defer func() { _ = f.Close() }()

	if f.URI() != "gs://test-bucket/dir/hello.txt" {
		t.Fatalf("URI() = %q, want %q", f.URI(), "gs://test-bucket/dir/hello.txt")
	}

	if f.Exists(ctx) {
		t.Fatalf("expected file not to exist yet")
	}

	payload := []byte("hello, world from gcs!")
	n, err := f.WriteAll(ctx, payload)
	if err != nil {
		t.Fatalf("WriteAll failed: %v", err)
	}
	if n != len(payload) {
		t.Fatalf("WriteAll returned %d bytes, want %d", n, len(payload))
	}

	if !f.Exists(ctx) {
		t.Fatalf("expected file to exist after WriteAll")
	}

	got, err := f.ReadAll(ctx)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ReadAll = %q, want %q", got, payload)
	}

	// Missing object ReadAll
	missing := NewGcsFile("gs://test-bucket/dir/missing.txt")
	defer func() { _ = missing.Close() }()
	if _, err := missing.ReadAll(ctx); err == nil {
		t.Fatalf("expected error reading missing object")
	}

	// Invalid URI & cancelled context on Exists
	bad := NewGcsFile("http://test-bucket/dir/hello.txt")
	defer func() { _ = bad.Close() }()
	if bad.Exists(ctx) {
		t.Fatalf("expected invalid URI Exists to return false")
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if f.Exists(cancelledCtx) {
		t.Fatalf("expected cancelled context Exists to return false")
	}

	// Delete success and missing
	if err := f.Delete(ctx); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if f.Exists(ctx) {
		t.Fatalf("expected file not to exist after Delete")
	}
	if err := f.Delete(ctx); err == nil {
		t.Fatalf("expected error deleting missing object")
	}
}

func TestGcsFile_StreamReadWriteAndCloseIdempotent(t *testing.T) {
	_ = newMockGCSServer(t)
	ctx := context.Background()

	writer := NewGcsFile("gs://test-bucket/stream/data.bin")
	payload := bytes.Repeat([]byte("abcdefghij"), 1024)
	if _, err := writer.Write(payload[:4096]); err != nil {
		t.Fatalf("first Write failed: %v", err)
	}
	if _, err := writer.Write(payload[4096:]); err != nil {
		t.Fatalf("second Write failed: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close after Write failed: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got: %v", err)
	}

	reader := NewGcsFile("gs://test-bucket/stream/data.bin")
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("io.ReadAll failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed data mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close after Read failed: %v", err)
	}

	// ReadAll on larger payload
	large := NewGcsFile("gs://test-bucket/stream/data.bin")
	defer func() { _ = large.Close() }()
	readAllGot, err := large.ReadAll(ctx)
	if err != nil {
		t.Fatalf("ReadAll large failed: %v", err)
	}
	if !bytes.Equal(readAllGot, payload) {
		t.Fatalf("ReadAll large mismatch")
	}
}

func TestGcsFile_WriteAllErrorAbortsUpload(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.setFailHook(func(r *http.Request) (int, string) {
		if strings.HasPrefix(r.URL.EscapedPath(), "/upload/") {
			return http.StatusInternalServerError, "simulated upload failure"
		}
		return 0, ""
	})

	f := NewGcsFile("gs://test-bucket/fail.txt")
	defer func() { _ = f.Close() }()

	if _, err := f.WriteAll(ctx, []byte("should not commit")); err == nil {
		t.Fatalf("expected WriteAll error on upload failure")
	}

	srv.setFailHook(nil)
	if f.Exists(ctx) {
		t.Fatalf("failed WriteAll should not have committed object")
	}
}

func TestGcsFile_Rename(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.putObject("src-bucket", "docs/report.txt", []byte("report body"))

	// Template rename using {{path}}, {{file}}, {{ext}} from original URI
	f := NewGcsFile("gs://src-bucket/docs/report.txt")
	defer func() { _ = f.Close() }()

	newURI, err := f.Rename(ctx, "gs://src-bucket{{path}}/{{file}}_archived.{{ext}}")
	if err != nil {
		t.Fatalf("Rename template failed: %v", err)
	}
	wantURI := "gs://src-bucket/docs/report_archived.txt"
	if newURI != wantURI || f.URI() != wantURI {
		t.Fatalf("Rename = (%q, f.URI=%q), want %q", newURI, f.URI(), wantURI)
	}
	if _, ok := srv.getObject("src-bucket", "docs/report.txt"); ok {
		t.Fatalf("expected source object to be deleted")
	}
	if obj, ok := srv.getObject("src-bucket", "docs/report_archived.txt"); !ok || string(obj.data) != "report body" {
		t.Fatalf("expected renamed object with original content")
	}

	// Cross-bucket literal rename
	newURI, err = f.Rename(ctx, "gs://dst-bucket/archive/final.txt")
	if err != nil {
		t.Fatalf("cross-bucket Rename failed: %v", err)
	}
	if newURI != "gs://dst-bucket/archive/final.txt" {
		t.Fatalf("unexpected cross-bucket URI: %q", newURI)
	}
	if _, ok := srv.getObject("src-bucket", "docs/report_archived.txt"); ok {
		t.Fatalf("expected previous object to be deleted")
	}

	// Self-rename must be a no-op and must NOT delete the object
	sameURI, err := f.Rename(ctx, "gs://dst-bucket/archive/final.txt")
	if err != nil {
		t.Fatalf("self-Rename failed: %v", err)
	}
	if sameURI != "gs://dst-bucket/archive/final.txt" {
		t.Fatalf("unexpected self-Rename URI: %q", sameURI)
	}
	if !f.Exists(ctx) {
		t.Fatalf("self-Rename must not delete the object")
	}

	// Invalid target pattern
	if _, err := f.Rename(ctx, "http://dst-bucket/bad.txt"); err == nil {
		t.Fatalf("expected error for invalid rename target scheme")
	}
}

func TestGcsFile_Copy(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()
	srv.putObject("test-bucket", "copy.txt", []byte("copy me"))

	f := NewGcsFile("gs://test-bucket/copy.txt")
	defer func() { _ = f.Close() }()

	// Nil destination writer
	if _, err := f.Copy(ctx, nil); err == nil {
		t.Fatalf("expected error for nil writer")
	}

	// Success
	wc := &trackingWriteCloser{}
	n, err := f.Copy(ctx, wc)
	if err != nil {
		t.Fatalf("Copy failed: %v", err)
	}
	if !wc.closed {
		t.Fatalf("expected Copy to close destination writer")
	}
	if n != int64(len("copy me")) || wc.String() != "copy me" {
		t.Fatalf("Copy wrote (%d, %q), want (%d, %q)", n, wc.String(), len("copy me"), "copy me")
	}

	// Close error propagation
	sentinel := errors.New("close failed")
	wcErr := &trackingWriteCloser{closeErr: sentinel}
	if _, err := f.Copy(ctx, wcErr); !errors.Is(err, sentinel) {
		t.Fatalf("expected close error %v, got %v", sentinel, err)
	}

	// Missing source still closes wc
	missing := NewGcsFile("gs://test-bucket/nope.txt")
	defer func() { _ = missing.Close() }()
	wcMissing := &trackingWriteCloser{}
	if _, err := missing.Copy(ctx, wcMissing); err == nil {
		t.Fatalf("expected error copying missing object")
	}
	if !wcMissing.closed {
		t.Fatalf("expected destination writer to be closed on missing source")
	}
}

func TestGcsFile_Concurrent(t *testing.T) {
	srv := newMockGCSServer(t)
	srv.putObject("test-bucket", "shared.txt", []byte("concurrent payload"))

	f := NewGcsFile("gs://test-bucket/shared.txt")
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = f.URI()
			_ = f.Exists(ctx)
			_, _ = f.ReadAll(ctx)
		}()
	}
	wg.Wait()

	if err := f.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestGcsFile_MaxReadSize(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	payload := []byte("0123456789") // 10 bytes
	srv.putObject("test-bucket", "bounded.txt", payload)
	srv.putChunkedObject("test-bucket", "chunked.txt", payload)

	// Exact limit succeeds
	exact := NewGcsFile("gs://test-bucket/bounded.txt", WithMaxReadSize(int64(len(payload))))
	defer func() { _ = exact.Close() }()
	got, err := exact.ReadAll(ctx)
	if err != nil {
		t.Fatalf("expected exact limit ReadAll to succeed, got: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ReadAll = %q, want %q", got, payload)
	}

	// Exceeding limit by 1 byte fails via Attrs.Size fast-path
	tooSmall := NewGcsFile("gs://test-bucket/bounded.txt", WithMaxReadSize(int64(len(payload)-1)))
	defer func() { _ = tooSmall.Close() }()
	if _, err := tooSmall.ReadAll(ctx); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge for known size, got: %v", err)
	}

	// Exceeding limit by 1 byte fails via LimitReader when Content-Length is omitted
	tooSmallChunked := NewGcsFile("gs://test-bucket/chunked.txt", WithMaxReadSize(int64(len(payload)-1)))
	defer func() { _ = tooSmallChunked.Close() }()
	if _, err := tooSmallChunked.ReadAll(ctx); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge for chunked object, got: %v", err)
	}

	// WithMaxReadSize(0) disables the limit
	unlimited := NewGcsFile("gs://test-bucket/bounded.txt", WithMaxReadSize(0))
	defer func() { _ = unlimited.Close() }()
	got, err = unlimited.ReadAll(ctx)
	if err != nil {
		t.Fatalf("expected unlimited ReadAll to succeed, got: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("unlimited ReadAll = %q, want %q", got, payload)
	}
}

func TestGcsFile_WithClient(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()
	srv.putObject("test-bucket", "injected.txt", []byte("shared"))

	cli, err := storage.NewClient(ctx)
	if err != nil {
		t.Fatalf("storage.NewClient failed: %v", err)
	}
	defer func() { _ = cli.Close() }()

	f1 := NewGcsFile("gs://test-bucket/injected.txt", WithClient(cli))
	got, err := f1.ReadAll(ctx)
	if err != nil {
		t.Fatalf("f1.ReadAll failed: %v", err)
	}
	if string(got) != "shared" {
		t.Fatalf("f1.ReadAll = %q, want %q", got, "shared")
	}
	if err := f1.Close(); err != nil {
		t.Fatalf("f1.Close failed: %v", err)
	}

	// Injected client must still be open and usable after f1.Close()
	f2 := NewGcsFile("gs://test-bucket/injected.txt", WithClient(cli))
	defer func() { _ = f2.Close() }()
	if !f2.Exists(ctx) {
		t.Fatalf("expected injected client to remain usable after f1.Close()")
	}
}
