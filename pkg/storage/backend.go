package storage

import (
	"io"
	"time"
)

type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
	ContentType  string
	Metadata     map[string]string
	// ChecksumAlgorithm/ChecksumValue/ChecksumType describe the persisted
	// additional checksum. They are empty for objects created before checksum
	// support existed or without a requested checksum.
	ChecksumAlgorithm string
	ChecksumValue     string
	ChecksumType      string
}

type BucketInfo struct {
	Name         string
	CreationDate time.Time
}

type ListResult struct {
	Objects        []ObjectInfo
	CommonPrefixes []string
	IsTruncated    bool
	NextToken      string
}

type Range struct {
	Start int64
	End   int64
}

type PutObjectOptions struct {
	ContentType   string
	Metadata      map[string]string
	ContentMD5    []byte
	ContentSHA256 string
	// ChecksumAlgorithm requests that the server compute and persist an
	// additional checksum. ChecksumValue optionally carries the expected
	// standard-base64 digest supplied by the client.
	ChecksumAlgorithm string
	ChecksumValue     string
}

type Backend interface {
	PutObject(bucket, key string, r io.Reader, contentType string) (ObjectInfo, error)
	GetObject(bucket, key string, rng *Range) (io.ReadCloser, ObjectInfo, error)
	HeadObject(bucket, key string) (ObjectInfo, error)
	DeleteObject(bucket, key string) error
	ListObjects(bucket, prefix, delimiter, token string, maxKeys int) (ListResult, error)
	ListBuckets() ([]BucketInfo, error)
}
