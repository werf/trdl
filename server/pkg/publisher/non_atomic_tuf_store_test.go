package publisher

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/werf/trdl/server/pkg/util"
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

	It("should publish no targets.json before the first commit", func() {
		version, isKnown, err := newTestRepository(newMemoryFilesystem()).GetPublishedTargetsVersion(context.Background())
		Expect(err).To(Succeed())
		Expect(isKnown).To(BeTrue())
		Expect(version).To(BeZero())
	})

	DescribeTable("should tell the targets.json version published by the stored timestamp.json of an interrupted commit",
		func(failingPath string, expectedVersion int64, expectedIsKnown bool) {
			ctx := context.Background()
			filesystem, privKeys := newInterruptedCommitRepository(failingPath)

			reopened := openTestRepository(filesystem, privKeys)
			version, isKnown, err := reopened.GetPublishedTargetsVersion(ctx)
			Expect(err).To(Succeed())
			Expect(isKnown).To(Equal(expectedIsKnown))
			Expect(version).To(Equal(expectedVersion))

			Expect(reopened.CommitStaged(ctx)).To(Succeed())
			version, isKnown, err = openTestRepository(filesystem, privKeys).GetPublishedTargetsVersion(ctx)
			Expect(err).To(Succeed())
			Expect(isKnown).To(BeTrue())
			Expect(version).To(Equal(int64(2)))
		},
		Entry("only targets.json stored", "snapshot.json", int64(1), true),
		Entry("targets.json and snapshot.json stored", "timestamp.json", int64(0), false),
	)

	It("should leave an interrupted commit unpublished when a handle loaded before it rotates timestamp.json", func() {
		ctx := context.Background()
		filesystem := newMemoryFilesystem()

		repository := newTestRepository(filesystem)
		Expect(repository.GenPrivKeys()).To(Succeed())
		Expect(repository.StageTarget(ctx, "releases/1.0.0/any-any/app", strings.NewReader("1.0.0\n"))).To(Succeed())
		Expect(repository.CommitStaged(ctx)).To(Succeed())
		// root.json expires with the last generated key, in a day: rotate it now so that hours later only timestamp.json is due.
		Expect(repository.UpdateTimestamps(ctx, util.NewFixedClock(time.Now()))).To(Succeed())
		privKeys := repository.GetPrivKeys()

		stale := openTestRepository(filesystem, privKeys)

		interrupted := openTestRepository(&failingWriteFilesystem{Filesystem: filesystem, failingPaths: []string{"snapshot.json"}}, privKeys)
		Expect(interrupted.StageTarget(ctx, "releases/1.0.1/any-any/app", strings.NewReader("1.0.1\n"))).To(Succeed())
		pendingTargetsVersion, err := interrupted.GetTargetsVersion(ctx)
		Expect(err).To(Succeed())
		timestampVersion, err := interrupted.GetTimestampVersion(ctx)
		Expect(err).To(Succeed())
		Expect(interrupted.CommitStaged(ctx)).To(MatchError(ContainSubstring("injected failure")))

		Expect(stale.UpdateTimestamps(ctx, util.NewFixedClock(time.Now().Add(5*time.Hour)))).To(Succeed())

		reopened := openTestRepository(filesystem, privKeys)
		Expect(reopened.GetTargets(ctx)).To(ContainElement("releases/1.0.1/any-any/app"))
		Expect(reopened.GetTimestampVersion(ctx)).To(BeNumerically(">", timestampVersion))
		publishedTargetsVersion, isKnown, err := reopened.GetPublishedTargetsVersion(ctx)
		Expect(err).To(Succeed())
		Expect(isKnown).To(BeTrue())
		Expect(publishedTargetsVersion).To(BeNumerically("<", pendingTargetsVersion))

		Expect(reopened.CommitStaged(ctx)).To(Succeed())
		publishedTargetsVersion, isKnown, err = openTestRepository(filesystem, privKeys).GetPublishedTargetsVersion(ctx)
		Expect(err).To(Succeed())
		Expect(isKnown).To(BeTrue())
		Expect(publishedTargetsVersion).To(Equal(pendingTargetsVersion))
	})
})
