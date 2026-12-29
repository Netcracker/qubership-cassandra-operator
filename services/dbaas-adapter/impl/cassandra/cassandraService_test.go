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

package cassandra_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra"
	"github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.uber.org/zap"
)

const (
	listViews  = "SELECT view_name FROM system_schema.views WHERE keyspace_name = ?"
	listTables = "SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?"
	dropKs     = "drop keyspace if exists ks"
	dropRole   = "drop role if exists role_1"
)

func newService() *cassandra.CassandraServiceImpl {
	return &cassandra.CassandraServiceImpl{Logger: zap.NewNop()}
}

// fakeIter returns one name per Scan, then err from Close.
type fakeIter struct {
	names []string
	err   error
}

func (f *fakeIter) Scan(dest ...interface{}) bool {
	if len(f.names) == 0 {
		return false
	}
	*(dest[0].(*string)) = f.names[0]
	f.names = f.names[1:]
	return true
}

func (f *fakeIter) RowData() (cassandra.RowData, error) { return cassandra.RowData{}, nil }
func (f *fakeIter) Close() error                        { return f.err }

// fixture records the statements in the order the session receives them.
type fixture struct {
	t          *testing.T
	ctx        context.Context
	session    *mocks.Session
	statements []string
}

func newFixture(t *testing.T, ctx context.Context) *fixture {
	cassandra.SetDropRetryForTest(3, time.Millisecond)
	return &fixture{t: t, ctx: ctx, session: mocks.NewSession(t)}
}

func (f *fixture) query(args ...interface{}) *mocks.QueryInterface {
	q := mocks.NewQueryInterface(f.t)
	stmt := args[0].(string)
	f.session.On("Query", args...).Run(func(mock.Arguments) { f.statements = append(f.statements, stmt) }).Return(q).Once()
	q.On("WithContext", f.ctx).Return(q)
	return q
}

// list expects one query on system_schema per element of results.
func (f *fixture) list(stmt, keyspace string, results ...*fakeIter) {
	for _, it := range results {
		f.query(stmt, keyspace).On("Iter").Return(it).Once()
	}
}

// exec expects one execution of stmt per element of results.
func (f *fixture) exec(stmt string, results ...error) {
	for _, err := range results {
		f.query(stmt).On("Exec", false).Return(err).Once()
	}
}

func (f *fixture) agreement(times int, err error) {
	if times > 0 {
		f.session.On("AwaitSchemaAgreement", f.ctx).Return(err).Times(times)
	}
}

func TestDropKeyspaceDropsViewsAndTablesOneByOneBeforeKeyspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f := newFixture(t, ctx)
	// Unquoted keyspace names are stored lower-cased; table names keep their case and get quoted.
	f.list(listViews, "dbname", &fakeIter{names: []string{"by_value"}})
	f.exec(`drop materialized view if exists DbName."by_value"`, nil)
	f.list(listTables, "dbname", &fakeIter{names: []string{"metadata", `Auto"Tests`}})
	f.exec(`drop table if exists DbName."metadata"`, nil)
	f.exec(`drop table if exists DbName."Auto""Tests"`, nil)
	f.exec("drop keyspace if exists DbName", nil)
	f.agreement(1, nil)

	assert.NoError(t, newService().DropResource(ctx, f.session, "keyspace", "DbName"))
	assert.Equal(t, []string{
		listViews,
		`drop materialized view if exists DbName."by_value"`,
		listTables,
		`drop table if exists DbName."metadata"`,
		`drop table if exists DbName."Auto""Tests"`,
		"drop keyspace if exists DbName",
	}, f.statements)
}

func TestDropKeyspaceWithoutTables(t *testing.T) {
	f := newFixture(t, context.Background())
	f.list(listViews, "ks", &fakeIter{})
	f.list(listTables, "ks", &fakeIter{})
	f.exec(dropKs, nil)
	f.agreement(1, nil)

	assert.NoError(t, newService().DropResource(f.ctx, f.session, "keyspace", "ks"))
}

func TestDropKeyspaceRetriesFailedTableDrop(t *testing.T) {
	f := newFixture(t, context.Background())
	f.list(listViews, "ks", &fakeIter{})
	f.list(listTables, "ks", &fakeIter{names: []string{"t"}})
	f.exec(`drop table if exists ks."t"`, errors.New("java.lang.IllegalArgumentException: Unknown CF"), nil)
	f.exec(dropKs, nil)
	// once between the attempts, once after the keyspace drop
	f.agreement(2, nil)

	assert.NoError(t, newService().DropResource(f.ctx, f.session, "keyspace", "ks"))
}

func TestDropKeyspaceRetriesFailedListing(t *testing.T) {
	f := newFixture(t, context.Background())
	f.list(listViews, "ks", &fakeIter{err: errors.New("read timeout")}, &fakeIter{})
	f.list(listTables, "ks", &fakeIter{})
	f.exec(dropKs, nil)
	// a failed read is not a schema change: only the final wait
	f.agreement(1, nil)

	assert.NoError(t, newService().DropResource(f.ctx, f.session, "keyspace", "ks"))
}

func TestDropKeyspaceReturnsLastErrorAfterAllAttempts(t *testing.T) {
	f := newFixture(t, context.Background())
	f.list(listViews, "ks", &fakeIter{})
	f.list(listTables, "ks", &fakeIter{})
	f.exec(dropKs, errors.New("boom"), errors.New("boom"), errors.New("boom"))
	// only between the attempts, not after the last one
	f.agreement(2, nil)

	assert.EqualError(t, newService().DropResource(f.ctx, f.session, "keyspace", "ks"), "boom")
}

func TestDropKeyspaceSucceedsWhenSchemaAgreementTimesOut(t *testing.T) {
	f := newFixture(t, context.Background())
	f.list(listViews, "ks", &fakeIter{})
	f.list(listTables, "ks", &fakeIter{})
	f.exec(dropKs, nil)
	f.agreement(1, errors.New("schema versions not consistent"))

	assert.NoError(t, newService().DropResource(f.ctx, f.session, "keyspace", "ks"))
}

func TestDropKeyspaceStopsWhenContextExpires(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := newFixture(t, ctx)
	// A single attempt: no retries and no keyspace drop once the drop budget is spent.
	f.list(listViews, "ks", &fakeIter{err: context.Canceled})

	err := newService().DropResource(ctx, f.session, "keyspace", "ks")
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "drop timeout reached")
	assert.Equal(t, []string{listViews}, f.statements)
}

func TestDropRoleDoesNotWaitForSchemaAgreement(t *testing.T) {
	f := newFixture(t, context.Background())
	f.exec(dropRole, errors.New("boom"), nil)
	// no AwaitSchemaAgreement expectation: the mock fails the test on any call

	assert.NoError(t, newService().DropResource(f.ctx, f.session, "role", "role_1"))
}
