package server

import (
	"testing"

	"github.com/hashicorp/vault/sdk/logical"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/werf/logboek"
	"github.com/werf/trdl/server/pkg/tasks_manager"
)

type PathPublishCallbackSuite struct {
	CommonSuite
}

func (suite *PathPublishCallbackSuite) SetupTest() {
	suite.CommonSuite.SetupTest()
	suite.req.Path = "publish"
	suite.req.Operation = logical.CreateOperation
}

func (suite *PathPublishCallbackSuite) TestConfigurationNotFound() {
	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	assert.Equal(suite.T(), errorResponseConfigurationNotFound, resp)
}

func (suite *PathPublishCallbackSuite) TestBasic() {
	err := putConfiguration(suite.ctx, suite.storage, completeConfiguration())
	assert.Nil(suite.T(), err)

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

func (suite *PathPublishCallbackSuite) TestBusy() {
	err := putConfiguration(suite.ctx, suite.storage, completeConfiguration())
	assert.Nil(suite.T(), err)

	// tasks manager is busy
	suite.mockedTasksManager.IsBusy = true

	suite.mockedTasksManager.On("RunTask").Return("", tasks_manager.ErrBusy)

	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	assert.Nil(suite.T(), err)
	assert.Equal(suite.T(), logical.ErrorResponse("busy"), resp)

	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.mockedTasksManager.AssertExpectations(suite.T())
}

func TestBackendPathPublishCallback(t *testing.T) {
	suite.Run(t, new(PathPublishCallbackSuite))
}

type PathPublishTaskSuite struct {
	CommonSuite
	tasksManager *capturingTasksManager
}

func (suite *PathPublishTaskSuite) SetupTest() {
	suite.CommonSuite.SetupTest()
	suite.tasksManager = &capturingTasksManager{}
	suite.backend.TasksManager = suite.tasksManager
	suite.mockedPublisher.On("GetRepository").Return(nil)
	suite.req.Path = "publish"
	suite.req.Operation = logical.CreateOperation
}

func (suite *PathPublishTaskSuite) TestReleaseCommittedAfterRequestIsPublished() {
	cfg := completeConfiguration()
	cfg.GitRepoUrl = initGitRepository(suite.T(), map[string]string{"trdl_channels.yaml": "groups:\n  - name: \"1\"\n    channels:\n      - name: stable\n        version: 1.0.1\n"}, "")
	cfg.InitialLastPublishedGitCommit = ""
	cfg.RequiredNumberOfVerifiedSignaturesOnCommit = 0
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, cfg))

	repositoryWithoutRelease := &MockedRepository{}
	suite.mockedPublisher.Repository = repositoryWithoutRelease
	suite.mockedPublisher.On("GetExistingReleases", repositoryWithoutRelease).Return([]string{"1.0.0"}, nil).Maybe()

	resp, err := suite.backend.HandleRequest(suite.ctx, suite.req)
	require.NoError(suite.T(), err)
	require.NotNil(suite.T(), resp)
	require.NotNil(suite.T(), suite.tasksManager.task)

	// The release the channel points to commits after the request is accepted and before the task starts.
	repositoryWithRelease := &MockedRepository{}
	repositoryWithRelease.On("CommitStaged").Return(nil).Once()
	suite.mockedPublisher.Repository = repositoryWithRelease
	suite.mockedPublisher.On("GetExistingReleases", repositoryWithRelease).Return([]string{"1.0.0", "1.0.1"}, nil)
	suite.mockedPublisher.On("StageChannelsConfig", repositoryWithRelease, mock.Anything).Return(nil)

	require.NoError(suite.T(), suite.tasksManager.task(logboek.NewContext(suite.ctx, logboek.DefaultLogger()), suite.storage))
	suite.mockedPublisher.AssertExpectations(suite.T())
	repositoryWithRelease.AssertExpectations(suite.T())
}

func TestBackendPathPublishTask(t *testing.T) {
	suite.Run(t, new(PathPublishTaskSuite))
}
