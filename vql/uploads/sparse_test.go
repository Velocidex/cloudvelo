package uploads

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"testing"
	"time"

	"www.velocidex.com/golang/velociraptor/accessors"
	actions_proto "www.velocidex.com/golang/velociraptor/actions/proto"
	"www.velocidex.com/golang/velociraptor/uploads"
	"www.velocidex.com/golang/velociraptor/vtesting/assert"
	"www.velocidex.com/golang/vfilter"
)

const (
	nullSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	nullMD5    = "d41d8cd98f00b204e9800998ecf8427e"
)

type fakeUploader struct {
	md5_sum hash.Hash
	sha_sum hash.Hash
	index   *actions_proto.Index

	put_err error
}

func newFakeUploader() *fakeUploader {
	return &fakeUploader{md5_sum: md5.New(), sha_sum: sha256.New()}
}

func (self *fakeUploader) New(context.Context, vfilter.Scope,
	*accessors.OSPath, string, *accessors.OSPath,
	time.Time, time.Time, time.Time, time.Time,
	int64, string) (CloudUploader, error) {
	return newFakeUploader(), nil
}

func (self *fakeUploader) write(buf []byte) error {
	if self.put_err != nil {
		return self.put_err
	}
	self.md5_sum.Write(buf)
	self.sha_sum.Write(buf)
	return nil
}

func (self *fakeUploader) PutWhole(buf []byte) error { return self.write(buf) }
func (self *fakeUploader) Put(buf []byte) error      { return self.write(buf) }
func (self *fakeUploader) Commit()                   {}
func (self *fakeUploader) Close() error              { return nil }

func (self *fakeUploader) SetIndex(index *actions_proto.Index) {
	self.index = index
}

func (self *fakeUploader) GetVQLResponse() *uploads.UploadResponse {
	return &uploads.UploadResponse{
		Sha256: hex.EncodeToString(self.sha_sum.Sum(nil)),
		Md5:    hex.EncodeToString(self.md5_sum.Sum(nil)),
	}
}

type fakeRangeReader struct {
	data   []byte
	ranges []uploads.Range
	pos    int64
}

func (self *fakeRangeReader) Ranges() []uploads.Range { return self.ranges }

func (self *fakeRangeReader) Seek(offset int64, whence int) (int64, error) {
	self.pos = offset
	return offset, nil
}

func (self *fakeRangeReader) Read(buf []byte) (int, error) {
	if self.pos >= int64(len(self.data)) {
		return 0, io.EOF
	}
	n := copy(buf, self.data[self.pos:])
	self.pos += int64(n)
	return n, nil
}

func patternBytes(length int) []byte {
	res := make([]byte, length)
	for i := range res {
		res[i] = byte(i*7 + 3)
	}
	return res
}

func expectedHashes(data []byte, ranges []uploads.Range) (string, string) {
	md5_sum := md5.New()
	sha_sum := sha256.New()
	for _, rng := range ranges {
		if rng.IsSparse {
			continue
		}
		md5_sum.Write(data[rng.Offset : rng.Offset+rng.Length])
		sha_sum.Write(data[rng.Offset : rng.Offset+rng.Length])
	}
	return hex.EncodeToString(sha_sum.Sum(nil)),
		hex.EncodeToString(md5_sum.Sum(nil))
}

func uploadSparseFixture(t *testing.T, data []byte, ranges []uploads.Range) (
	*uploads.UploadResponse, *fakeUploader, error) {
	uploader := newFakeUploader()
	idx_uploader := newFakeUploader()
	reader := &fakeRangeReader{data: data, ranges: ranges}

	resp, err := UploadSparse(context.Background(),
		accessors.MustNewGenericOSPath("/file"),
		idx_uploader, uploader, reader)
	return resp, uploader, err
}

func TestUploadSparseHashesSmallFile(t *testing.T) {
	data := patternBytes(3000)
	ranges := []uploads.Range{
		{Offset: 0, Length: 1000},
		{Offset: 1000, Length: 1000, IsSparse: true},
		{Offset: 2000, Length: 1000},
	}

	resp, uploader, err := uploadSparseFixture(t, data, ranges)
	assert.NoError(t, err)

	sha, md := expectedHashes(data, ranges)
	assert.NotEqual(t, nullSHA256, sha)
	assert.Equal(t, sha, resp.Sha256)
	assert.Equal(t, md, resp.Md5)
	assert.NotEqual(t, nullSHA256, resp.Sha256)
	assert.NotEqual(t, nullMD5, resp.Md5)
	assert.Equal(t, uint64(3000), resp.Size)
	assert.Equal(t, uint64(2000), resp.StoredSize)
	assert.NotNil(t, uploader.index)
}

func TestUploadSparseHashesMultipartFile(t *testing.T) {
	data := patternBytes(BUFF_SIZE*2 + 12345)
	ranges := []uploads.Range{
		{Offset: 0, Length: int64(BUFF_SIZE) + 500},
		{Offset: int64(BUFF_SIZE) + 500, Length: 4096, IsSparse: true},
		{Offset: int64(BUFF_SIZE) + 4596,
			Length: int64(len(data)) - int64(BUFF_SIZE) - 4596},
	}

	resp, _, err := uploadSparseFixture(t, data, ranges)
	assert.NoError(t, err)

	sha, md := expectedHashes(data, ranges)
	assert.Equal(t, sha, resp.Sha256)
	assert.Equal(t, md, resp.Md5)
}

func TestUploadSparseSurfacesFinalPutError(t *testing.T) {
	uploader := newFakeUploader()
	uploader.put_err = errors.New("upload failed")
	reader := &fakeRangeReader{
		data:   patternBytes(100),
		ranges: []uploads.Range{{Offset: 0, Length: 100}},
	}

	resp, err := UploadSparse(context.Background(),
		accessors.MustNewGenericOSPath("/file"),
		newFakeUploader(), uploader, reader)
	assert.Error(t, err)
	assert.Nil(t, resp)
}
