package server

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/Masterminds/semver"
	"github.com/djherbis/buffer"
	"github.com/djherbis/nio/v3"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/hashicorp/vault/sdk/framework"
	"github.com/hashicorp/vault/sdk/logical"
	"github.com/samber/lo"

	"github.com/werf/logboek"
	"github.com/werf/trdl/server/pkg/config"
	"github.com/werf/trdl/server/pkg/docker"
	"github.com/werf/trdl/server/pkg/elf_signing"
	trdlGit "github.com/werf/trdl/server/pkg/git"
	"github.com/werf/trdl/server/pkg/pgp"
	"github.com/werf/trdl/server/pkg/publisher"
	"github.com/werf/trdl/server/pkg/tasks_manager"
	"github.com/werf/trdl/server/pkg/util"
)

const (
	fieldNameGitTag      = "git_tag"
	fieldNameGitUsername = "git_username"
	fieldNameGitPassword = "git_password"
)

const (
	storageKeyPrefixPendingReleases = "pending_releases/"
)

type pendingReleases struct {
	TimestampVersion int64 `json:"timestamp_version"`
	// Releases maps each release to the version of targets.json written by its commit.
	Releases map[string]int64 `json:"releases"`
}

type repositoryLocation struct {
	S3Endpoint   string
	S3BucketName string
}

// pendingReleasesStorageKey returns the storage key of the releases pending in the repository at the location, so
// that a release in one repository leaves those pending in another in place. The location is hashed into a single key
// segment, as the S3 endpoint is a URL. A trailing slash of the endpoint is ignored: the S3 client drops it when
// joining the endpoint with the object path, so the endpoint addresses the same objects with and without it.
func pendingReleasesStorageKey(location repositoryLocation) string {
	s3Endpoint := strings.TrimSuffix(location.S3Endpoint, "/")
	sum := sha256.Sum256([]byte(strconv.Quote(s3Endpoint) + strconv.Quote(location.S3BucketName)))
	return storageKeyPrefixPendingReleases + hex.EncodeToString(sum[:])
}

func releasePath(b *Backend) *framework.Path {
	return &framework.Path{
		Pattern: `release$`,
		Fields: map[string]*framework.FieldSchema{
			fieldNameGitTag: {
				Type:        framework.TypeString,
				Description: "Git tag",
				Required:    true,
			},
			fieldNameGitUsername: {
				Type:        framework.TypeString,
				Description: "Git username",
			},
			fieldNameGitPassword: {
				Type:        framework.TypeString,
				Description: "Git password",
			},
		},

		Operations: map[logical.Operation]framework.OperationHandler{
			logical.CreateOperation: &framework.PathOperation{
				Callback: b.pathRelease,
				Summary:  pathReleaseHelpSyn,
			},
			logical.UpdateOperation: &framework.PathOperation{
				Callback: b.pathRelease,
				Summary:  pathReleaseHelpSyn,
			},
		},

		HelpSynopsis:    pathReleaseHelpSyn,
		HelpDescription: pathReleaseHelpDesc,
	}
}

func ValidateReleaseVersion(releaseVersion string) error {
	_, err := semver.NewVersion(releaseVersion)
	if err != nil {
		return fmt.Errorf("expected semver release version got %q: %w", releaseVersion, err)
	}
	return nil
}

func (b *Backend) pathRelease(ctx context.Context, req *logical.Request, fields *framework.FieldData) (*logical.Response, error) {
	if errResp := util.CheckRequiredFields(req, fields); errResp != nil {
		return errResp, nil
	}

	cfg, err := getConfiguration(ctx, req.Storage)
	if err != nil {
		return nil, fmt.Errorf("unable to get configuration from storage: %w", err)
	}

	if cfg == nil {
		return errorResponseConfigurationNotFound, nil
	}

	gitCredentialFromStorage, err := trdlGit.GetGitCredential(ctx, req.Storage)
	if err != nil {
		return nil, fmt.Errorf("unable to get git credential from storage: %w", err)
	}

	gitTag := fields.Get(fieldNameGitTag).(string)
	if err := ValidateReleaseVersion(gitTag); err != nil {
		return logical.ErrorResponse("%s validation failed: %s", fieldNameGitTag, err), nil
	}
	releaseName := strings.TrimPrefix(gitTag, "v")

	gitUsername := fields.Get(fieldNameGitUsername).(string)
	gitPassword := fields.Get(fieldNameGitPassword).(string)
	if gitCredentialFromStorage != nil && gitUsername == "" && gitPassword == "" {
		gitUsername = gitCredentialFromStorage.Username
		gitPassword = gitCredentialFromStorage.Password
	}

	opts := cfg.RepositoryOptions()
	opts.InitializeTUFKeys = true
	opts.InitializePGPSigningKey = true
	location := repositoryLocation{S3Endpoint: opts.S3Endpoint, S3BucketName: opts.S3BucketName}

	taskUUID, err := b.TasksManager.RunTask(ctx, req.Storage, func(ctx context.Context, storage logical.Storage) error {
		logboek.Context(ctx).Default().LogF("Started task\n")
		b.Logger().Debug("Started task")

		publisherRepository, err := b.Publisher.GetRepository(ctx, storage, opts)
		if err != nil {
			return fmt.Errorf("error getting publisher repository: %w", err)
		}

		logboek.Context(ctx).Default().LogF("Checking release %q does not exist yet\n", releaseName)
		b.Logger().Debug(fmt.Sprintf("Checking release %q does not exist yet", releaseName))

		existingReleases, err := b.Publisher.GetExistingReleases(ctx, publisherRepository)
		if err != nil {
			return fmt.Errorf("unable to get existing releases: %w", err)
		}

		if lo.Contains(existingReleases, releaseName) {
			pending, err := getPendingReleases(ctx, storage, publisherRepository, location)
			if err != nil {
				return err
			}

			if _, isPending := pending.Releases[releaseName]; !isPending {
				return fmt.Errorf("release %q already exists: an existing release cannot be overwritten, release a new version instead", releaseName)
			}

			logboek.Context(ctx).Default().LogF("Release %q is listed by an interrupted commit: completing the commit instead of building the release again\n", releaseName)
			b.Logger().Debug(fmt.Sprintf("Release %q is listed by an interrupted commit: completing the commit instead of building the release again", releaseName))

			if err := publisherRepository.CommitStaged(ctx); err != nil {
				return fmt.Errorf("unable to commit new tuf repository state: %w", err)
			}

			logboek.Context(ctx).Default().LogF("Task finished\n")
			b.Logger().Debug("Task finished")

			return nil
		}

		logboek.Context(ctx).Default().LogF("Cloning git repo\n")
		b.Logger().Debug("Cloning git repo")

		gitRepo, err := cloneGitRepositoryTag(ctx, cfg.GitRepoUrl, gitTag, gitUsername, gitPassword)
		if err != nil {
			return fmt.Errorf("unable to clone git repository: %w", err)
		}

		logboek.Context(ctx).Default().LogF("Verifying tag PGP signatures of the git tag %q\n", gitTag)
		b.Logger().Debug(fmt.Sprintf("Verifying tag PGP signatures of the git tag %q", gitTag))

		trustedPGPPublicKeys, err := pgp.GetTrustedPGPPublicKeys(ctx, storage)
		if err != nil {
			return fmt.Errorf("unable to get trusted PGP public keys: %w", err)
		}

		b.Logger().Debug(fmt.Sprintf("[DEBUG-SIGNATURES] trustedPGPPublicKeys >%v<", trustedPGPPublicKeys))
		if err := trdlGit.VerifyTagSignatures(gitRepo, gitTag, trustedPGPPublicKeys, cfg.RequiredNumberOfVerifiedSignaturesOnCommit, b.Logger()); err != nil {
			return fmt.Errorf("signature verification failed: %w", err)
		}

		logboek.Context(ctx).Default().LogF("Getting trdl.yaml configuration from the git tag %q\n", gitTag)
		b.Logger().Debug(fmt.Sprintf("Getting trdl.yaml configuration from the git tag %q\n", gitTag))

		trdlCfg, err := getTrdlConfig(gitRepo, gitTag, cfg.GitTrdlPath)
		if err != nil {
			return fmt.Errorf("unable to get trdl configuration: %w", err)
		}

		logboek.Context(ctx).Default().LogF("Starting release artifacts tar archive build\n")
		b.Logger().Debug("Starting release artifacts tar archive build")

		var elfSigner *elf_signing.ELFSigner
		if elfSettings, err := elf_signing.GetSettings(ctx, storage); err != nil {
			return fmt.Errorf("get elf signing settings: %w", err)
		} else if elfSettings != nil {
			elfSigner = elf_signing.NewELFSigner(b.Logger(), elfSettings)
		}

		tarBuf := buffer.New(64 * 1024 * 1024)
		tarReader, tarWriter := nio.Pipe(tarBuf)
		defer tarReader.Close()

		errCh := make(chan error, 1)
		go func() {
			err := docker.BuildReleaseArtifacts(ctx,
				docker.BuildReleaseArtifactsOpts{
					TarWriter:           tarWriter,
					GitRepo:             gitRepo,
					FromImage:           trdlCfg.GetDockerImage(),
					RunCommands:         trdlCfg.Commands,
					Storage:             storage,
					BuildkitdAddress:    cfg.BuildkitdAddress,
					BuildxDriver:        cfg.BuildxDriver,
					BuildxDriverOpts:    cfg.BuildxDriverOpts,
					BuildkitdDriver:     cfg.BuildkitdDriver,
					BuildkitdDriverOpts: cfg.BuildkitdDriverOpts,
				}, b.Logger())
			if err != nil {
				errCh <- err
				tarWriter.CloseWithError(err)
				return
			}
			errCh <- nil
		}()

		{
			logboek.Context(ctx).Default().LogF("Starting to read tar artifacts...\n")
			b.Logger().Debug("Starting to read tar artifacts...")
			twArtifacts := tar.NewReader(tarReader)
			for {
				hdr, err := twArtifacts.Next()

				if err == io.EOF {
					break
				}

				if err != nil {
					return fmt.Errorf("error reading next tar artifact header: %w", err)
				}

				if strings.HasPrefix(hdr.Name, docker.ContainerArtifactsDir+"/") && hdr.Typeflag != tar.TypeDir {
					name := strings.TrimPrefix(hdr.Name, docker.ContainerArtifactsDir+"/")
					logboek.Context(ctx).Default().LogF("Publishing %q into the tuf repo ...\n", name)
					b.Logger().Debug(fmt.Sprintf("Publishing %q into the tuf repo ...", name))

					if err := b.Publisher.StageReleaseTarget(ctx, publisherRepository, releaseName, name, twArtifacts, elfSigner); err != nil {
						return fmt.Errorf("unable to publish release target %q: %w", name, err)
					}
				}
			}

			if err := <-errCh; err != nil {
				return fmt.Errorf("unable to build release artifacts: %w", err)
			}
		}

		logboek.Context(ctx).Default().LogF("Committing TUF repository state\n")
		b.Logger().Debug("Committing TUF repository state")

		if err := commitRelease(ctx, storage, publisherRepository, location, releaseName); err != nil {
			return err
		}

		logboek.Context(ctx).Default().LogF("Task finished\n")
		b.Logger().Debug("Task finished")

		return nil
	})
	if err != nil {
		if errors.Is(err, tasks_manager.ErrBusy) {
			return logical.ErrorResponse("busy"), nil
		}

		return nil, err
	}

	return &logical.Response{
		Data: map[string]interface{}{
			"task_uuid": taskUUID,
		},
	}, nil
}

// getPendingReleases returns the releases recorded for the repository whose commit has not been published yet. The
// TUF store writes timestamp.json last, so no commit has completed while the stored timestamp.json version is the
// recorded one. Once it changes, a release stays pending only while timestamp.json refers to a snapshot.json listing
// an older targets.json than the one its commit writes, as a handle loaded before that commit stopped can leave it. If
// that snapshot.json is no longer stored, the releases count as published: tasks open their handle when they start,
// and go-tuf commits only a snapshot.json covering the targets.json of the handle.
func getPendingReleases(ctx context.Context, storage logical.Storage, repository publisher.RepositoryInterface, location repositoryLocation) (pendingReleases, error) {
	timestampVersion, err := repository.GetTimestampVersion(ctx)
	if err != nil {
		return pendingReleases{}, fmt.Errorf("unable to get TUF repository timestamp version: %w", err)
	}

	pending := pendingReleases{TimestampVersion: timestampVersion, Releases: map[string]int64{}}

	storageKey := pendingReleasesStorageKey(location)
	entry, err := storage.Get(ctx, storageKey)
	if err != nil {
		return pendingReleases{}, fmt.Errorf("unable to get %q from storage: %w", storageKey, err)
	}

	if entry == nil {
		return pending, nil
	}

	var recorded pendingReleases
	if err := entry.DecodeJSON(&recorded); err != nil {
		return pendingReleases{}, fmt.Errorf("unable to decode %q from storage: %w", storageKey, err)
	}

	if recorded.TimestampVersion == timestampVersion {
		pending.Releases = lo.Assign(recorded.Releases)
		return pending, nil
	}

	publishedTargetsVersion, isPublishedTargetsVersionKnown, err := repository.GetPublishedTargetsVersion(ctx)
	if err != nil {
		return pendingReleases{}, fmt.Errorf("unable to get TUF repository published targets version: %w", err)
	}

	if !isPublishedTargetsVersionKnown {
		return pending, nil
	}

	pending.Releases = lo.PickBy(recorded.Releases, func(_ string, targetsVersion int64) bool {
		return targetsVersion > publishedTargetsVersion
	})

	return pending, nil
}

func commitRelease(ctx context.Context, storage logical.Storage, repository publisher.RepositoryInterface, location repositoryLocation, releaseName string) error {
	pending, err := getPendingReleases(ctx, storage, repository, location)
	if err != nil {
		return err
	}

	targetsVersion, err := repository.GetTargetsVersion(ctx)
	if err != nil {
		return fmt.Errorf("unable to get TUF repository targets version: %w", err)
	}

	pending.Releases[releaseName] = targetsVersion

	storageKey := pendingReleasesStorageKey(location)
	entry, err := logical.StorageEntryJSON(storageKey, pending)
	if err != nil {
		return fmt.Errorf("error creating storage json entry by key %q: %w", storageKey, err)
	}

	if err := storage.Put(ctx, entry); err != nil {
		return fmt.Errorf("unable to put %q into storage: %w", storageKey, err)
	}

	if err := repository.CommitStaged(ctx); err != nil {
		return fmt.Errorf("unable to commit new tuf repository state: %w", err)
	}

	return nil
}

func cloneGitRepositoryTag(ctx context.Context, url, gitTag, username, password string) (*git.Repository, error) {
	cloneGitOptions := trdlGit.CloneOptions{
		TagName:           gitTag,
		RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
	}

	if username != "" && password != "" {
		cloneGitOptions.Auth = &http.BasicAuth{
			Username: username,
			Password: password,
		}
	}

	gitRepo, err := trdlGit.CloneInMemory(ctx, url, cloneGitOptions)
	if err != nil {
		return nil, err
	}

	return gitRepo, nil
}

func getTrdlConfig(gitRepo *git.Repository, gitTag, trdlPath string) (*config.Trdl, error) {
	if trdlPath == "" {
		trdlPath = config.DefaultTrdlPath
	}

	data, err := trdlGit.ReadWorktreeFile(gitRepo, trdlPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read worktree file %q: %w", trdlPath, err)
	}

	values := map[string]interface{}{
		"Tag": gitTag,
	}

	cfg, err := config.ParseTrdl(data, values)
	if err != nil {
		return nil, fmt.Errorf("error parsing %q configuration file: %w", trdlPath, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("error validation %q configuration file: %w", trdlPath, err)
	}

	return cfg, nil
}

const (
	pathReleaseHelpSyn  = "Perform a release"
	pathReleaseHelpDesc = "Perform a release for the specified git tag. A release that already exists cannot be performed again, while a failed one can be retried"
)
