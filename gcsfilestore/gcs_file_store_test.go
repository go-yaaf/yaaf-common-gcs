package gcsfilestore

import (
	"context"
	"errors"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
)

func TestGcsFileStore_ListAndApply(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.putObject("my-bucket", "root.txt", []byte("root"))
	srv.putObject("my-bucket", "dir/a.txt", []byte("aaa"))
	srv.putObject("my-bucket", "dir/b.log", []byte("bbb"))
	srv.putObject("my-bucket", "dir/empty.txt", []byte{})
	srv.putObject("my-bucket", "dir2/c.txt", []byte("ccc"))

	// Bucket-root store (no trailing slash)
	rootStore := NewGcsFileStore("gs://my-bucket")
	defer func() { _ = rootStore.Close() }()
	files, err := rootStore.List(ctx, "")
	if err != nil {
		t.Fatalf("root List failed: %v", err)
	}
	// 4 non-empty objects (empty.txt skipped per approved behavior)
	if len(files) != 4 {
		t.Fatalf("root List got %d files, want 4", len(files))
	}

	// Bucket-root store (with trailing slash)
	rootSlashStore := NewGcsFileStore("gs://my-bucket/")
	defer func() { _ = rootSlashStore.Close() }()
	files, err = rootSlashStore.List(ctx, `\.txt$`)
	if err != nil {
		t.Fatalf("root slash List failed: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("root slash filtered List got %d files, want 3", len(files))
	}

	// Prefixed store (without and with trailing slash)
	for _, storeURI := range []string{"gs://my-bucket/dir", "gs://my-bucket/dir/"} {
		store := NewGcsFileStore(storeURI)
		files, err := store.List(ctx, `\.txt$`)
		if err != nil {
			t.Fatalf("List(%q) failed: %v", storeURI, err)
		}
		if len(files) != 1 || files[0].URI() != "gs://my-bucket/dir/a.txt" {
			t.Fatalf("List(%q) = %v, want [gs://my-bucket/dir/a.txt]", storeURI, files)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close(%q) failed: %v", storeURI, err)
		}
	}

	// Invalid regex returns error
	if err := rootStore.Apply(ctx, "[", func(string) {}); err == nil {
		t.Fatalf("expected error for invalid regex")
	}

	// Nil action is a no-op
	if err := rootStore.Apply(ctx, "", nil); err != nil {
		t.Fatalf("expected nil action to succeed, got: %v", err)
	}

	// Cancelled context returns error
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := rootStore.Apply(cancelledCtx, "", func(string) {}); err == nil {
		t.Fatalf("expected error for cancelled context")
	}
}

func TestGcsFileStore_ExistsDeleteAndConfinement(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.putObject("my-bucket", "dir/ok.txt", []byte("ok"))
	srv.putObject("my-bucket", "dir/sub/nested.txt", []byte("nested"))
	srv.putObject("my-bucket", "dir2/sibling.txt", []byte("sibling"))
	srv.putObject("my-bucket", "other/secret.txt", []byte("secret"))
	srv.putObject("other-bucket", "dir/secret.txt", []byte("secret"))

	store := NewGcsFileStore("gs://my-bucket/dir")
	defer func() { _ = store.Close() }()

	// Allowed Exists forms
	for _, allowed := range []string{
		"ok.txt",
		"/ok.txt",
		"sub/nested.txt",
		"gs://my-bucket/dir/ok.txt",
		"gcs://my-bucket/dir/sub/nested.txt",
	} {
		if !store.Exists(ctx, allowed) {
			t.Fatalf("expected Exists(%q) to be true", allowed)
		}
	}

	// Disallowed / escaping URIs must be rejected by both Exists and Delete
	for _, disallowed := range []string{
		"",
		"../other/secret.txt",
		"sub/../../other/secret.txt",
		"../dir2/sibling.txt",
		"gs://other-bucket/dir/secret.txt",
		"gs://my-bucket/other/secret.txt",
		"gs://my-bucket/dir2/sibling.txt",
		"gs://my-bucket/dir/../dir2/sibling.txt",
		"http://my-bucket/dir/ok.txt",
		"file:///my-bucket/dir/ok.txt",
		"dir/ok\x00.txt",
	} {
		if store.Exists(ctx, disallowed) {
			t.Fatalf("expected Exists(%q) to be false", disallowed)
		}
		if err := store.Delete(ctx, disallowed); err == nil {
			t.Fatalf("expected Delete(%q) to fail", disallowed)
		}
	}

	// Ensure outside objects were never deleted
	if _, ok := srv.getObject("my-bucket", "dir2/sibling.txt"); !ok {
		t.Fatalf("sibling object must not be deleted")
	}
	if _, ok := srv.getObject("my-bucket", "other/secret.txt"); !ok {
		t.Fatalf("other prefix object must not be deleted")
	}
	if _, ok := srv.getObject("other-bucket", "dir/secret.txt"); !ok {
		t.Fatalf("other bucket object must not be deleted")
	}

	// Valid Delete
	if err := store.Delete(ctx, "ok.txt"); err != nil {
		t.Fatalf("Delete(ok.txt) failed: %v", err)
	}
	if store.Exists(ctx, "ok.txt") {
		t.Fatalf("expected ok.txt to be deleted")
	}
	if err := store.Delete(ctx, "gs://my-bucket/dir/sub/nested.txt"); err != nil {
		t.Fatalf("Delete full URI failed: %v", err)
	}
	if store.Exists(ctx, "sub/nested.txt") {
		t.Fatalf("expected sub/nested.txt to be deleted")
	}
}

func TestGcsFileStore_CloseIdempotentAndConcurrent(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.putObject("my-bucket", "dir/a.txt", []byte("a"))
	srv.putObject("my-bucket", "dir/b.txt", []byte("b"))

	store := NewGcsFileStore("gs://my-bucket/dir")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = store.List(ctx, "")
			_ = store.Exists(ctx, "a.txt")
			_ = store.Exists(ctx, "missing.txt")
		}()
	}
	wg.Wait()

	if err := store.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got: %v", err)
	}
}

func TestGcsFileStore_WithClientAndMaxReadSize(t *testing.T) {
	srv := newMockGCSServer(t)
	ctx := context.Background()

	srv.putObject("my-bucket", "dir/large.txt", []byte("0123456789abcdef"))

	cli, err := storage.NewClient(ctx)
	if err != nil {
		t.Fatalf("storage.NewClient failed: %v", err)
	}
	defer func() { _ = cli.Close() }()

	store := NewGcsFileStore("gs://my-bucket/dir", WithClient(cli), WithMaxReadSize(8))
	files, err := store.List(ctx, `\.txt$`)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("List got %d files, want 1", len(files))
	}
	if files[0].URI() != "gs://my-bucket/dir/large.txt" {
		t.Fatalf("URI = %q, want %q", files[0].URI(), "gs://my-bucket/dir/large.txt")
	}

	// Store Close must not close the caller-supplied client
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close failed: %v", err)
	}

	// Propagated MaxReadSize must still be enforced, and injected client must still work
	if _, err := files[0].ReadAll(ctx); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge from listed file, got: %v", err)
	}
	if err := files[0].Close(); err != nil {
		t.Fatalf("files[0].Close failed: %v", err)
	}

	// Verify shared client is still usable on a second store
	store2 := NewGcsFileStore("gs://my-bucket/dir", WithClient(cli))
	defer func() { _ = store2.Close() }()
	if !store2.Exists(ctx, "large.txt") {
		t.Fatalf("expected shared client to remain usable after store.Close()")
	}
}
