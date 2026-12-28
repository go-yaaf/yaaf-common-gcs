// Package gcsfilestore provides a file system implementation for Google Cloud Storage.
// It allows interacting with GCS objects using the yaaf-common files interfaces.
package gcsfilestore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"

	"cloud.google.com/go/storage"

	fs "github.com/go-yaaf/yaaf-common/files"
)

const maxPreallocReadSize = 64 << 20 // 64 MiB

var _ fs.IFile = (*GcsFile)(nil)

// GcsFile is a concrete implementation of fs.IFile for Google Cloud Storage.
// It provides methods to read, write, and manage objects in a GCS bucket.
//
// IMPORTANT: To use GCS from a local machine, you must first set up authentication by creating a service account
// and setting the GOOGLE_APPLICATION_CREDENTIALS environment variable.
// See https://cloud.google.com/storage/docs/reference/libraries#client-libraries-install-go for more details.
type GcsFile struct {
	mu          sync.Mutex
	uri         string
	gsClient    *storage.Client
	ownsClient  bool
	maxReadSize int64
	reader      *storage.Reader
	writer      *storage.Writer
}

// NewGcsFile creates a new GcsFile instance for the given GCS URI.
// The URI should be in the format "gs://<bucket-name>/<object-name>" or "gcs://<bucket-name>/<object-name>".
// Optional configuration can be supplied with WithClient and WithMaxReadSize.
func NewGcsFile(uri string, opts ...Option) fs.IFile {
	cfg := applyOptions(opts)
	return &GcsFile{
		uri:         uri,
		gsClient:    cfg.client,
		ownsClient:  cfg.client == nil,
		maxReadSize: cfg.maxReadSize,
	}
}

// URI returns the resource URI.
func (f *GcsFile) URI() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uri
}

// Close closes any open reader, writer, and the underlying GCS client if owned by this GcsFile.
// Caller-supplied clients passed via WithClient are not closed.
// It is safe to call Close multiple times. Calling Close commits any pending data written via Write.
func (f *GcsFile) Close() error {
	f.mu.Lock()
	w := f.writer
	r := f.reader
	cli := f.gsClient
	owns := f.ownsClient
	f.writer = nil
	f.reader = nil
	if owns {
		f.gsClient = nil
	}
	f.mu.Unlock()

	var errs []error
	if w != nil {
		if err := w.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close gcs writer: %w", err))
		}
	}
	if r != nil {
		if err := r.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close gcs reader: %w", err))
		}
	}
	if owns && cli != nil {
		if err := cli.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close gcs client: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Read implements io.Reader by reading data from the GCS object into p.
func (f *GcsFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	cli, err := f.ensureClientLocked()
	if err != nil {
		return 0, err
	}

	if f.reader == nil {
		bucket, object, err := parseObjectURI(f.uri)
		if err != nil {
			return 0, err
		}
		f.reader, err = cli.Bucket(bucket).Object(object).NewReader(context.Background())
		if err != nil {
			return 0, fmt.Errorf("open reader for object %q in bucket %q: %w", object, bucket, err)
		}
	}
	return f.reader.Read(p)
}

// Write implements io.Writer by writing data from p to the GCS object.
// Call Close to finalize and commit the uploaded object.
func (f *GcsFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	cli, err := f.ensureClientLocked()
	if err != nil {
		return 0, err
	}

	if f.writer == nil {
		bucket, object, err := parseObjectURI(f.uri)
		if err != nil {
			return 0, err
		}
		f.writer = cli.Bucket(bucket).Object(object).NewWriter(context.Background())
	}
	return f.writer.Write(p)
}

// ReadAll reads the entire content of the GCS object into a byte slice.
// It returns ErrFileTooLarge (wrapped) if the object exceeds the configured maximum read size
// (DefaultMaxReadSize unless overridden with WithMaxReadSize).
func (f *GcsFile) ReadAll(ctx context.Context) ([]byte, error) {
	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return nil, err
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return nil, err
	}

	rc, err := cli.Bucket(bucket).Object(object).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("open reader for object %q in bucket %q: %w", object, bucket, err)
	}
	defer func() { _ = rc.Close() }()

	if f.maxReadSize > 0 && rc.Attrs.Size > 0 && !rc.Attrs.Decompressed && rc.Attrs.Size > f.maxReadSize {
		return nil, fmt.Errorf("read object %q from bucket %q (%d bytes): %w", object, bucket, rc.Attrs.Size, ErrFileTooLarge)
	}

	var r io.Reader = rc
	if f.maxReadSize > 0 {
		r = io.LimitReader(rc, f.maxReadSize+1)
	}

	preallocCap := int64(maxPreallocReadSize)
	if f.maxReadSize > 0 && f.maxReadSize < preallocCap {
		preallocCap = f.maxReadSize
	}

	var data []byte
	if rc.Attrs.Size > 0 && !rc.Attrs.Decompressed && rc.Attrs.Size <= preallocCap {
		buf := bytes.NewBuffer(make([]byte, 0, rc.Attrs.Size))
		if _, err = io.Copy(buf, r); err != nil {
			return nil, fmt.Errorf("read object %q from bucket %q: %w", object, bucket, err)
		}
		data = buf.Bytes()
	} else {
		data, err = io.ReadAll(r)
		if err != nil {
			return nil, fmt.Errorf("read object %q from bucket %q: %w", object, bucket, err)
		}
	}

	if f.maxReadSize > 0 && int64(len(data)) > f.maxReadSize {
		return nil, fmt.Errorf("read object %q from bucket %q: %w", object, bucket, ErrFileTooLarge)
	}
	return data, nil
}

// WriteAll writes the entire content of b to the GCS object, overwriting any existing content.
// It returns the number of bytes written and any error encountered.
func (f *GcsFile) WriteAll(ctx context.Context, b []byte) (int, error) {
	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return 0, err
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return 0, err
	}

	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	wc := cli.Bucket(bucket).Object(object).NewWriter(writeCtx)
	n, err := wc.Write(b)
	if err != nil {
		cancel()
		_ = wc.Close()
		return n, fmt.Errorf("write object %q to bucket %q: %w", object, bucket, err)
	}
	if err := wc.Close(); err != nil {
		return 0, fmt.Errorf("close writer for object %q in bucket %q: %w", object, bucket, err)
	}
	return n, nil
}

// Exists checks whether the GCS object exists.
func (f *GcsFile) Exists(ctx context.Context) bool {
	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return false
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return false
	}

	_, err = cli.Bucket(bucket).Object(object).Attrs(ctx)
	return err == nil
}

// Rename copies the GCS object to a new location and deletes the original object.
// The pattern can be a full GCS URI or a template using {{path}}, {{file}}, and {{ext}}
// populated from the current file's URI.
func (f *GcsFile) Rename(ctx context.Context, pattern string) (string, error) {
	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return "", err
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return "", err
	}

	_, oldPath, oldFile, oldExt, err := fs.ParseUri(uri)
	if err != nil {
		return "", fmt.Errorf("parse source uri %q: %w", uri, err)
	}

	replacer := strings.NewReplacer(
		"{{path}}", oldPath,
		"{{file}}", oldFile,
		"{{ext}}", oldExt,
	)
	newURI := replacer.Replace(pattern)

	newBucket, newObject, err := parseObjectURI(newURI)
	if err != nil {
		return "", fmt.Errorf("invalid rename target uri %q: %w", newURI, err)
	}

	if newBucket == bucket && newObject == object {
		return newURI, nil
	}

	f.mu.Lock()
	w := f.writer
	r := f.reader
	f.writer = nil
	f.reader = nil
	f.mu.Unlock()

	if w != nil {
		if err := w.Close(); err != nil {
			if r != nil {
				_ = r.Close()
			}
			return "", fmt.Errorf("close gcs writer before rename: %w", err)
		}
	}
	if r != nil {
		_ = r.Close()
	}

	src := cli.Bucket(bucket).Object(object)
	dst := cli.Bucket(newBucket).Object(newObject)

	if _, err = dst.CopierFrom(src).Run(ctx); err != nil {
		return "", fmt.Errorf("copy object %q in bucket %q to %q in bucket %q: %w", object, bucket, newObject, newBucket, err)
	}
	if err = src.Delete(ctx); err != nil {
		return "", fmt.Errorf("delete source object %q from bucket %q: %w", object, bucket, err)
	}

	f.mu.Lock()
	f.uri = newURI
	f.mu.Unlock()

	return newURI, nil
}

// Delete removes the GCS object.
func (f *GcsFile) Delete(ctx context.Context) error {
	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return err
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return err
	}

	if err = cli.Bucket(bucket).Object(object).Delete(ctx); err != nil {
		return fmt.Errorf("delete object %q from bucket %q: %w", object, bucket, err)
	}
	return nil
}

// Copy copies the content of the GCS object to the provided io.WriteCloser and closes wc before returning.
func (f *GcsFile) Copy(ctx context.Context, wc io.WriteCloser) (written int64, err error) {
	if wc == nil {
		return 0, fmt.Errorf("destination writer is nil")
	}
	defer func() {
		if cerr := wc.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close destination writer: %w", cerr)
		}
	}()

	ctx = normalizeContext(ctx)
	cli, uri, err := f.clientAndURI(ctx)
	if err != nil {
		return 0, err
	}

	bucket, object, err := parseObjectURI(uri)
	if err != nil {
		return 0, err
	}

	rc, err := cli.Bucket(bucket).Object(object).NewReader(ctx)
	if err != nil {
		return 0, fmt.Errorf("open reader for object %q in bucket %q: %w", object, bucket, err)
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close reader for object %q in bucket %q: %w", object, bucket, cerr)
		}
	}()

	written, err = io.Copy(wc, rc)
	if err != nil {
		return written, fmt.Errorf("copy object %q from bucket %q: %w", object, bucket, err)
	}
	return written, nil
}

// ensureClientLocked initializes the GCS client if needed. Caller must hold f.mu.
// Always uses context.Background() because storage.Client retains its creation context.
func (f *GcsFile) ensureClientLocked() (*storage.Client, error) {
	if f.gsClient != nil {
		return f.gsClient, nil
	}
	cli, err := storage.NewClient(context.Background())
	if err != nil {
		return nil, fmt.Errorf("create gcs client: %w", err)
	}
	f.gsClient = cli
	return cli, nil
}

// clientAndURI validates ctx, ensures the GCS client is initialized, and returns the client and current URI.
func (f *GcsFile) clientAndURI(ctx context.Context) (*storage.Client, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cli, err := f.ensureClientLocked()
	if err != nil {
		return nil, "", err
	}
	return cli, f.uri, nil
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// parseURI parses a gs:// or gcs:// URI and returns the bucket name and optional object path.
func parseURI(rawURI string) (bucket, object string, err error) {
	if rawURI == "" {
		return "", "", fmt.Errorf("empty gcs uri")
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", "", fmt.Errorf("parse gcs uri %q: %w", rawURI, err)
	}
	if u.Scheme != "gs" && u.Scheme != "gcs" {
		return "", "", fmt.Errorf("unsupported gcs uri scheme %q in %q", u.Scheme, rawURI)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("missing bucket name in gcs uri %q", rawURI)
	}
	object = strings.TrimPrefix(u.Path, "/")
	if strings.ContainsRune(object, '\x00') {
		return "", "", fmt.Errorf("invalid null byte in gcs object path %q", rawURI)
	}
	return u.Host, object, nil
}

// parseObjectURI parses a gs:// or gcs:// URI and requires a non-empty object path.
func parseObjectURI(rawURI string) (bucket, object string, err error) {
	bucket, object, err = parseURI(rawURI)
	if err != nil {
		return "", "", err
	}
	if object == "" {
		return "", "", fmt.Errorf("missing object name in gcs uri %q", rawURI)
	}
	return bucket, object, nil
}
