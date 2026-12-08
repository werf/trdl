package publisher

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("NonAtomicTufStore", func() {
	DescribeTable("should not report an interrupted commit as committed until it is completed",
		func(persistSnapshot bool, failingPaths []string) {
			ctx := context.Background()
			filesystem := newMemoryFilesystem()

			repository := newTestRepository(filesystem)
			Expect(repository.GenPrivKeys()).To(Succeed())
			Expect(repository.StageTarget(ctx, "releases/1.0.0/any-any/app", strings.NewReader("1.0.0\n"))).To(Succeed())
			Expect(repository.CommitStaged(ctx)).To(Succeed())
			Expect(repository.IsCommitted(ctx)).To(BeTrue())
			privKeys := repository.GetPrivKeys()

			interrupted := openTestRepository(&failingWriteFilesystem{Filesystem: filesystem, failingPaths: failingPaths}, privKeys)
			Expect(interrupted.StageTarget(ctx, "releases/1.0.1/any-any/app", strings.NewReader("1.0.1\n"))).To(Succeed())
			if persistSnapshot {
				Expect(interrupted.TufRepo.Snapshot()).To(Succeed())
			}
			// Commit writes the staged manifests in map order, so the manifests that precede the failure are persisted up front.
			Expect(interrupted.TufStore.Commit(false, nil, nil)).To(Succeed())
			Expect(interrupted.CommitStaged(ctx)).To(MatchError(ContainSubstring("injected failure")))

			reopened := openTestRepository(filesystem, privKeys)
			Expect(reopened.GetTargets(ctx)).To(ContainElement("releases/1.0.1/any-any/app"))
			Expect(reopened.IsCommitted(ctx)).To(BeFalse())

			Expect(reopened.CommitStaged(ctx)).To(Succeed())
			completed := openTestRepository(filesystem, privKeys)
			Expect(completed.GetTargets(ctx)).To(ContainElement("releases/1.0.1/any-any/app"))
			Expect(completed.IsCommitted(ctx)).To(BeTrue())
		},
		Entry("only targets.json persisted", false, []string{"snapshot.json", "timestamp.json"}),
		Entry("targets.json and snapshot.json persisted", true, []string{"timestamp.json"}),
	)
})
