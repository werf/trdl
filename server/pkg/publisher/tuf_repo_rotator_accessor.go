package publisher

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/theupdateframework/go-tuf"
	"github.com/theupdateframework/go-tuf/data"
)

var _ TufRepoRotatorAccessor = (*tufRepoRotatorAccessor)(nil)

// tufRepoRotatorAccessor re-signs root.json and targets.json itself, because go-tuf has no API to change their expiration.
type tufRepoRotatorAccessor struct {
	store tuf.LocalStore
	repo  *tuf.Repo
}

func newTufRepoRotatorAccessor(store tuf.LocalStore, repo *tuf.Repo) *tufRepoRotatorAccessor {
	return &tufRepoRotatorAccessor{store: store, repo: repo}
}

func (a *tufRepoRotatorAccessor) RootExpires() (time.Time, error) {
	return a.expires("root.json")
}

func (a *tufRepoRotatorAccessor) TargetsExpires() (time.Time, error) {
	return a.expires("targets.json")
}

func (a *tufRepoRotatorAccessor) SnapshotExpires() (time.Time, error) {
	return a.expires("snapshot.json")
}

func (a *tufRepoRotatorAccessor) TimestampExpires() (time.Time, error) {
	return a.expires("timestamp.json")
}

func (a *tufRepoRotatorAccessor) IncrementRootVersionWithExpires(expires time.Time) error {
	if time.Until(expires) <= 0 {
		return tuf.ErrInvalidExpires{Expires: expires}
	}

	root := &data.Root{}
	if err := a.unmarshalSigned("root.json", root); err != nil {
		return err
	}
	root.Expires = expires.Round(time.Second)
	if !a.store.FileIsStaged("root.json") {
		root.Version++
	}

	return a.stageSigned("root.json", root)
}

func (a *tufRepoRotatorAccessor) IncrementTargetsVersionWithExpires(expires time.Time) error {
	if time.Until(expires) <= 0 {
		return tuf.ErrInvalidExpires{Expires: expires}
	}

	targets := &data.Targets{}
	if err := a.unmarshalSigned("targets.json", targets); err != nil {
		return err
	}
	targets.Expires = expires.Round(time.Second)
	if !a.store.FileIsStaged("targets.json") {
		targets.Version++
	}

	return a.stageSigned("targets.json", targets)
}

func (a *tufRepoRotatorAccessor) IncrementSnapshotVersionWithExpires(expires time.Time) error {
	return a.repo.SnapshotWithExpires(expires)
}

func (a *tufRepoRotatorAccessor) IncrementTimestampVersionWithExpires(expires time.Time) error {
	return a.repo.TimestampWithExpires(expires)
}

func (a *tufRepoRotatorAccessor) Commit() error {
	return a.repo.Commit()
}

func (a *tufRepoRotatorAccessor) expires(name string) (time.Time, error) {
	var role struct {
		Expires time.Time `json:"expires"`
	}
	if err := a.unmarshalSigned(name, &role); err != nil {
		return time.Time{}, err
	}
	return role.Expires, nil
}

func (a *tufRepoRotatorAccessor) unmarshalSigned(name string, role interface{}) error {
	meta, err := a.store.GetMeta()
	if err != nil {
		return fmt.Errorf("get TUF metadata: %w", err)
	}
	b, ok := meta[name]
	if !ok {
		return fmt.Errorf("get TUF metadata: %q not found", name)
	}

	signed := &data.Signed{}
	if err := json.Unmarshal(b, signed); err != nil {
		return fmt.Errorf("unmarshal %q: %w", name, err)
	}
	if err := json.Unmarshal(signed.Signed, role); err != nil {
		return fmt.Errorf("unmarshal signed part of %q: %w", name, err)
	}
	return nil
}

func (a *tufRepoRotatorAccessor) stageSigned(name string, role interface{}) error {
	b, err := json.Marshal(role)
	if err != nil {
		return fmt.Errorf("marshal %q: %w", name, err)
	}
	signed := &data.Signed{Signed: b, Signatures: []data.Signature{}}
	if _, err := a.repo.CanonicalizeAndSign(strings.TrimSuffix(name, ".json"), signed); err != nil {
		return fmt.Errorf("sign %q: %w", name, err)
	}

	b, err = json.Marshal(signed)
	if err != nil {
		return fmt.Errorf("marshal signed %q: %w", name, err)
	}
	if err := a.store.SetMeta(name, b); err != nil {
		return fmt.Errorf("stage %q: %w", name, err)
	}

	// tuf.Repo caches metadata when created and would not see the staged change otherwise.
	repo, err := tuf.NewRepo(a.store)
	if err != nil {
		return fmt.Errorf("reload TUF repository: %w", err)
	}
	a.repo = repo
	return nil
}
