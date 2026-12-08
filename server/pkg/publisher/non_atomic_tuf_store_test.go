package publisher

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
)

var _ = Describe("NonAtomicTufStore", func() {
	DescribeTable("should leave the first release unlisted when a root write fails, so that releasing it again stores the root",
		func(failingPath string) {
			ctx := context.Background()
			filesystem := newMemoryFilesystem()

			interrupted := newTestRepository(&failingWriteFilesystem{Filesystem: filesystem, failingPaths: []string{failingPath}})
			Expect(interrupted.GenPrivKeys()).To(Succeed())
			Expect(interrupted.StageTarget(ctx, "releases/1.0.0/any-any/app", strings.NewReader("1.0.0\n"))).To(Succeed())
			Expect(interrupted.CommitStaged(ctx)).To(MatchError(ContainSubstring("injected failure")))
			privKeys := interrupted.GetPrivKeys()

			retried := openTestRepository(filesystem, privKeys)
			Expect(retried.GetTargets(ctx)).To(BeEmpty())
			Expect(retried.GetTimestampVersion(ctx)).To(BeZero())

			Expect(retried.StageTarget(ctx, "releases/1.0.0/any-any/app", strings.NewReader("1.0.0\n"))).To(Succeed())
			Expect(retried.CommitStaged(ctx)).To(Succeed())
			Expect(filesystem.IsFileExist(ctx, "root.json")).To(BeTrue())
			Expect(filesystem.IsFileExist(ctx, "1.root.json")).To(BeTrue())

			completed := openTestRepository(filesystem, privKeys)
			Expect(completed.GetTargets(ctx)).To(ContainElement("releases/1.0.0/any-any/app"))
			Expect(completed.GetTimestampVersion(ctx)).To(Equal(int64(1)))
		},
		Entry("root.json not stored", "root.json"),
		Entry("1.root.json not stored", "1.root.json"),
	)

	DescribeTable("should keep the timestamp version of an interrupted commit until the commit is completed",
		func(failingPath string) {
			ctx := context.Background()
			filesystem, privKeys := newInterruptedCommitRepository(failingPath)

			reopened := openTestRepository(filesystem, privKeys)
			Expect(reopened.GetTargets(ctx)).To(ContainElement("releases/1.0.1/any-any/app"))
			Expect(reopened.GetTimestampVersion(ctx)).To(Equal(int64(1)))

			Expect(reopened.CommitStaged(ctx)).To(Succeed())
			completed := openTestRepository(filesystem, privKeys)
			Expect(completed.GetTargets(ctx)).To(ContainElement("releases/1.0.1/any-any/app"))
			Expect(completed.GetTimestampVersion(ctx)).To(Equal(int64(2)))
		},
		Entry("only targets.json stored", "snapshot.json"),
		Entry("targets.json and snapshot.json stored", "timestamp.json"),
	)

	DescribeTable("should complete a commit without a new snapshot.json only when the stored snapshot.json covers the stored targets.json",
		func(failingPath string, expectCommit types.GomegaMatcher, expectedTimestampVersion int64) {
			ctx := context.Background()
			filesystem, privKeys := newInterruptedCommitRepository(failingPath)

			reopened := openTestRepository(filesystem, privKeys)
			Expect(reopened.TufRepo.Timestamp()).To(Succeed())
			Expect(reopened.TufRepo.Commit()).To(expectCommit)
			Expect(openTestRepository(filesystem, privKeys).GetTimestampVersion(ctx)).To(Equal(expectedTimestampVersion))
		},
		Entry("only targets.json stored", "snapshot.json", MatchError(ContainSubstring("invalid targets.json in snapshot.json")), int64(1)),
		Entry("targets.json and snapshot.json stored", "timestamp.json", Succeed(), int64(2)),
	)
})
