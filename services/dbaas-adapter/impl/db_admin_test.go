// Copyright 2024-2025 NetCracker Technology Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package impl

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra"
	"github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra/mocks"
	mUtils "github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/utils"
	"github.com/Netcracker/qubership-dbaas-adapter-core/pkg/dao"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestCassandraDbAdministration(t *testing.T) {
	ctx := context.Background()
	cluster := mocks.NewClusterInterface(t)
	configuration := mocks.NewCassandraConfiguration(t)
	casService := mocks.NewCassandraService(t)
	session := mocks.NewSession(t)
	query := mocks.NewQueryInterface(t)

	cluster.On("NewSession").Return(session, nil)

	session.On("Query", mock.Anything, mock.Anything, mock.Anything).Return(query)
	session.On("Close")

	query.On("Exec", mock.Anything).Return(nil)

	configuration.On("GetCluster", mock.Anything, mock.Anything).Return(cluster, nil)

	logger := GetLogger(true)
	sessionService := &cassandra.SessionServiceImpl{
		Logger:             logger,
		DefaultKeyspace:    "system",
		DefaultConsistency: gocql.LocalOne,
		Configuration:      configuration,
	}

	dbAdmin := &CassandraDbAdministration{
		logger:           logger,
		supportedRoles:   []string{"admin"},
		apiVersion:       "v2",
		sessionService:   sessionService,
		cassandraService: casService,
	}

	dbname := "foobar"
	replicationValue := "test"
	prefix := ""
	dbRequest := dao.DbCreateRequest{
		DbName:     dbname,
		NamePrefix: &prefix,
		Settings:   map[string]interface{}{"replication": replicationValue},
		Metadata:   map[string]interface{}{"classifier": map[string]interface{}{"microserviceName": "test-ms123", "namespace": "test-ns123", "scope": "service"}, "microserviceName": "test-ms123"},
	}

	t.Run("GrantPermissions failed, rollback expected", func(t *testing.T) {
		casService.On("CreateKeyspace", mock.Anything, dbname, replicationValue).Return(nil)
		casService.On("CreateTable", mock.Anything, dbname, mock.Anything).Return(nil)

		casService.On("CreateRole", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		casService.On("GrantPermissions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("Failed to grant permissions"))

		casService.On("DropResource", mock.Anything, "keyspace", dbname).Return(nil)
		casService.On("DropResource", mock.Anything, "role", mock.Anything).Return(nil)

		assert.Panics(t, func() {
			dbAdmin.CreateDatabase(ctx, dbRequest)
		})
	})

}

// deadlineRecorder records the deadline of the context every DropResource call gets.
type deadlineRecorder struct {
	*mocks.CassandraService
	deadlines []time.Duration
}

func (d *deadlineRecorder) DropResource(ctx context.Context, _ cassandra.Session, _, _ string) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		d.deadlines = append(d.deadlines, -1)
		return nil
	}
	d.deadlines = append(d.deadlines, time.Until(deadline))
	return nil
}

func TestDropResourcesBoundsDropByTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		dropTimeout time.Duration
		want        time.Duration
	}{
		"configured": {dropTimeout: 5 * time.Second, want: 5 * time.Second},
		"default":    {dropTimeout: 0, want: defaultDropTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := mocks.NewClusterInterface(t)
			configuration := mocks.NewCassandraConfiguration(t)
			session := mocks.NewSession(t)
			cluster.On("NewSession").Return(session, nil)
			configuration.On("GetCluster", mock.Anything, mock.Anything).Return(cluster, nil)
			session.On("Close")

			recorder := &deadlineRecorder{CassandraService: mocks.NewCassandraService(t)}
			dbAdmin := &CassandraDbAdministration{
				logger:           zap.NewNop(),
				sessionService:   &cassandra.SessionServiceImpl{Logger: zap.NewNop(), Configuration: configuration},
				cassandraService: recorder,
				dropTimeout:      tc.dropTimeout,
			}

			statuses := dbAdmin.DropResources(context.Background(), []dao.DbResource{
				{Kind: mUtils.DbResourceKind, Name: "ks"},
				{Kind: mUtils.UserResourceKind, Name: "role_1"},
			})

			assert.Len(t, statuses, 2)
			for _, status := range statuses {
				assert.Equal(t, dao.DELETED, status.Status)
			}
			assert.Len(t, recorder.deadlines, 2)
			for _, left := range recorder.deadlines {
				assert.Greater(t, left, time.Duration(0), "DropResource must get a context with a deadline")
				assert.LessOrEqual(t, left, tc.want)
			}
		})
	}
}

func GetLogger(debug bool) *zap.Logger {
	var atom zap.AtomicLevel
	if debug {
		atom = zap.NewAtomicLevelAt(zapcore.DebugLevel)
	} else {
		atom = zap.NewAtomicLevel()
	}
	encoderCfg := zap.NewProductionEncoderConfig()
	encoderCfg.TimeKey = "timestamp"
	encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder

	logger := zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(encoderCfg),
		zapcore.Lock(os.Stdout),
		atom,
	))
	defer logger.Sync()
	return logger
}

func TestValidateRequestParamsAndGetLogicalDbName_NoPrefix(t *testing.T) {
	requestOnCreateDb := dao.DbCreateRequest{
		Metadata: map[string]interface{}{"classifier": map[string]interface{}{"microserviceName": "test-ms123", "namespace": "test-ms123", "scope": "service"},
			"microserviceName": "test-ms123"},
	}

	adm := &CassandraDbAdministration{}

	name, err := adm.validateRequestParamsAndGetLogicalDbName(requestOnCreateDb)
	assert.NoError(t, err)
	assert.Contains(t, name, "test_ms123_test_ms123")
}

func TestValidateRequestParamsAndGetLogicalDbName_YesPrefix(t *testing.T) {
	prefix := "testPrefix"
	requestOnCreateDb := dao.DbCreateRequest{
		NamePrefix: &prefix,
		Metadata: map[string]interface{}{"classifier": map[string]interface{}{"microserviceName": "test-ms123", "namespace": "test-ms123", "scope": "service"},
			"microserviceName": "test-ms123"},
	}

	adm := &CassandraDbAdministration{}

	name, err := adm.validateRequestParamsAndGetLogicalDbName(requestOnCreateDb)
	assert.NoError(t, err)
	assert.Contains(t, name, "testPrefix")
	assert.NotContains(t, name, "test-ms123_test-ms123")
}
func TestCassandraDbAdministration_GetSupportedRoles(t *testing.T) {
	c := &CassandraDbAdministration{
		supportedFeatures: map[string]bool{mUtils.FeatureMultiUsers: false},
	}

	roles := c.GetSupportedRoles()

	assert.Equal(t, []string{"admin"}, roles)
}
