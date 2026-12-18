package publisher

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/vault/sdk/logical"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("S3Filesystem", func() {
	var fake *fakeS3
	var fs *S3Filesystem

	BeforeEach(func() {
		fake = newFakeS3()
		fs = newTestS3Filesystem("storage.example.test", fake)
	})

	expectRequestsAcceptedByS3CompatibleStorages := func() {
		GinkgoHelper()

		for _, r := range fake.Requests() {
			req := r.Request
			Expect(req.URL.Scheme).To(Equal("https"), "endpoint without a scheme defaults to https")
			Expect(req.URL.Host).To(Equal("storage.example.test"), "path-style addressing")
			Expect(req.URL.Path).To(HavePrefix("/bucket/"), "path-style addressing")
			Expect(signedHeaders(req)).To(ContainElement("host"), "%s %s is signed", req.Method, req.URL)
			Expect(signedHeaders(req)).NotTo(ContainElement("accept-encoding"), "GCS rewrites Accept-Encoding before verifying the signature")
			Expect(req.Header.Get("Content-Encoding")).NotTo(ContainSubstring("aws-chunked"))
			Expect(req.Header.Get("X-Amz-Content-Sha256")).NotTo(HavePrefix("STREAMING-"))
			for name := range req.Header {
				Expect(strings.ToLower(name)).NotTo(Or(HavePrefix("x-amz-checksum"), Equal("x-amz-trailer"), Equal("x-amz-sdk-checksum-algorithm")))
			}
			if len(r.Body) > 0 {
				Expect(req.Header.Get("Content-Md5")).To(Equal(contentMD5(r.Body)), "%s %s", req.Method, req.URL)
				Expect(signedHeaders(req)).To(ContainElement("content-md5"))
			}
		}
	}

	It("should report a missing object as absent", func() {
		exists, err := fs.IsFileExist(context.Background(), "missing")
		Expect(err).To(Succeed())
		Expect(exists).To(BeFalse())
		Expect(fake.Requests()).To(HaveLen(1))
		expectRequestsAcceptedByS3CompatibleStorages()
	})

	It("should retry a request 3 times", func() {
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests++
			if requests <= 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		DeferCleanup(server.Close)

		exists, err := NewS3Filesystem(S3Options{
			Endpoint:        server.URL,
			Region:          "us-east-1",
			AccessKeyID:     "access-key",
			SecretAccessKey: "secret-key",
			BucketName:      "bucket",
		}, hclog.NewNullLogger()).IsFileExist(context.Background(), "root.json")
		Expect(err).To(Succeed())
		Expect(exists).To(BeTrue())
		Expect(requests).To(Equal(4))
	})

	It("should not duplicate data when a streamed read retries a response body that broke off", func() {
		data := randomBytes(11 * 1024 * 1024)
		fake.objects["bucket/releases/1.0.0/linux-amd64/app"] = data
		fake.interruptedGets = 1

		// A slow writer lets parallel ranges, which the streamed read must not use, arrive out of order.
		var buf bytes.Buffer
		Expect(fs.ReadFileStream(context.Background(), "releases/1.0.0/linux-amd64/app", slowWriter{&buf})).To(Succeed())

		Expect(contentMD5(buf.Bytes())).To(Equal(contentMD5(data)), "streamed data differs from the stored object")
		Expect(requestsWithMethod(fake.Requests(), http.MethodGet)).To(HaveLen(4), "three ranges and one retry")
		expectRequestsAcceptedByS3CompatibleStorages()
	})

	DescribeTable("should fail a read instead of mixing two versions of an object replaced during a retry",
		func(read func(*S3Filesystem, string) error) {
			fake.objects["bucket/releases/1.0.0/linux-amd64/app"] = []byte("abcdef")
			fake.interruptedGets = 1
			fake.replaceAfterInterrupt = []byte("UVWXYZ")

			Expect(read(fs, "releases/1.0.0/linux-amd64/app")).To(MatchError(ContainSubstring("PreconditionFailed")))
			expectRequestsAcceptedByS3CompatibleStorages()

			data, err := fs.ReadFileBytes(context.Background(), "releases/1.0.0/linux-amd64/app")
			Expect(err).To(Succeed())
			Expect(string(data)).To(Equal("UVWXYZ"), "a read that starts after the overwrite sees the new version")
		},
		Entry("ReadFileStream", func(fs *S3Filesystem, path string) error {
			return fs.ReadFileStream(context.Background(), path, &bytes.Buffer{})
		}),
		Entry("ReadFileBytes", func(fs *S3Filesystem, path string) error {
			_, err := fs.ReadFileBytes(context.Background(), path)
			return err
		}),
		Entry("ReadFile", func(fs *S3Filesystem, path string) error {
			return fs.ReadFile(context.Background(), path, manager.NewWriteAtBuffer(nil))
		}),
	)

	It("should fail a read when a retried range ends early", func() {
		fake.objects["bucket/releases/1.0.0/linux-amd64/app"] = []byte("abcdef")
		fake.interruptedGets = 1
		fake.shortRetries = true

		var buf bytes.Buffer
		Expect(fs.ReadFileStream(context.Background(), "releases/1.0.0/linux-amd64/app", &buf)).To(MatchError(ContainSubstring("read 4 bytes of s3 object")))
		Expect(buf.String()).To(Equal("abcd"))
	})

	DescribeTable("should refuse to read an object when HEAD does not say which version and how many bytes to read",
		func(header, expectedError string) {
			fake.objects["bucket/releases/1.0.0/linux-amd64/app"] = []byte("abcdef")
			fake.headWithout = header

			_, err := fs.ReadFileBytes(context.Background(), "releases/1.0.0/linux-amd64/app")
			Expect(err).To(MatchError(ContainSubstring(expectedError)))
			Expect(requestsWithMethod(fake.Requests(), http.MethodGet)).To(BeEmpty())
		},
		Entry("without an ETag", "ETag", "no ETag"),
		Entry("without a Content-Length", "Content-Length", "no Content-Length"),
	)

	It("should read an empty object", func() {
		fake.objects["bucket/releases/1.0.0/linux-amd64/app"] = []byte{}

		data, err := fs.ReadFileBytes(context.Background(), "releases/1.0.0/linux-amd64/app")
		Expect(err).To(Succeed())
		Expect(data).To(BeEmpty())
	})

	It("should abort a multipart upload that fails", func() {
		fake.failingParts = true

		Expect(fs.WriteFileStream(context.Background(), "releases/1.0.0/linux-amd64/app", struct{ io.Reader }{bytes.NewReader(randomBytes(11 * 1024 * 1024))})).To(MatchError(ContainSubstring("InvalidRequest")))

		Expect(requestsWithMethod(fake.Requests(), http.MethodDelete)).To(HaveLen(1))
		expectRequestsAcceptedByS3CompatibleStorages()
	})

	writeStream := func(fs *S3Filesystem, path string, data []byte) error {
		return fs.WriteFileStream(context.Background(), path, struct{ io.Reader }{bytes.NewReader(data)})
	}
	writeBytes := func(fs *S3Filesystem, path string, data []byte) error {
		return fs.WriteFileBytes(context.Background(), path, data)
	}

	DescribeTable("should upload with requests S3-compatible storages accept",
		func(write func(*S3Filesystem, string, []byte) error, size, expectedParts int) {
			data := randomBytes(size)

			Expect(write(fs, "releases/1.0.0/linux-amd64/app", data)).To(Succeed())

			Expect(contentMD5(fake.objects["bucket/releases/1.0.0/linux-amd64/app"])).To(Equal(contentMD5(data)), "stored object differs from the uploaded data")
			parts := 0
			for _, r := range fake.Requests() {
				if r.Request.URL.Query().Has("partNumber") {
					parts++
				}
			}
			Expect(parts).To(Equal(expectedParts))
			expectRequestsAcceptedByS3CompatibleStorages()
		},
		Entry("a stream that cannot seek in a single PUT", writeStream, 1024, 0),
		Entry("a stream that cannot seek in a multipart upload", writeStream, 11*1024*1024, 2),
		Entry("bytes in a single PUT", writeBytes, 1024, 0),
		Entry("bytes in a multipart upload", writeBytes, 11*1024*1024, 2),
	)
})

var _ = Describe("sequentialWriterAt", func() {
	It("should skip bytes already written and refuse a write past them", func() {
		var buf bytes.Buffer
		w := &sequentialWriterAt{Writer: nonEmptyWriter{&buf}}

		Expect(w.WriteAt([]byte("abc"), 0)).To(Equal(3))
		Expect(w.WriteAt([]byte("ab"), 0)).To(Equal(2), "a chunk written before is skipped without an empty write")
		Expect(w.WriteAt([]byte("abc"), 0)).To(Equal(3), "so is a chunk that ends exactly where the written bytes end")
		Expect(w.WriteAt([]byte("bcde"), 1)).To(Equal(4))
		_, err := w.WriteAt([]byte("g"), 6)
		Expect(err).To(MatchError(ContainSubstring("writes must be sequential")))
		Expect(buf.String()).To(Equal("abcde"))
	})
})

var _ = Describe("s3OptionsWithEnvironment", func() {
	It("should take the region from AWS_REGION only when the repository configures none", func() {
		GinkgoT().Setenv("AWS_REGION", "eu-test-1")
		GinkgoT().Setenv("AWS_CA_BUNDLE", "")

		options, err := s3OptionsWithEnvironment(S3Options{})
		Expect(err).To(Succeed())
		Expect(options.Region).To(Equal("eu-test-1"))

		options, err = s3OptionsWithEnvironment(S3Options{Region: "us-west-2"})
		Expect(err).To(Succeed())
		Expect(options.Region).To(Equal("us-west-2"))
	})

	It("should make the S3 client trust the certificates from AWS_CA_BUNDLE", func() {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		DeferCleanup(server.Close)

		options := S3Options{
			Endpoint:        server.URL,
			Region:          "us-east-1",
			AccessKeyID:     "access-key",
			SecretAccessKey: "secret-key",
			BucketName:      "bucket",
		}

		_, err := NewS3Filesystem(options, hclog.NewNullLogger()).IsFileExist(context.Background(), "missing")
		Expect(err).To(MatchError(ContainSubstring("certificate")))

		caBundlePath := filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(caBundlePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600)).To(Succeed())
		GinkgoT().Setenv("AWS_CA_BUNDLE", caBundlePath)

		options, err = s3OptionsWithEnvironment(options)
		Expect(err).To(Succeed())

		exists, err := NewS3Filesystem(options, hclog.NewNullLogger()).IsFileExist(context.Background(), "missing")
		Expect(err).To(Succeed())
		Expect(exists).To(BeFalse())
	})

	It("should open a repository through an endpoint trusted by AWS_CA_BUNDLE in the region from AWS_REGION", func() {
		var regions []string
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			regions = append(regions, strings.Split(r.Header.Get("Authorization"), "/")[2])
			w.WriteHeader(http.StatusNotFound)
		}))
		DeferCleanup(server.Close)

		caBundlePath := filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(caBundlePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600)).To(Succeed())
		GinkgoT().Setenv("AWS_CA_BUNDLE", caBundlePath)
		GinkgoT().Setenv("AWS_REGION", "eu-test-1")

		_, err := NewPublisher(hclog.NewNullLogger()).GetRepository(context.Background(), &logical.InmemStorage{}, RepositoryOptions{
			S3Endpoint:        server.URL,
			S3AccessKeyID:     "access-key",
			S3SecretAccessKey: "secret-key",
			S3BucketName:      "bucket",
		})
		Expect(err).To(MatchError(ErrUninitializedRepositoryKeys), "the repository opened; only the TUF keys are missing")
		Expect(regions).NotTo(BeEmpty())
		Expect(regions).To(HaveEach("eu-test-1"))
	})

	DescribeTable("should fail to open a repository when AWS_CA_BUNDLE is unusable",
		func(content []byte, expectedError string) {
			caBundlePath := filepath.Join(GinkgoT().TempDir(), "ca.pem")
			if content != nil {
				Expect(os.WriteFile(caBundlePath, content, 0o600)).To(Succeed())
			}
			GinkgoT().Setenv("AWS_CA_BUNDLE", caBundlePath)

			_, err := NewPublisher(hclog.NewNullLogger()).GetRepository(context.Background(), &logical.InmemStorage{}, RepositoryOptions{})
			Expect(err).To(MatchError(ContainSubstring(expectedError)))
		},
		Entry("a file without certificates", []byte("not a certificate"), "no PEM certificates found"),
		Entry("a missing file", nil, "read AWS_CA_BUNDLE"),
	)
})
