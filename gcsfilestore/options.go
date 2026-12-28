package gcsfilestore

import (
	"errors"

	"cloud.google.com/go/storage"
)

// DefaultMaxReadSize is the default upper bound (100 MiB) on the number of bytes
// ReadAll will load into memory. Override it with WithMaxReadSize.
const DefaultMaxReadSize int64 = 100 << 20

// ErrFileTooLarge is returned by ReadAll when the object exceeds the configured maximum read size.
var ErrFileTooLarge = errors.New("gcs file exceeds maximum read size")

type options struct {
	client         *storage.Client
	maxReadSize    int64
	maxReadSizeSet bool
}

// Option configures a GcsFile or GcsFileStore.
type Option func(*options)

// WithClient configures a caller-managed *storage.Client.
// When provided, Close on the resulting GcsFile or GcsFileStore does not close the client.
func WithClient(client *storage.Client) Option {
	return func(o *options) {
		o.client = client
	}
}

// WithMaxReadSize sets the maximum number of bytes ReadAll will load into memory.
// Values less than or equal to zero disable the limit.
// When passed to NewGcsFileStore, the limit is propagated to files returned by List.
func WithMaxReadSize(limit int64) Option {
	return func(o *options) {
		o.maxReadSize = limit
		o.maxReadSizeSet = true
	}
}

func applyOptions(opts []Option) options {
	var cfg options
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if !cfg.maxReadSizeSet {
		cfg.maxReadSize = DefaultMaxReadSize
	}
	return cfg
}
