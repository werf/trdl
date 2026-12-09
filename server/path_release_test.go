package server

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/hashicorp/vault/sdk/logical"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/werf/logboek"
	"github.com/werf/trdl/server/pkg/tasks_manager"
)

const fieldGitTagValidValue = "v1.0.1"

type PathReleaseCallbackSuite struct {
	CommonSuite
}

func (suite *PathReleaseCallbackSuite) SetupTest() {
	suite.CommonSuite.SetupTest()
	suite.req.Path = "release"
	suite.req.Operation = logical.CreateOperation
}

func (suite *PathReleaseCallbackSuite) TestRequiredGitTagField() {
	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	assert.Equal(suite.T(), logical.ErrorResponse("Required field %q must be set", fieldNameGitTag), resp)
}

func (suite *PathReleaseCallbackSuite) TestConfigurationNotFound() {
	suite.req.Data = map[string]interface{}{fieldNameGitTag: fieldGitTagValidValue}

	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	assert.Equal(suite.T(), errorResponseConfigurationNotFound, resp)
}

func (suite *PathReleaseCallbackSuite) TestBasic() {
	err := putConfiguration(suite.ctx, suite.storage, completeConfiguration())
	assert.Nil(suite.T(), err)

	suite.req.Data = map[string]interface{}{fieldNameGitTag: fieldGitTagValidValue}

	suite.mockedTasksManager.On("RunTask").Return("UUID", nil)

	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	if assert.NotNil(suite.T(), resp) {
		assert.Equal(
			suite.T(),
			map[string]interface{}{
				"task_uuid": "UUID",
			},
			resp.Data,
		)
	}

	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.mockedTasksManager.AssertExpectations(suite.T())
}

func (suite *PathReleaseCallbackSuite) TestBusy() {
	err := putConfiguration(suite.ctx, suite.storage, completeConfiguration())
	assert.Nil(suite.T(), err)

	// tasks manager is busy
	suite.mockedTasksManager.IsBusy = true

	suite.req.Data = map[string]interface{}{fieldNameGitTag: fieldGitTagValidValue}

	suite.mockedTasksManager.On("RunTask").Return("", tasks_manager.ErrBusy)

	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	assert.Equal(suite.T(), logical.ErrorResponse("busy"), resp)

	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.mockedTasksManager.AssertExpectations(suite.T())
}

func TestBackendPathReleaseCallback(t *testing.T) {
	suite.Run(t, new(PathReleaseCallbackSuite))
}

type PathReleaseTaskSuite struct {
	CommonSuite
	tasksManager *capturingTasksManager
	repository   *MockedRepository
	location     repositoryLocation
}

func (suite *PathReleaseTaskSuite) SetupTest() {
	suite.CommonSuite.SetupTest()
	suite.tasksManager = &capturingTasksManager{}
	suite.backend.TasksManager = suite.tasksManager
	suite.repository = &MockedRepository{}
	cfg := completeConfiguration()
	suite.location = repositoryLocation{S3Endpoint: cfg.S3Endpoint, S3BucketName: cfg.S3BucketName}
	suite.mockedPublisher.Repository = suite.repository
	suite.mockedPublisher.On("GetRepository").Return(nil)
	suite.req.Path = "release"
	suite.req.Operation = logical.CreateOperation
	suite.req.Data = map[string]interface{}{fieldNameGitTag: fieldGitTagValidValue}
}

func (suite *PathReleaseTaskSuite) TestExistingReleaseIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseCommittedAfterRequestIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0"}, nil).Maybe()
	suite.handleRequest()

	// Another release of the same tag commits after the request is accepted and before the task starts.
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	repositoryWithRelease := &MockedRepository{}
	repositoryWithRelease.On("GetTimestampVersion").Return(int64(4), nil)
	repositoryWithRelease.On("GetPublishedTargetsVersion").Return(int64(2), true, nil)
	suite.mockedPublisher.Repository = repositoryWithRelease
	suite.mockedPublisher.On("GetExistingReleases", repositoryWithRelease).Return([]string{"1.0.0", "1.0.1"}, nil)

	err := suite.runTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	repositoryWithRelease.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseOfInterruptedCommitCompletesCommit() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(nil).Once()

	require.NoError(suite.T(), suite.runCapturedTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseOfInterruptedCommitCompletesCommitAfterTimestampOfOlderSnapshot() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	// timestamp.json moved on against a snapshot.json listing the targets.json written before the release.
	suite.repository.On("GetTimestampVersion").Return(int64(4), nil)
	suite.repository.On("GetPublishedTargetsVersion").Return(int64(1), true, nil)
	suite.repository.On("CommitStaged").Return(nil).Once()

	require.NoError(suite.T(), suite.runCapturedTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseOfInterruptedCommitCompletesCommitAfterEndpointGainsTrailingSlash() {
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	// /configure only adds a trailing slash to the endpoint, which still addresses the same bucket.
	cfg := completeConfiguration()
	cfg.GitRepoUrl = filepath.Join(suite.T().TempDir(), "absent")
	cfg.S3Endpoint = suite.location.S3Endpoint + "/"
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, cfg))
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(nil).Once()

	require.NoError(suite.T(), suite.runCapturedTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseCompletedBeforeInterruptedCommitIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.req.Data = map[string]interface{}{fieldNameGitTag: "v1.0.0"}
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.0" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleasePublishedBeforeLaterRecordedReleaseIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2, "1.0.2": 3}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(4), nil)
	suite.repository.On("GetPublishedTargetsVersion").Return(int64(2), true, nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseIsRejectedWhenPublishedSnapshotIsNoLongerStored() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(4), nil)
	suite.repository.On("GetPublishedTargetsVersion").Return(int64(0), false, nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseRecordedForAnotherBucketIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	// The interrupted commit went to the bucket configured before, at the timestamp.json version this bucket has now.
	otherLocation := repositoryLocation{S3Endpoint: suite.location.S3Endpoint, S3BucketName: "trdl-old"}
	suite.putPendingReleases(otherLocation, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseRecordedForAnotherEndpointIsRejected() {
	suite.putConfigurationWithAbsentGitRepo()
	// The interrupted commit went to a bucket of the same name on the endpoint configured before.
	otherLocation := repositoryLocation{S3Endpoint: "https://minio.example.com", S3BucketName: suite.location.S3BucketName}
	suite.putPendingReleases(otherLocation, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestReleaseInterruptedBeforeAnotherBucketIsUsedCompletesCommitAfterSwitchingBack() {
	// The commit of 1.0.1 to the configured bucket was interrupted.
	suite.putConfigurationWithAbsentGitRepo()
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})

	// /configure switches to another bucket listing 1.0.1 at the same timestamp.json version, where the commit of 1.0.2
	// is interrupted too.
	otherLocation := repositoryLocation{S3Endpoint: suite.location.S3Endpoint, S3BucketName: "trdl-other"}
	cfg := completeConfiguration()
	cfg.GitRepoUrl = filepath.Join(suite.T().TempDir(), "absent")
	cfg.S3BucketName = otherLocation.S3BucketName
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, cfg))
	otherRepository := &MockedRepository{}
	otherRepository.On("GetTimestampVersion").Return(int64(3), nil)
	otherRepository.On("GetTargetsVersion").Return(int64(4), nil)
	otherRepository.On("CommitStaged").Return(errors.New("s3 is unavailable")).Once()
	err := commitRelease(suite.ctx, suite.storage, otherRepository, otherLocation, "1.0.2")
	require.EqualError(suite.T(), err, "unable to commit new tuf repository state: s3 is unavailable")

	suite.mockedPublisher.Repository = otherRepository
	suite.mockedPublisher.On("GetExistingReleases", otherRepository).Return([]string{"1.0.0", "1.0.1", "1.0.2"}, nil)

	err = suite.runCapturedTask()
	require.EqualError(suite.T(), err, `release "1.0.1" already exists: an existing release cannot be overwritten, release a new version instead`)
	otherRepository.AssertExpectations(suite.T())

	// /configure switches back to the bucket of the interrupted commit.
	suite.putConfigurationWithAbsentGitRepo()
	suite.mockedPublisher.Repository = suite.repository
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(nil).Once()

	require.NoError(suite.T(), suite.runCapturedTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestCommitReleaseRecordsReleaseBeforeCommitting() {
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)
	suite.repository.On("GetTargetsVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(errors.New("s3 is unavailable"))

	err := commitRelease(suite.ctx, suite.storage, suite.repository, suite.location, "1.0.2")
	require.EqualError(suite.T(), err, "unable to commit new tuf repository state: s3 is unavailable")
	require.Equal(suite.T(), pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2, "1.0.2": 3}}, suite.getPendingReleases(suite.location))
}

func (suite *PathReleaseTaskSuite) TestCommitReleaseForgetsReleasesOfCompletedCommits() {
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.repository.On("GetTimestampVersion").Return(int64(4), nil)
	suite.repository.On("GetPublishedTargetsVersion").Return(int64(2), true, nil)
	suite.repository.On("GetTargetsVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(nil)

	require.NoError(suite.T(), commitRelease(suite.ctx, suite.storage, suite.repository, suite.location, "1.0.2"))
	require.Equal(suite.T(), pendingReleases{TimestampVersion: 4, Releases: map[string]int64{"1.0.2": 3}}, suite.getPendingReleases(suite.location))
}

func (suite *PathReleaseTaskSuite) TestCommitReleaseKeepsReleasesNotPublishedByTimestampOfOlderSnapshot() {
	suite.putPendingReleases(suite.location, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.repository.On("GetTimestampVersion").Return(int64(4), nil)
	suite.repository.On("GetPublishedTargetsVersion").Return(int64(1), true, nil)
	suite.repository.On("GetTargetsVersion").Return(int64(3), nil)
	suite.repository.On("CommitStaged").Return(nil)

	require.NoError(suite.T(), commitRelease(suite.ctx, suite.storage, suite.repository, suite.location, "1.0.2"))
	require.Equal(suite.T(), pendingReleases{TimestampVersion: 4, Releases: map[string]int64{"1.0.1": 2, "1.0.2": 3}}, suite.getPendingReleases(suite.location))
}

func (suite *PathReleaseTaskSuite) TestCommitReleaseKeepsReleasesOfAnotherBucket() {
	otherLocation := repositoryLocation{S3Endpoint: suite.location.S3Endpoint, S3BucketName: "trdl-old"}
	suite.putPendingReleases(otherLocation, pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}})
	suite.repository.On("GetTimestampVersion").Return(int64(3), nil)
	suite.repository.On("GetTargetsVersion").Return(int64(4), nil)
	suite.repository.On("CommitStaged").Return(nil)

	require.NoError(suite.T(), commitRelease(suite.ctx, suite.storage, suite.repository, suite.location, "1.0.2"))
	require.Equal(suite.T(), pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.2": 4}}, suite.getPendingReleases(suite.location))
	require.Equal(suite.T(), pendingReleases{TimestampVersion: 3, Releases: map[string]int64{"1.0.1": 2}}, suite.getPendingReleases(otherLocation))
}

func (suite *PathReleaseTaskSuite) TestNewReleaseProceeds() {
	cfg := completeConfiguration()
	cfg.GitRepoUrl = initGitRepository(suite.T(), map[string]string{"README.md": ""}, fieldGitTagValidValue)
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, cfg))
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string{"1.0.0", "1.0.2"}, nil)

	err := suite.runCapturedTask()
	require.ErrorContains(suite.T(), err, "signature verification failed")
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.repository.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) TestExistingReleasesError() {
	suite.putConfigurationWithAbsentGitRepo()
	suite.mockedPublisher.On("GetExistingReleases", suite.repository).Return([]string(nil), errors.New("s3 is unavailable"))

	err := suite.runCapturedTask()
	require.EqualError(suite.T(), err, "unable to get existing releases: s3 is unavailable")
	suite.mockedPublisher.AssertExpectations(suite.T())
}

func (suite *PathReleaseTaskSuite) putConfigurationWithAbsentGitRepo() {
	cfg := completeConfiguration()
	cfg.GitRepoUrl = filepath.Join(suite.T().TempDir(), "absent")
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, cfg))
}

func (suite *PathReleaseTaskSuite) putPendingReleases(location repositoryLocation, pending pendingReleases) {
	entry, err := logical.StorageEntryJSON(pendingReleasesStorageKey(location), pending)
	require.NoError(suite.T(), err)
	require.NoError(suite.T(), suite.storage.Put(suite.ctx, entry))
}

func (suite *PathReleaseTaskSuite) getPendingReleases(location repositoryLocation) pendingReleases {
	entry, err := suite.storage.Get(suite.ctx, pendingReleasesStorageKey(location))
	require.NoError(suite.T(), err)
	require.NotNil(suite.T(), entry)

	var pending pendingReleases
	require.NoError(suite.T(), entry.DecodeJSON(&pending))
	return pending
}

func (suite *PathReleaseTaskSuite) runCapturedTask() error {
	suite.handleRequest()
	return suite.runTask()
}

func (suite *PathReleaseTaskSuite) handleRequest() {
	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	require.NoError(suite.T(), err)
	require.NotNil(suite.T(), resp)
	require.NotNil(suite.T(), suite.tasksManager.task)
}

func (suite *PathReleaseTaskSuite) runTask() error {
	return suite.tasksManager.task(logboek.NewContext(suite.ctx, logboek.DefaultLogger()), suite.storage)
}

func TestBackendPathReleaseTask(t *testing.T) {
	suite.Run(t, new(PathReleaseTaskSuite))
}
