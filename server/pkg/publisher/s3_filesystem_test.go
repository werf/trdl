package publisher

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"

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
			Expect(signedHeaders(req)).NotTo(ContainElement("accept-encoding"), "GCS rewrites Accept-Encoding before verifying the signature")
			Expect(req.Header.Get("Content-Encoding")).NotTo(ContainSubstring("aws-chunked"))
			Expect(req.Header.Get("X-Amz-Content-Sha256")).NotTo(HavePrefix("STREAMING-"))
			for name := range req.Header {
				Expect(strings.ToLower(name)).NotTo(Or(HavePrefix("x-amz-checksum"), Equal("x-amz-trailer"), Equal("x-amz-sdk-checksum-algorithm")))
			}
			if req.Method == http.MethodPut {
				Expect(req.Header.Get("Content-Md5")).To(Equal(contentMD5(r.Body)))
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

	DescribeTable("should upload a stream that cannot seek with requests S3-compatible storages accept",
		func(size, expectedParts int) {
			data := make([]byte, size)
			for i := range data {
				data[i] = byte(rand.N(256))
			}

			Expect(fs.WriteFileStream(context.Background(), "releases/1.0.0/linux-amd64/app", struct{ io.Reader }{bytes.NewReader(data)})).To(Succeed())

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
		Entry("in a single PUT", 1024, 0),
		Entry("in a multipart upload", 11*1024*1024, 2),
	)
})
