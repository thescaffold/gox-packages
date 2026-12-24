package s3_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/s3"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/s3/s3test"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/storetest"
)

// Cloudflare R2 refuses x-amz-checksum-sha256 on UploadPart (501): the whole contract holds without it.
func TestContract_RefusedPartChecksums(t *testing.T) {
	storetest.Run(t, storetest.Config{
		New: func(t *testing.T) objectstore.ObjectStore {
			srv := s3test.New(bucket, ak, sk, region)
			srv.NoPartChecksums, srv.RefusePartChecksums = true, true
			t.Cleanup(srv.Close)
			return newStore(t, srv, nil)
		},
		PresignSecret: secret,
		MaxObjectSize: 8 << 20,
		LargeBytes:    8 << 20,
	})
}

// A bucket with a retention lock refuses the stamp on an object put in parts; the object is whole.
func TestPutInPartsIntoALockedBucket(t *testing.T) {
	srv := s3test.New(bucket, ak, sk, region)
	srv.NoPartChecksums, srv.RefusePartChecksums, srv.LockObjects = true, true, true
	defer srv.Close()
	s := newStore(t, srv, func(c *s3.Config) { c.PartSize = 1 << 20 })
	data := bytes.Repeat([]byte("backup"), 600_000) // over three parts
	if _, err := s.Put(context.Background(), "b/one.tar.gz", bytes.NewReader(data), objectstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	rc, info, err := s.Get(context.Background(), "b/one.tar.gz", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if got, _ := io.ReadAll(rc); !bytes.Equal(got, data) || info.Size != int64(len(data)) {
		t.Fatalf("read back %d bytes of %d", len(got), len(data))
	}
}
