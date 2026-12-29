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
	"strings"
	"time"

	"github.com/Netcracker/qubership-dbaas-adapter-core/pkg/utils"
	"go.uber.org/zap"
)

var (
	dropAttempts   = 3
	dropRetryDelay = 2 * time.Second
)

const (
	keyspaceResourceKind = "keyspace"
	listKeyspaceViews    = "SELECT view_name FROM system_schema.views WHERE keyspace_name = ?"
	listKeyspaceTables   = "SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?"
)

type CassandraService interface {
	GrantPermissions(ctx context.Context, session Session, dbName, role string, permissions []string) error
	CreateRole(ctx context.Context, session Session, role, password string) error
	CreateKeyspace(ctx context.Context, session Session, dbName, settings string) error
	CreateTable(ctx context.Context, session Session, dbName, tableName string) error
	GetRolesForKeyspace(ctx context.Context, session Session, keyspace string) (map[string]bool, error)
	GetAllRoles(ctx context.Context, session Session) (map[string]bool, error)
	DropResource(ctx context.Context, session Session, resourceKind, name string) error
	EnsureMetadataTable(ctx context.Context, session Session, dbName string) error
	UpsertMetadataSetting(ctx context.Context, session Session, dbName, key string, value string) error
}

type CassandraServiceImpl struct {
	Logger *zap.Logger
}

var _ CassandraService = &CassandraServiceImpl{}

func (r *CassandraServiceImpl) executeStatement(ctx context.Context, session Session, stmt string) error {
	logger := utils.AddLoggerContext(r.Logger, ctx)
	logger.Debug(stmt)

	err := session.Query(stmt).Exec(false)
	return err
}

func (r *CassandraServiceImpl) EnsureMetadataTable(ctx context.Context, session Session, dbName string) error {
	cql := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s.metadata (
			id text PRIMARY KEY,
			value text
		)`, dbName)

	return r.executeStatement(ctx, session, cql)
}

func (r *CassandraServiceImpl) UpsertMetadataSetting(ctx context.Context, session Session, dbName, key string, value string) error {
	query := fmt.Sprintf(
		"INSERT INTO %s.metadata (id, value) VALUES (?, ?)",
		dbName,
	)

	return session.Query(query, key, string(value)).Exec(true)
}

// DropResource drops a keyspace or a role. ctx bounds the whole drop: every statement, the retries and the
// schema agreement waits, including the one gocql runs after each DDL statement.
func (r *CassandraServiceImpl) DropResource(ctx context.Context, session Session, resourceKind, name string) error {
	logger := utils.AddLoggerContext(r.Logger, ctx)
	if resourceKind != keyspaceResourceKind {
		// A role is not part of the schema, so there is no schema agreement to wait for.
		stmt := fmt.Sprintf("drop %s if exists %s", resourceKind, name)
		return r.withRetry(ctx, session, logger, fmt.Sprintf("drop %s %s", resourceKind, name), false, func() error {
			return r.executeStatementWithContext(ctx, session, stmt)
		})
	}

	if err := r.dropKeyspace(ctx, session, logger, name); err != nil {
		return err
	}
	r.awaitSchemaAgreement(ctx, session, logger)
	return nil
}

// dropKeyspace drops the views and the tables of the keyspace with one statement each, then the keyspace itself.
//
// A single DROP KEYSPACE drops the tables one by one but removes their metadata from the in-memory schema only
// after the last one. A write that reaches an already dropped table in that window, for example a delayed hint,
// makes the commit log flush of the next table fail with "Unknown CF": the node then fails every following schema
// change and stays out of schema agreement until it is restarted. DROP TABLE removes the metadata of its table
// as soon as the table is dropped, so such a late write is discarded.
func (r *CassandraServiceImpl) dropKeyspace(ctx context.Context, session Session, logger *zap.Logger, keyspace string) error {
	// The adapter creates keyspaces with unquoted names, which Cassandra stores in lower case.
	storedName := strings.ToLower(keyspace)
	steps := []struct{ list, drop string }{
		// Views first: Cassandra refuses to drop a table that still has views.
		{listKeyspaceViews, "drop materialized view if exists %s.%s"},
		{listKeyspaceTables, "drop table if exists %s.%s"},
	}
	for _, step := range steps {
		var names []string
		err := r.withRetry(ctx, session, logger, fmt.Sprintf("list the contents of keyspace %s", keyspace), false, func() (err error) {
			names, err = listNames(ctx, session, step.list, storedName)
			return err
		})
		if err != nil {
			return err
		}
		for _, name := range names {
			stmt := fmt.Sprintf(step.drop, keyspace, quoteIdentifier(name))
			if err := r.withRetry(ctx, session, logger, stmt, true, func() error {
				return r.executeStatementWithContext(ctx, session, stmt)
			}); err != nil {
				return err
			}
		}
	}

	stmt := fmt.Sprintf("drop keyspace if exists %s", keyspace)
	return r.withRetry(ctx, session, logger, fmt.Sprintf("drop keyspace %s", keyspace), true, func() error {
		return r.executeStatementWithContext(ctx, session, stmt)
	})
}

// withRetry runs op up to dropAttempts times while ctx is alive. With awaitAgreement it waits for schema agreement
// between attempts: a schema change often fails because some node has not applied the previous one yet.
func (r *CassandraServiceImpl) withRetry(ctx context.Context, session Session, logger *zap.Logger, action string,
	awaitAgreement bool, op func() error) error {
	var err error
	for attempt := 1; attempt <= dropAttempts; attempt++ {
		if err = op(); err == nil {
			return nil
		}
		logger.Warn(fmt.Sprintf("Attempt %d/%d to %s failed: %v", attempt, dropAttempts, action, err))
		if attempt == dropAttempts || ctx.Err() != nil {
			break
		}
		if awaitAgreement {
			r.awaitSchemaAgreement(ctx, session, logger)
		}
		select {
		case <-ctx.Done():
		case <-time.After(dropRetryDelay):
		}
		if ctx.Err() != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: drop timeout reached: %w", action, err)
	}
	return err
}

// listNames returns the first column of every row of a query on system_schema filtered by keyspace name.
func listNames(ctx context.Context, session Session, stmt, keyspace string) ([]string, error) {
	iter := session.Query(stmt, keyspace).WithContext(ctx).Iter()
	var names []string
	var name string
	for iter.Scan(&name) {
		names = append(names, name)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return names, nil
}

// quoteIdentifier quotes a name read from system_schema, which keeps its exact case.
func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (r *CassandraServiceImpl) executeStatementWithContext(ctx context.Context, session Session, stmt string) error {
	utils.AddLoggerContext(r.Logger, ctx).Debug(stmt)
	return session.Query(stmt).WithContext(ctx).Exec(false)
}

// awaitSchemaAgreement waits for schema agreement. A timeout is only logged: the statement itself was accepted.
func (r *CassandraServiceImpl) awaitSchemaAgreement(ctx context.Context, session Session, logger *zap.Logger) {
	if err := session.AwaitSchemaAgreement(ctx); err != nil {
		logger.Warn(fmt.Sprintf("Schema agreement was not reached: %v", err))
	}
}

func (r *CassandraServiceImpl) CreateKeyspace(ctx context.Context, session Session, dbName, settings string) error {
	return r.executeStatement(ctx, session, fmt.Sprintf("create KEYSPACE %s WITH REPLICATION = %s",
		dbName, settings))
}

func (r *CassandraServiceImpl) CreateTable(ctx context.Context, session Session, dbName, tableName string) error {
	return r.executeStatement(ctx, session, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s.%s(id text PRIMARY KEY, value text)", dbName, tableName))
}

func (r *CassandraServiceImpl) CreateRole(ctx context.Context, session Session, role, password string) error {
	return r.executeStatement(ctx, session, fmt.Sprintf("CREATE ROLE IF NOT EXISTS '%s' WITH PASSWORD = '%s' AND LOGIN = true", role, password))
}

func (r *CassandraServiceImpl) GrantPermissions(ctx context.Context, session Session, dbName, role string, permissions []string) error {
	logger := utils.AddLoggerContext(r.Logger, ctx)
	for _, permission := range permissions {
		stmt := fmt.Sprintf("GRANT %s on KEYSPACE %s to '%s'", permission, dbName, role)
		logger.Debug(stmt)
		err := session.Query(stmt).Exec(false)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *CassandraServiceImpl) GetRolesForKeyspace(ctx context.Context, session Session, keyspace string) (map[string]bool, error) {
	stmt := fmt.Sprintf("LIST ALL PERMISSIONS on keyspace %s", keyspace)
	return r.getRoles(ctx, session, stmt)
}
func (r *CassandraServiceImpl) GetAllRoles(ctx context.Context, session Session) (map[string]bool, error) {
	stmt := "LIST ROLES"
	return r.getRoles(ctx, session, stmt)
}

func (r *CassandraServiceImpl) getRoles(ctx context.Context, session Session, stmt string) (map[string]bool, error) {
	logger := utils.AddLoggerContext(r.Logger, ctx)
	logger.Debug(stmt)

	keyspaceRolesIterator := session.Query(stmt).Iter()
	roles := map[string]bool{}
	rd, err := keyspaceRolesIterator.RowData()
	if err != nil {
		return nil, err
	}
	for keyspaceRolesIterator.Scan(rd.RowData.Values...) {
		if iRole := rd.GetValue("role"); iRole != nil {
			roles[*iRole.(*string)] = true
		}
	}
	keyspaceRolesIterator.Close()

	return roles, nil
}
