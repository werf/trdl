package publisher

import (
	"encoding/json"
	"time"

	"github.com/hashicorp/go-hclog"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/theupdateframework/go-tuf"
)

var _ = Describe("TUF repo rotator accessor", func() {
	It("should rotate versions and expiration of all roles in a committed and validly signed repository", func() {
		store := tuf.MemoryStore(nil, map[string][]byte{"myfile": []byte("DATA\n")})
		repo, err := tuf.NewRepo(store)
		Expect(err).To(Succeed())
		Expect(repo.Init(false)).To(Succeed())
		for _, role := range []string{"root", "targets", "snapshot", "timestamp"} {
			_, err := repo.GenKey(role)
			Expect(err).To(Succeed())
		}
		Expect(repo.AddTarget("myfile", json.RawMessage(""))).To(Succeed())
		Expect(repo.Snapshot()).To(Succeed())
		Expect(repo.Timestamp()).To(Succeed())
		Expect(repo.Commit()).To(Succeed())

		accessor := newTufRepoRotatorAccessor(store, repo)
		rotator := NewTufRepoRotator(accessor)

		By("root with the default one-day expiration hit its rotation period")
		Expect(rotator.Rotate(hclog.NewNullLogger(), time.Now())).To(Succeed())
		expectVersions(store, accessor.repo, 2, 1, 2, 2)

		By("no role hit its rotation period")
		rootExpires, err := accessor.RootExpires()
		Expect(err).To(Succeed())
		Expect(rotator.Rotate(hclog.NewNullLogger(), time.Now().Add(time.Hour))).To(Succeed())
		expectVersions(store, accessor.repo, 2, 1, 2, 2)
		Expect(accessor.RootExpires()).To(BeTemporally("==", rootExpires))

		for i, days := range []int{100, 200} {
			By("every role hit its rotation period")
			now := time.Now().AddDate(0, 0, days)
			Expect(rotator.Rotate(hclog.NewNullLogger(), now)).To(Succeed())

			expectVersions(store, accessor.repo, int64(i+3), int64(i+2), int64(i+3), int64(i+3))
			Expect(accessor.RootExpires()).To(BeTemporally("==", now.AddDate(1, 0, 0).Round(time.Second)))
			Expect(accessor.TargetsExpires()).To(BeTemporally("==", now.AddDate(0, 3, 0).Round(time.Second)))
			Expect(accessor.SnapshotExpires()).To(BeTemporally("==", now.AddDate(0, 0, 7).Round(time.Second)))
			Expect(accessor.TimestampExpires()).To(BeTemporally("==", now.AddDate(0, 0, 1).Round(time.Second)))
		}
	})
})

func expectVersions(store tuf.LocalStore, inUseRepo *tuf.Repo, root, targets, snapshot, timestamp int64) {
	GinkgoHelper()

	committedRepo, err := tuf.NewRepo(store)
	Expect(err).To(Succeed())
	for _, repo := range []*tuf.Repo{committedRepo, inUseRepo} {
		Expect(repo.RootVersion()).To(Equal(root))
		Expect(repo.TargetsVersion()).To(Equal(targets))
		Expect(repo.SnapshotVersion()).To(Equal(snapshot))
		Expect(repo.TimestampVersion()).To(Equal(timestamp))
	}
}
