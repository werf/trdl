package publisher

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/hashicorp/go-hclog"
)

type S3Options struct {
	Endpoint        string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	BucketName      string
	RootCAs         *x509.CertPool
}

// s3OptionsWithEnvironment applies AWS_REGION and AWS_CA_BUNDLE the way aws-sdk-go v1 sessions did.
func s3OptionsWithEnvironment(options S3Options) (S3Options, error) {
	if options.Region == "" {
		options.Region = os.Getenv("AWS_REGION")
	}

	caBundlePath := os.Getenv("AWS_CA_BUNDLE")
	if caBundlePath == "" {
		return options, nil
	}

	caBundle, err := os.ReadFile(caBundlePath)
	if err != nil {
		return S3Options{}, fmt.Errorf("read AWS_CA_BUNDLE: %w", err)
	}

	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(caBundle) {
		return S3Options{}, fmt.Errorf("parse AWS_CA_BUNDLE %q: no PEM certificates found", caBundlePath)
	}
	options.RootCAs = rootCAs

	return options, nil
}

type S3Filesystem struct {
	Client     *s3.Client
	BucketName string

	logger hclog.Logger
}

func NewS3Filesystem(options S3Options, logger hclog.Logger) *S3Filesystem {
	endpoint := options.Endpoint
	// aws-sdk-go v1 defaulted to https for an endpoint without a scheme; v2 requires a full URL.
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}

	awsConfig := aws.Config{
		Region:      options.Region,
		Credentials: credentials.NewStaticCredentialsProvider(options.AccessKeyID, options.SecretAccessKey, ""),
		// aws-sdk-go v1 retried a failed request 3 times; v2 makes 3 attempts in total by default.
		RetryMaxAttempts: 4,
		// Default request checksums are not supported by many S3-compatible storages (e.g. GCS), and aws-sdk-go v1 did not send them.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if options.RootCAs != nil {
		awsConfig.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(transport *http.Transport) {
			transport.TLSClientConfig.RootCAs = options.RootCAs
		})
	}

	client := s3.NewFromConfig(awsConfig, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = !strings.Contains(endpoint, "s3.amazonaws.com")
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			// The middleware signs "Accept-Encoding: identity", which GCS rewrites before verifying the signature.
			if _, err := stack.Finalize.Remove("DisableAcceptEncodingGzip"); err != nil {
				return fmt.Errorf("remove accept-encoding middleware: %w", err)
			}
			return smithyhttp.AddContentChecksumMiddleware(stack)
		})
	})

	return &S3Filesystem{Client: client, BucketName: options.BucketName, logger: logger}
}

func (fs *S3Filesystem) IsFileExist(ctx context.Context, path string) (bool, error) {
	_, err := fs.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &fs.BucketName,
		Key:    &path,
	})
	fs.logger.Debug(fmt.Sprintf("-- S3Filesystem.IsFileExist %q err=%v", path, err))
	if err != nil {
		var notFound *types.NotFound
		if errors.As(err, &notFound) {
			return false, nil
		}
		return false, fmt.Errorf("error heading s3 object by key %q: %w", path, err)
	}

	return true, nil
}

// download pins the object version seen by HEAD: the downloader retries the first range without If-Match, so an
// object replaced during that retry would otherwise be read as a mix of two versions. It also fails when the ranges
// add up to fewer bytes than HEAD reported, as when a retried range ends early without an error.
func (fs *S3Filesystem) download(ctx context.Context, path string, writerAt io.WriterAt, concurrency int) (int64, error) {
	head, err := fs.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &fs.BucketName,
		Key:    &path,
	})
	if err != nil {
		return 0, fmt.Errorf("head s3 object %q: %w", path, err)
	}
	if aws.ToString(head.ETag) == "" {
		return 0, fmt.Errorf("head s3 object %q: no ETag to pin the object version", path)
	}
	if head.ContentLength == nil {
		return 0, fmt.Errorf("head s3 object %q: no Content-Length to check the read against", path)
	}

	downloader := manager.NewDownloader(fs.Client, func(d *manager.Downloader) {
		d.Concurrency = concurrency
	})

	numBytes, err := downloader.Download(ctx, writerAt, &s3.GetObjectInput{
		Bucket:  &fs.BucketName,
		Key:     &path,
		IfMatch: head.ETag,
	})
	if err != nil {
		return numBytes, err
	}
	if numBytes != *head.ContentLength {
		return numBytes, fmt.Errorf("read %d bytes of s3 object %q, HEAD reported %d", numBytes, path, *head.ContentLength)
	}

	return numBytes, nil
}

func (fs *S3Filesystem) ReadFile(ctx context.Context, path string, writerAt io.WriterAt) error {
	numBytes, err := fs.download(ctx, path, writerAt, manager.DefaultDownloadConcurrency)
	if err != nil {
		return fmt.Errorf("unable to download item %q: %w", path, err)
	}

	fs.logger.Debug(fmt.Sprintf("Downloaded %q %d bytes", path, numBytes))

	return nil
}

// sequentialWriterAt requires a downloader with Concurrency 1. When the downloader retries a part whose body broke
// off, it writes the part again from its start; the bytes Writer already received are skipped.
type sequentialWriterAt struct {
	Writer  io.Writer
	written int64
}

func (w *sequentialWriterAt) WriteAt(p []byte, offset int64) (int, error) {
	if offset > w.written {
		return 0, fmt.Errorf("write at offset %d after %d written bytes: writes must be sequential", offset, w.written)
	}

	skip := w.written - offset
	if skip >= int64(len(p)) {
		return len(p), nil
	}
	n, err := w.Writer.Write(p[skip:])
	w.written += int64(n)

	return int(skip) + n, err
}

func (fs *S3Filesystem) ReadFileStream(ctx context.Context, path string, writer io.Writer) error {
	numBytes, err := fs.download(ctx, path, &sequentialWriterAt{Writer: writer}, 1)
	if err != nil {
		return fmt.Errorf("unable to download item %q: %w", path, err)
	}

	fs.logger.Debug(fmt.Sprintf("-- S3Filesystem.ReadFileStream downloaded %q %d bytes", path, numBytes))

	return nil
}

func (fs *S3Filesystem) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	buf := manager.NewWriteAtBuffer([]byte{})

	numBytes, err := fs.download(ctx, path, buf, manager.DefaultDownloadConcurrency)
	if err != nil {
		return nil, fmt.Errorf("unable to download item %q: %w", path, err)
	}

	fs.logger.Debug(fmt.Sprintf("-- S3Filesystem.ReadFileBytes downloaded %q %d bytes", path, numBytes))

	return buf.Bytes(), nil
}

func (fs *S3Filesystem) WriteFileBytes(ctx context.Context, path string, data []byte) error {
	return fs.WriteFileStream(ctx, path, bytes.NewReader(data))
}

func (fs *S3Filesystem) WriteFileStream(ctx context.Context, path string, data io.Reader) error {
	cacheControl := "no-store"

	uploader := manager.NewUploader(fs.Client, func(u *manager.Uploader) {
		u.LeavePartsOnError = false
		u.PartSize = 1024 * 1024 * 10
		u.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	upParams := &s3.PutObjectInput{
		Bucket:       &fs.BucketName,
		Key:          &path,
		Body:         data,
		CacheControl: &cacheControl,
	}

	result, err := uploader.Upload(ctx, upParams)
	if err != nil {
		return fmt.Errorf("error uploading %q: %w", path, err)
	}

	fs.logger.Debug(fmt.Sprintf("Uploaded %q", result.Location))

	return nil
}
