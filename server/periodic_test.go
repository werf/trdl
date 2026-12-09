package server

import (
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/werf/logboek"
	"github.com/werf/trdl/server/pkg/publisher"
)

type PeriodicTaskSuite struct {
	CommonSuite
	tasksManager *capturingTasksManager
}

func (suite *PeriodicTaskSuite) SetupTest() {
	suite.CommonSuite.SetupTest()
	suite.tasksManager = &capturingTasksManager{}
	suite.backend.TasksManager = suite.tasksManager
	require.NoError(suite.T(), putConfiguration(suite.ctx, suite.storage, completeConfiguration()))
}

func (suite *PeriodicTaskSuite) TestTaskUpdatesRepositoryLoadedWhenItStarts() {
	suite.mockedPublisher.Repository = &MockedRepository{}
	suite.mockedPublisher.On("GetRepository").Return(nil)
	suite.addTask()

	// A release commit stops after the periodic task is added and before it starts.
	repository := &MockedRepository{}
	suite.mockedPublisher.Repository = repository
	isRepository := mock.MatchedBy(func(r publisher.RepositoryInterface) bool { return r == repository })
	suite.mockedPublisher.On("RotateRepositoryKeys", isRepository).Return(nil)
	suite.mockedPublisher.On("UpdateTimestamps", isRepository).Return(nil)

	require.NoError(suite.T(), suite.runTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
}

func (suite *PeriodicTaskSuite) TestTaskSkipsUninitializedRepository() {
	suite.mockedPublisher.On("GetRepository").Return(publisher.ErrUninitializedRepositoryKeys)
	suite.addTask()

	require.NoError(suite.T(), suite.runTask())
	suite.mockedPublisher.AssertExpectations(suite.T())
}

func (suite *PeriodicTaskSuite) addTask() {
	require.NoError(suite.T(), suite.backend.Periodic(suite.ctx, suite.req))
	require.NotNil(suite.T(), suite.tasksManager.task)
}

func (suite *PeriodicTaskSuite) runTask() error {
	return suite.tasksManager.task(logboek.NewContext(suite.ctx, logboek.DefaultLogger()), suite.storage)
}

func TestBackendPeriodicTask(t *testing.T) {
	suite.Run(t, new(PeriodicTaskSuite))
}
