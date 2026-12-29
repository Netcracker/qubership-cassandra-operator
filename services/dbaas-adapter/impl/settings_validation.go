package impl

import (
	"fmt"
	"strings"

	cassandra "github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra"
)

func isDbaasKeyspace(session cassandra.Session, keyspace string) (bool, error) {
	if !dbNameRegexp.MatchString(keyspace) {
		return false, fmt.Errorf("invalid keyspace name %q", keyspace)
	}
	iter := session.Query(
		"SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).Iter()
	var existing string
	found := iter.Scan(&existing)
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("check keyspace %s exists: %w", keyspace, err)
	}
	if !found || existing != keyspace {
		return false, nil
	}

	iter = session.Query(
		"SELECT column_name, kind, type FROM system_schema.columns "+
			"WHERE keyspace_name = ? AND table_name = 'metadata' ALLOW FILTERING", keyspace).Iter()
	columns := map[string]struct {
		kind string
		typ  string
	}{}
	var column, kind, typ string
	for iter.Scan(&column, &kind, &typ) {
		columns[column] = struct {
			kind string
			typ  string
		}{kind: kind, typ: typ}
	}
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("inspect %s.metadata columns: %w", keyspace, err)
	}
	idCol, hasID := columns["id"]
	valueCol, hasValue := columns["value"]
	if len(columns) != 2 || !hasID || !hasValue ||
		idCol.kind != "partition_key" || idCol.typ != "text" || valueCol.typ != "text" {
		return false, nil
	}

	iter = session.Query(
		fmt.Sprintf("SELECT value FROM %s.metadata WHERE id = ?", keyspace), "metadata").Iter()
	var value string
	found = iter.Scan(&value)
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("read %s.metadata marker: %w", keyspace, err)
	}
	return found && strings.TrimSpace(value) != "", nil
}
