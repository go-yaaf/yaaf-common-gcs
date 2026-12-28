// Package gcsfilestore provides a file system implementation for Google Cloud Storage.
// It allows interacting with GCS objects using the yaaf-common files interfaces.
package gcsfilestore

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"

	fs "github.com/go-yaaf/yaaf-common/files"
)

const defaultApplyTimeout = 2 * time.Minute

var _ fs.IFileStore = (*GcsFileStore)(nil)

// GcsFileStore is a concrete implementation of fs.IFileStore for Google Cloud Storage.
// It provides methods to list and manage objects within a GCS bucket or prefix.
//
// IMPORTANT: To use GCS from a local machine, you must first set up authentication by creating a service account
// and setting the GOOGLE_APPLICATION_CREDENTIALS environment variable.
// See https://cloud.google.com/storage/docs/reference/libraries#client-libraries-install-go for more details.
type GcsFileStore struct {
	uri         string
	mu          sync.Mutex
	gsClient    *storage.Client
	ownsClient  bool
	maxReadSize int64
}

// NewGcsFileStore creates a new GcsFileStore instance for the given GCS URI.
// The URI should be in the format "gs://<bucket-name>/<object-prefix>" or "gcs://<bucket-name>/<object-prefix>".
// Optional configuration can be supplied with WithClient and WithMaxReadSize.
func NewGcsFileStore(uri string, opts ...Option) fs.IFileStore {
	cfg := applyOptions(opts)
	return &GcsFileStore{
		uri:         uri,
		gsClient:    cfg.client,
		ownsClient:  cfg.client == nil,
		maxReadSize: cfg.maxReadSize,
	}
}

// URI returns the base resource URI of the file store.
func (f *GcsFileStore) URI() string {
	return f.uri
}

// List returns all non-empty files in the file store whose full "gs://" URI matches the given regular expression filter.
// Files returned by List inherit the store's WithMaxReadSize setting and any caller-supplied client from WithClient.
func (f *GcsFileStore) List(ctx context.Context, filter string) ([]fs.IFile, error) {
	fileOpts := []Option{WithMaxReadSize(f.maxReadSize)}
	if !f.ownsClient && f.gsClient != nil {
		fileOpts = append(fileOpts, WithClient(f.gsClient))
	}

	result := make([]fs.IFile, 0)
	err := f.Apply(ctx, filter, func(filePath string) {
		result = append(result, NewGcsFile(filePath, fileOpts...))
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Apply invokes action with the full "gs://" URI of each non-empty file in the file store
// whose URI matches the given regular expression filter.
func (f *GcsFileStore) Apply(ctx context.Context, filter string, action func(string)) error {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if action == nil {
		return nil
	}

	bucket, prefix, err := parseURI(f.uri)
	if err != nil {
		return err
	}

	var rgx *regexp.Regexp
	if filter != "" {
		rgx, err = regexp.Compile(filter)
		if err != nil {
			return fmt.Errorf("invalid filter regex %q: %w", filter, err)
		}
	}

	cli, err := f.ensureClient(ctx)
	if err != nil {
		return err
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultApplyTimeout)
		defer cancel()
	}

	queryPrefix := strings.TrimRight(prefix, "/")
	if queryPrefix != "" {
		queryPrefix += "/"
	}

	it := cli.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: queryPrefix})
	for {
		attrs, err := it.Next()
		if err != nil {
			if errors.Is(err, iterator.Done) {
				break
			}
			return fmt.Errorf("list objects in bucket %q with prefix %q: %w", bucket, queryPrefix, err)
		}
		if attrs.Size > 0 {
			filePath := "gs://" + bucket + "/" + attrs.Name
			if rgx == nil || rgx.MatchString(filePath) {
				action(filePath)
			}
		}
	}
	return nil
}

// Exists checks whether a resource exists within the file store.
// The uri can be a full GCS URI or a relative path within the file store's bucket and prefix.
func (f *GcsFileStore) Exists(ctx context.Context, uri string) bool {
	ctx = normalizeContext(ctx)
	bucket, object, err := f.resolveAndValidateURI(uri)
	if err != nil {
		return false
	}

	cli, err := f.ensureClient(ctx)
	if err != nil {
		return false
	}

	_, err = cli.Bucket(bucket).Object(object).Attrs(ctx)
	return err == nil
}

// Delete deletes a resource within the file store.
// The uri can be a full GCS URI or a relative path within the file store's bucket and prefix.
func (f *GcsFileStore) Delete(ctx context.Context, uri string) error {
	ctx = normalizeContext(ctx)
	bucket, object, err := f.resolveAndValidateURI(uri)
	if err != nil {
		return err
	}

	cli, err := f.ensureClient(ctx)
	if err != nil {
		return err
	}

	if err = cli.Bucket(bucket).Object(object).Delete(ctx); err != nil {
		return fmt.Errorf("delete object %q from bucket %q: %w", object, bucket, err)
	}
	return nil
}

// Close releases the underlying GCS client if owned by this GcsFileStore.
// Caller-supplied clients passed via WithClient are not closed.
// It is safe to call Close multiple times.
func (f *GcsFileStore) Close() error {
	f.mu.Lock()
	cli := f.gsClient
	owns := f.ownsClient
	if owns {
		f.gsClient = nil
	}
	f.mu.Unlock()

	if owns && cli != nil {
		if err := cli.Close(); err != nil {
			return fmt.Errorf("close gcs client: %w", err)
		}
	}
	return nil
}

// ensureClient initializes and returns the shared GCS client.
// Always uses context.Background() because storage.Client retains its creation context.
func (f *GcsFileStore) ensureClient(ctx context.Context) (*storage.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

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

// resolveAndValidateURI resolves target against the store's root bucket and prefix
// and rejects path traversal, mismatched buckets, or prefix escapes.
func (f *GcsFileStore) resolveAndValidateURI(target string) (bucket, object string, err error) {
	storeBucket, storePrefix, err := parseURI(f.uri)
	if err != nil {
		return "", "", err
	}

	cleanBase := strings.Trim(storePrefix, "/")
	if cleanBase != "" && hasDotDotSegment(cleanBase) {
		return "", "", fmt.Errorf("store root contains path traversal: %q", f.uri)
	}

	if target == "" {
		return "", "", fmt.Errorf("empty target uri")
	}
	if strings.ContainsRune(target, '\x00') {
		return "", "", fmt.Errorf("invalid null byte in target uri %q", target)
	}

	if strings.Contains(target, "://") {
		targetBucket, targetObject, err := parseObjectURI(target)
		if err != nil {
			return "", "", err
		}
		if targetBucket != storeBucket {
			return "", "", fmt.Errorf("uri bucket %q does not match store bucket %q", targetBucket, storeBucket)
		}
		if hasDotDotSegment(targetObject) {
			return "", "", fmt.Errorf("uri contains path traversal: %q", target)
		}
		cleanTarget := strings.TrimPrefix(path.Clean("/"+targetObject), "/")
		if cleanTarget == "" || cleanTarget == "." {
			return "", "", fmt.Errorf("missing object name in target uri %q", target)
		}
		if cleanBase != "" && cleanTarget != cleanBase && !strings.HasPrefix(cleanTarget, cleanBase+"/") {
			return "", "", fmt.Errorf("uri escapes store root: %q", target)
		}
		return targetBucket, cleanTarget, nil
	}

	if hasDotDotSegment(target) {
		return "", "", fmt.Errorf("path contains path traversal: %q", target)
	}
	rel := strings.TrimPrefix(target, "/")
	cleanRel := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleanRel == "" || cleanRel == "." {
		return "", "", fmt.Errorf("missing object name in target path %q", target)
	}
	if cleanBase != "" {
		object = cleanBase + "/" + cleanRel
	} else {
		object = cleanRel
	}
	return storeBucket, object, nil
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}
