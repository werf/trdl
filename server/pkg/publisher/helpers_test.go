package publisher

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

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
