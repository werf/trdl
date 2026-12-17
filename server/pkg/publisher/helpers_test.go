package publisher

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hashicorp/go-hclog"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/theupdateframework/go-tuf"
)

type memoryFilesystem struct {
	mu    sync.Mutex
	files map[string][]byte
}

var _ Filesystem = (*memoryFilesystem)(nil)

func newMemoryFilesystem() *memoryFilesystem {
	return &memoryFilesystem{files: make(map[string][]byte)}
}

func (fs *memoryFilesystem) IsFileExist(_ context.Context, path string) (bool, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	_, exists := fs.files[path]
	return exists, nil
}

func (fs *memoryFilesystem) ReadFile(ctx context.Context, path string, writer io.WriterAt) error {
	b, err := fs.ReadFileBytes(ctx, path)
	if err != nil {
		return err
	}

	_, err = writer.WriteAt(b, 0)
	return err
}

func (fs *memoryFilesystem) ReadFileStream(ctx context.Context, path string, writer io.Writer) error {
	b, err := fs.ReadFileBytes(ctx, path)
	if err != nil {
		return err
	}

	_, err = writer.Write(b)
	return err
}

func (fs *memoryFilesystem) ReadFileBytes(_ context.Context, path string) ([]byte, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	b, exists := fs.files[path]
	if !exists {
		return nil, fmt.Errorf("file %q not found", path)
	}
	return bytes.Clone(b), nil
}

func (fs *memoryFilesystem) WriteFileBytes(_ context.Context, path string, data []byte) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	fs.files[path] = bytes.Clone(data)
	return nil
}

func (fs *memoryFilesystem) WriteFileStream(ctx context.Context, path string, reader io.Reader) error {
	b, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	return fs.WriteFileBytes(ctx, path, b)
}

type failingWriteFilesystem struct {
	Filesystem
	failingPaths []string
}

func (fs *failingWriteFilesystem) WriteFileBytes(ctx context.Context, path string, data []byte) error {
	if lo.Contains(fs.failingPaths, path) {
		return fmt.Errorf("write %q: injected failure", path)
	}
	return fs.Filesystem.WriteFileBytes(ctx, path, data)
}

func newTestRepository(filesystem Filesystem) *S3Repository {
	GinkgoHelper()

	store := NewNonAtomicTufStore(TufRepoPrivKeys{}, filesystem, hclog.NewNullLogger())
	tufRepo, err := tuf.NewRepo(store)
	Expect(err).To(Succeed())

	repository := &S3Repository{TufStore: store, TufRepo: tufRepo, logger: hclog.NewNullLogger()}
	Expect(repository.Init()).To(Succeed())
	return repository
}

func openTestRepository(filesystem Filesystem, privKeys TufRepoPrivKeys) *S3Repository {
	GinkgoHelper()

	repository := newTestRepository(filesystem)
	Expect(repository.SetPrivKeys(privKeys)).To(Succeed())
	return repository
}

func newInterruptedCommitRepository(failingPath string) (*memoryFilesystem, TufRepoPrivKeys) {
	GinkgoHelper()

	ctx := context.Background()
	filesystem := newMemoryFilesystem()

	repository := newTestRepository(filesystem)
	Expect(repository.GenPrivKeys()).To(Succeed())
	Expect(repository.StageTarget(ctx, "releases/1.0.0/any-any/app", strings.NewReader("1.0.0\n"))).To(Succeed())
	Expect(repository.CommitStaged(ctx)).To(Succeed())
	privKeys := repository.GetPrivKeys()

	interrupted := openTestRepository(&failingWriteFilesystem{Filesystem: filesystem, failingPaths: []string{failingPath}}, privKeys)
	Expect(interrupted.StageTarget(ctx, "releases/1.0.1/any-any/app", strings.NewReader("1.0.1\n"))).To(Succeed())
	Expect(interrupted.CommitStaged(ctx)).To(MatchError(ContainSubstring("injected failure")))

	return filesystem, privKeys
}

type fakeS3Request struct {
	Request *http.Request
	Body    []byte
}

type fakeS3 struct {
	mu                    sync.Mutex
	requests              []fakeS3Request
	objects               map[string][]byte
	parts                 map[int][]byte
	interruptedGets       int
	replaceAfterInterrupt []byte
	shortRetries          bool
	headWithout           string // a header HEAD responses leave out
	failingParts          bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: make(map[string][]byte), parts: make(map[int][]byte)}
}

func (f *fakeS3) Do(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = b
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, fakeS3Request{Request: req, Body: body})

	key := strings.TrimPrefix(req.URL.Path, "/")
	query := req.URL.Query()
	header := http.Header{}

	switch {
	case req.Method == http.MethodHead:
		data, exists := f.objects[key]
		if !exists {
			return fakeS3Response(req, http.StatusNotFound, header, nil), nil
		}
		header.Set("Content-Length", strconv.Itoa(len(data)))
		header.Set("ETag", fakeS3ETag(data))
		header.Del(f.headWithout)
		return fakeS3Response(req, http.StatusOK, header, nil), nil
	case req.Method == http.MethodGet:
		data, exists := f.objects[key]
		if !exists {
			return fakeS3Response(req, http.StatusNotFound, header, []byte("<Error><Code>NoSuchKey</Code></Error>")), nil
		}
		if ifMatch := req.Header.Get("If-Match"); ifMatch != "" && ifMatch != fakeS3ETag(data) {
			return fakeS3Response(req, http.StatusPreconditionFailed, header, []byte("<Error><Code>PreconditionFailed</Code></Error>")), nil
		}
		if len(data) == 0 {
			return fakeS3Response(req, http.StatusRequestedRangeNotSatisfiable, header, []byte("<Error><Code>InvalidRange</Code></Error>")), nil
		}
		var start, end int
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			return nil, fmt.Errorf("parse range %q: %w", req.Header.Get("Range"), err)
		}
		end = min(end, len(data)-1)
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		header.Set("ETag", fakeS3ETag(data))
		chunk := data[start : end+1]
		if f.interruptedGets > 0 {
			f.interruptedGets--
			if f.replaceAfterInterrupt != nil {
				f.objects[key] = f.replaceAfterInterrupt
			}
			response := fakeS3Response(req, http.StatusPartialContent, header, nil)
			response.ContentLength = int64(len(chunk))
			response.Body = io.NopCloser(struct{ io.Reader }{io.MultiReader(bytes.NewReader(chunk[:len(chunk)/2]), errorReader{io.ErrUnexpectedEOF})})
			return response, nil
		}
		if f.shortRetries {
			chunk = chunk[:len(chunk)*2/3]
		}
		return fakeS3Response(req, http.StatusPartialContent, header, chunk), nil
	case req.Method == http.MethodPut && query.Has("uploadId") && f.failingParts:
		return fakeS3Response(req, http.StatusBadRequest, header, []byte("<Error><Code>InvalidRequest</Code></Error>")), nil
	case req.Method == http.MethodPut && query.Has("uploadId"):
		partNumber, err := strconv.Atoi(query.Get("partNumber"))
		if err != nil {
			return nil, fmt.Errorf("parse part number: %w", err)
		}
		f.parts[partNumber] = body
		header.Set("ETag", fmt.Sprintf(`"part-%d"`, partNumber))
		return fakeS3Response(req, http.StatusOK, header, nil), nil
	case req.Method == http.MethodPut:
		f.objects[key] = body
		header.Set("ETag", `"etag"`)
		return fakeS3Response(req, http.StatusOK, header, nil), nil
	case req.Method == http.MethodPost && query.Has("uploads"):
		return fakeS3Response(req, http.StatusOK, header, []byte("<InitiateMultipartUploadResult><UploadId>upload-id</UploadId></InitiateMultipartUploadResult>")), nil
	case req.Method == http.MethodPost && query.Has("uploadId"):
		partNumbers := make([]int, 0, len(f.parts))
		for partNumber := range f.parts {
			partNumbers = append(partNumbers, partNumber)
		}
		sort.Ints(partNumbers)
		var data []byte
		for _, partNumber := range partNumbers {
			data = append(data, f.parts[partNumber]...)
		}
		f.objects[key] = data
		f.parts = make(map[int][]byte)
		return fakeS3Response(req, http.StatusOK, header, []byte(`<CompleteMultipartUploadResult><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)), nil
	case req.Method == http.MethodDelete:
		return fakeS3Response(req, http.StatusNoContent, header, nil), nil
	default:
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
	}
}

func (f *fakeS3) Requests() []fakeS3Request {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]fakeS3Request(nil), f.requests...)
}

func fakeS3ETag(data []byte) string {
	sum := md5.Sum(data)
	return fmt.Sprintf(`"%x"`, sum)
}

func fakeS3Response(req *http.Request, statusCode int, header http.Header, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    statusCode,
		Header:        header,
		Body:          io.NopCloser(struct{ io.Reader }{bytes.NewReader(body)}),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

type slowWriter struct {
	io.Writer
}

func (w slowWriter) Write(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	return w.Writer.Write(p)
}

// nonEmptyWriter fails empty writes, which some writers, such as an io.Pipe read through bufio, treat as no progress.
type nonEmptyWriter struct {
	io.Writer
}

func (w nonEmptyWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, errors.New("empty write")
	}
	return w.Writer.Write(p)
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func signedHeaders(req *http.Request) []string {
	_, signed, found := strings.Cut(req.Header.Get("Authorization"), "SignedHeaders=")
	if !found {
		return nil
	}
	signed, _, _ = strings.Cut(signed, ",")
	return strings.Split(signed, ";")
}

func contentMD5(body []byte) string {
	sum := md5.Sum(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func newTestS3Filesystem(endpoint string, httpClient s3.HTTPClient) *S3Filesystem {
	fs := NewS3Filesystem(S3Options{
		Endpoint:        endpoint,
		Region:          "us-east-1",
		AccessKeyID:     "access-key",
		SecretAccessKey: "secret-key",
		BucketName:      "bucket",
	}, hclog.NewNullLogger())
	fs.Client = s3.New(fs.Client.Options(), func(o *s3.Options) {
		o.HTTPClient = httpClient
	})
	return fs
}

func randomBytes(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rand.N(256))
	}
	return data
}

func requestsWithMethod(requests []fakeS3Request, method string) []fakeS3Request {
	return lo.Filter(requests, func(r fakeS3Request, _ int) bool {
		return r.Request.Method == method
	})
}
