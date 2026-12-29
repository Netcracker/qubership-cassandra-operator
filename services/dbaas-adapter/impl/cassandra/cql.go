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

package cassandra

import (
	"context"
	"fmt"
	"time"

	"github.com/gocql/gocql"
)

type ClusterInterface interface {
	NewSession() (Session, error)
}

type Cluster struct {
	cluster *gocql.ClusterConfig
}

func (r *Cluster) NewSession() (Session, error) {
	var session *gocql.Session
	var err error

	for try := 0; try < 3; try++ {
		r.cluster.Timeout = time.Duration(int(r.cluster.Timeout.Seconds())*(try+1)) * time.Second
		//r.cluster.ConnectTimeout = time.Duration(int(r.cluster.ConnectTimeout.Seconds())*(try+1)) * time.Second
		session, err = r.cluster.CreateSession()
		if err == nil {
			break
		}
		time.Sleep(time.Duration(2*(try+1)) * time.Second)
	}

	return &SessionImpl{session}, err
}

type Session interface {
	Query(string, ...interface{}) QueryInterface
	SetConsistency(consistency gocql.Consistency)
	AwaitSchemaAgreement(ctx context.Context) error
	Close()
}

type QueryInterface interface {
	Exec(panicIfError bool) error
	Iter() IterInterface
	// WithContext bounds the query, including the schema agreement wait gocql runs after a DDL statement, by ctx.
	WithContext(ctx context.Context) QueryInterface
}

type IterInterface interface {
	Scan(...interface{}) bool
	RowData() (RowData, error)
	Close() error
}

type SessionImpl struct {
	session *gocql.Session
}

func (s *SessionImpl) Query(stmt string, values ...interface{}) QueryInterface {
	return &Query{s.session.Query(stmt, values...)}
}

func (s *SessionImpl) SetConsistency(consistency gocql.Consistency) {
	s.session.SetConsistency(consistency)
}

func (s *SessionImpl) AwaitSchemaAgreement(ctx context.Context) error {
	return s.session.AwaitSchemaAgreement(ctx)
}

func (s *SessionImpl) Close() {
	if s.session != nil {
		s.session.Close()
	}
}

type Query struct {
	query *gocql.Query
}

func (q *Query) Iter() IterInterface {
	return &Iter{q.query.Iter(), q.query.Statement()}
}

func (q *Query) WithContext(ctx context.Context) QueryInterface {
	return &Query{q.query.WithContext(ctx)}
}

func (q *Query) Exec(panicOnError bool) error {
	if err := q.Iter().Close(); err != nil {
		if panicOnError {
			panic(fmt.Sprintf("Error during query execution %s: %v", q.query.Statement(), err))
		}
		return err
	}
	return nil
}

type RowData struct {
	RowData gocql.RowData
}

func (r *RowData) GetValue(column string) interface{} {
	for i, col := range r.RowData.Columns {
		if col == column {
			return r.RowData.Values[i]
		}
	}
	return nil
}

type Iter struct {
	iter      *gocql.Iter
	statement string
}

func (i *Iter) Scan(dest ...interface{}) bool {
	return i.iter.Scan(dest...)
}

func (i *Iter) RowData() (RowData, error) {
	result, err := i.iter.RowData()
	if err != nil {
		return RowData{}, fmt.Errorf("Error during getting row data for statement %s, err: %v", i.statement, err)
	}
	return RowData{RowData: result}, nil
}

func (i *Iter) Close() error {
	return i.iter.Close()
}
