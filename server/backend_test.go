package server

import (
	"context"
	"testing"

	"github.com/hashicorp/vault/sdk/framework"
	"github.com/hashicorp/vault/sdk/logical"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	"github.com/werf/trdl/server/pkg/config"
	"github.com/werf/trdl/server/pkg/publisher"
	"github.com/werf/trdl/server/pkg/tasks_manager"
	"github.com/werf/trdl/server/pkg/util"
)

var (
	pathMockedTasksManager = &framework.Path{Pattern: "tasks_manager"}
	pathMockedPublisher    = &framework.Path{Pattern: "publisher"}
)

type MockedTasksManager struct {
	mock.Mock
	tasks_manager.ActionsInterface
	IsBusy bool
}

func (m *MockedTasksManager) Paths() []*framework.Path {
	m.Called()
	return []*framework.Path{pathMockedTasksManager}
}

func (m *MockedTasksManager) PeriodicFunc(_ context.Context, _ *logical.Request) error {
	m.Called()
	return nil
}

func (m *MockedTasksManager) RunTask(_ context.Context, _ logical.Storage, _ func(ctx context.Context, storage logical.Storage) error) (string, error) {
	m.Called()

	if !m.IsBusy {
		return "UUID", nil
	} else {
		return "", tasks_manager.ErrBusy
	}
}

type MockedPublisher struct {
	mock.Mock
	publisher.Interface
	Repository publisher.RepositoryInterface
}

func (m *MockedPublisher) Paths() []*framework.Path {
	m.Called()
	return []*framework.Path{pathMockedPublisher}
}

func (m *MockedPublisher) PeriodicFunc(_ context.Context, _ *logical.Request) error {
	m.Called()
	return nil
}

func (m *MockedPublisher) GetRepository(_ context.Context, _ logical.Storage, _ publisher.RepositoryOptions) (publisher.RepositoryInterface, error) {
	args := m.Called()
	return m.Repository, args.Error(0)
}

func (m *MockedPublisher) GetExistingReleases(_ context.Context, repository publisher.RepositoryInterface) ([]string, error) {
	args := m.Called(repository)
	return args.Get(0).([]string), args.Error(1)
}

func (m *MockedPublisher) RotateRepositoryKeys(_ context.Context, _ logical.Storage, repository publisher.RepositoryInterface, _ util.Clock) error {
	args := m.Called(repository)
	return args.Error(0)
}

func (m *MockedPublisher) UpdateTimestamps(_ context.Context, _ logical.Storage, repository publisher.RepositoryInterface, _ util.Clock) error {
	args := m.Called(repository)
	return args.Error(0)
}

func (m *MockedPublisher) StageChannelsConfig(_ context.Context, repository publisher.RepositoryInterface, trdlChannelsConfig *config.TrdlChannels) error {
	args := m.Called(repository, trdlChannelsConfig)
	return args.Error(0)
}

type MockedRepository struct {
	mock.Mock
	publisher.RepositoryInterface
}

var _ publisher.RepositoryInterface = (*MockedRepository)(nil)

func (m *MockedRepository) GetTimestampVersion(_ context.Context) (int64, error) {
	args := m.Called()
	return args.Get(0).(int64), args.Error(1)
}

func (m *MockedRepository) GetTargetsVersion(_ context.Context) (int64, error) {
	args := m.Called()
	return args.Get(0).(int64), args.Error(1)
}

func (m *MockedRepository) GetPublishedTargetsVersion(_ context.Context) (int64, bool, error) {
	args := m.Called()
	return args.Get(0).(int64), args.Bool(1), args.Error(2)
}

func (m *MockedRepository) CommitStaged(_ context.Context) error {
	args := m.Called()
	return args.Error(0)
}

type MockedBackendPeriodic struct {
	mock.Mock
	BackendPeriodicInterface
}

func (m *MockedBackendPeriodic) Periodic(_ context.Context, _ *logical.Request) error {
	m.Called()
	return nil
}

type CommonSuite struct {
	suite.Suite
	ctx                   context.Context
	backend               *Backend
	req                   *logical.Request
	storage               logical.Storage
	mockedTasksManager    *MockedTasksManager
	mockedPublisher       *MockedPublisher
	mockedBackendPeriodic *MockedBackendPeriodic
}

func (suite *CommonSuite) SetupTest() {
	mockedTasksManager := &MockedTasksManager{}
	mockedPublisher := &MockedPublisher{}
	mockedBackendPeriodic := &MockedBackendPeriodic{}
	b := &Backend{
		Backend:         &framework.Backend{},
		TasksManager:    mockedTasksManager,
		Publisher:       mockedPublisher,
		BackendPeriodic: mockedBackendPeriodic,
	}
	b.InitPaths()

	ctx := context.Background()
	storage := &logical.InmemStorage{}
	config := logical.TestBackendConfig()
	config.StorageView = storage
	err := b.Setup(ctx, config)
	assert.Nil(suite.T(), err)

	suite.ctx = ctx
	suite.backend = b
	suite.req = &logical.Request{Storage: storage}
	suite.storage = storage
	suite.mockedTasksManager = mockedTasksManager
	suite.mockedPublisher = mockedPublisher
	suite.mockedBackendPeriodic = mockedBackendPeriodic
}

type BackendSuite struct {
	CommonSuite
}

func (suite *BackendSuite) TestInitPaths() {
	suite.mockedTasksManager.On("Paths").Return(nil)
	suite.mockedPublisher.On("Paths").Return(nil)

	suite.backend.InitPaths(suite.mockedTasksManager, suite.mockedPublisher)

	suite.mockedTasksManager.AssertExpectations(suite.T())
	suite.mockedPublisher.AssertExpectations(suite.T())

	assert.Contains(suite.T(), suite.backend.Paths, pathMockedTasksManager)
	assert.Contains(suite.T(), suite.backend.Paths, pathMockedPublisher)
}

func (suite *BackendSuite) TestInitPeriodicFunc() {
	suite.mockedTasksManager.On("PeriodicFunc").Return(nil)
	suite.mockedPublisher.On("PeriodicFunc").Return(nil)
	suite.mockedBackendPeriodic.On("Periodic").Return(nil)

	suite.backend.InitPeriodicFunc(suite.mockedTasksManager, suite.mockedPublisher)
	if assert.NotNil(suite.T(), suite.backend.PeriodicFunc) {
		_ = suite.backend.PeriodicFunc(context.Background(), nil)
	}

	suite.mockedTasksManager.AssertExpectations(suite.T())
	suite.mockedPublisher.AssertExpectations(suite.T())
	suite.mockedBackendPeriodic.AssertExpectations(suite.T())
}

func TestBackend(t *testing.T) {
	suite.Run(t, new(BackendSuite))
}

func TestFactory(t *testing.T) {
	ctx := context.Background()

	b, err := Factory(ctx, logical.TestBackendConfig())
	assert.Nil(t, err)
	if assert.NotNil(t, b) {
		impl := b.(*Backend)
		assert.NotNil(t, impl.Backend)
		assert.NotNil(t, impl.Publisher)
		assert.NotNil(t, impl.TasksManager)
		assert.NotEmpty(t, impl.Paths)
		assert.NotNil(t, impl.PeriodicFunc)
	}
}
