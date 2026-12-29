package impl

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Netcracker/qubership-cassandra-dbaas-adapter/go/impl/cassandra"
	"github.com/Netcracker/qubership-dbaas-adapter-core/pkg/dao"
	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

type fakeSettingsState struct {
	keyspaceExists       bool
	metadataShape        bool
	metadataMarker       bool
	metadata             map[string]string
	ensureMetadataCalls  int
	failMetadataInsert   error
	metadataInsertValues []string
}

type fakeSettingsSession struct{ state *fakeSettingsState }

func (s *fakeSettingsSession) Query(stmt string, values ...interface{}) cassandra.QueryInterface {
	return &fakeSettingsQuery{session: s, stmt: stmt, values: values}
}
func (s *fakeSettingsSession) SetConsistency(consistency gocql.Consistency) {}
func (s *fakeSettingsSession) AwaitSchemaAgreement(ctx context.Context) error {
	return nil
}
func (s *fakeSettingsSession) Close() {}

type fakeSettingsQuery struct {
	session *fakeSettingsSession
	stmt    string
	values  []interface{}
}

func (q *fakeSettingsQuery) Exec(panicIfError bool) error {
	switch {
	case strings.Contains(q.stmt, "CREATE TABLE IF NOT EXISTS"):
		q.session.state.ensureMetadataCalls++
		return nil
	case strings.HasPrefix(q.stmt, "INSERT INTO ") && strings.Contains(q.stmt, ".metadata"):
		if q.session.state.failMetadataInsert != nil {
			return q.session.state.failMetadataInsert
		}
		if len(q.values) >= 2 && q.values[0] == "replication" {
			if val, ok := q.values[1].(string); ok {
				q.session.state.metadata["replication"] = val
				q.session.state.metadataInsertValues = append(q.session.state.metadataInsertValues, val)
			}
		}
	}
	return nil
}

func (q *fakeSettingsQuery) Iter() cassandra.IterInterface {
	var rows [][]interface{}
	switch {
	case strings.HasPrefix(q.stmt, "SELECT keyspace_name FROM system_schema.keyspaces"):
		if q.session.state.keyspaceExists {
			rows = [][]interface{}{{"appks"}}
		}
	case strings.HasPrefix(q.stmt, "SELECT column_name, kind, type FROM system_schema.columns"):
		if q.session.state.metadataShape {
			rows = [][]interface{}{
				{"id", "partition_key", "text"},
				{"value", "regular", "text"},
			}
		}
	case strings.HasPrefix(q.stmt, "SELECT value FROM appks.metadata"):
		if q.session.state.metadataMarker {
			rows = [][]interface{}{{"{}"}}
		}
	}
	return &fakeSettingsIter{rows: rows}
}

type fakeSettingsIter struct {
	rows [][]interface{}
	idx  int
}

func (i *fakeSettingsIter) Scan(dest ...interface{}) bool {
	if i.idx >= len(i.rows) {
		return false
	}
	row := i.rows[i.idx]
	i.idx++
	for idx, d := range dest {
		if idx < len(row) {
			if s, ok := d.(*string); ok {
				*s, _ = row[idx].(string)
			}
		}
	}
	return true
}
func (i *fakeSettingsIter) RowData() (cassandra.RowData, error) { return cassandra.RowData{}, nil }
func (i *fakeSettingsIter) Close() error                        { return nil }

type fakeSettingsConfig struct{}

func (f *fakeSettingsConfig) GetHost() string    { return "localhost" }
func (f *fakeSettingsConfig) GetPort() int       { return 9042 }
func (f *fakeSettingsConfig) GetUser() string    { return "cassandra" }
func (f *fakeSettingsConfig) IsTLSEnabled() bool { return false }
func (f *fakeSettingsConfig) GetDefaultTopology() string {
	return "{'class':'SimpleStrategy','replication_factor':'3'}"
}
func (f *fakeSettingsConfig) GetCluster(keyspace string, consistency gocql.Consistency) cassandra.ClusterInterface {
	return nil
}

type fakeSettingsSessionService struct {
	session cassandra.Session
	config  *fakeSettingsConfig
}

func (f *fakeSettingsSessionService) GetConfiguration() cassandra.CassandraConfiguration {
	return f.config
}
func (f *fakeSettingsSessionService) NewSession() cassandra.Session { return f.session }
func (f *fakeSettingsSessionService) NewAutoCloseSession(fn cassandra.SessionResult) interface{} {
	return fn(f.session)
}
func (f *fakeSettingsSessionService) UseActiveSession(fn cassandra.SessionResult) interface{} {
	return fn(f.session)
}
func (f *fakeSettingsSessionService) NewSessionToKeyspace(keyspace string, consistency *gocql.Consistency) cassandra.Session {
	return f.session
}
func (f *fakeSettingsSessionService) NewAutoCloseSessionToKeyspace(fn cassandra.SessionResult, keyspace string, consistency *gocql.Consistency) interface{} {
	return fn(f.session)
}

func newSettingsTestApp(state *fakeSettingsState) *fiber.App {
	logger := zap.NewNop()
	session := &fakeSettingsSession{state: state}
	admin := &CassandraDbAdministration{
		logger:           logger,
		apiVersion:       "v2",
		sessionService:   &fakeSettingsSessionService{session: session, config: &fakeSettingsConfig{}},
		cassandraService: &cassandra.CassandraServiceImpl{Logger: logger},
	}
	app := fiber.New()
	app.Put("/settings/:dbName", admin.UpdateCassandraSettingsHandler)
	return app
}

func callSettingsHandler(t *testing.T, app *fiber.App, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("PUT", "/settings/appks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("settings request failed: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func TestCreateDatabaseRejectsReplicationBelowDefault(t *testing.T) {
	admin := &CassandraDbAdministration{
		logger:         zap.NewNop(),
		apiVersion:     "v2",
		sessionService: &fakeSettingsSessionService{session: &fakeSettingsSession{state: &fakeSettingsState{}}, config: &fakeSettingsConfig{}},
	}
	_, _, err := admin.CreateDatabase(context.Background(), dao.DbCreateRequest{
		DbName:   "appks",
		Username: "appuser",
		Settings: map[string]interface{}{"replication": "{'class':'SimpleStrategy','replication_factor':'1'}"},
	})
	if err == nil || !strings.Contains(err.Error(), "lower than default RF") {
		t.Fatalf("expected create rejection for RF below default topology, got %v", err)
	}
}

func TestSettingsHandlerUpdatesMetadataForDbaasKeyspace(t *testing.T) {
	state := &fakeSettingsState{
		keyspaceExists: true,
		metadataShape:  true,
		metadataMarker: true,
		metadata:       map[string]string{},
	}
	status, body := callSettingsHandler(t, newSettingsTestApp(state),
		`{"newSettings":{"replication":"{'class':'NetworkTopologyStrategy','dc1':'3'}"}}`)
	if status != 200 || !strings.Contains(body, "processed successfully") {
		t.Fatalf("unexpected response status=%d body=%q", status, body)
	}
	if state.metadata["replication"] != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected stored metadata: %q", state.metadata["replication"])
	}
	if state.ensureMetadataCalls == 0 {
		t.Fatal("expected metadata table ensure after DBaaS keyspace validation")
	}
}

func TestSettingsHandlerRejectsNonDbaasBeforeEnsureMetadata(t *testing.T) {
	state := &fakeSettingsState{
		keyspaceExists: true,
		metadataShape:  false,
		metadata:       map[string]string{},
	}
	status, body := callSettingsHandler(t, newSettingsTestApp(state),
		`{"newSettings":{"replication":"{'class':'NetworkTopologyStrategy','dc1':'3'}"}}`)
	if status != 400 || !strings.Contains(body, "not a DBaaS keyspace") {
		t.Fatalf("expected non-DBaaS rejection, got status=%d body=%q", status, body)
	}
	if state.ensureMetadataCalls != 0 || len(state.metadataInsertValues) != 0 {
		t.Fatalf("must check DBaaS keyspace before EnsureMetadataTable / metadata update")
	}
}

func TestSettingsHandlerRejectsInvalidReplicationAndPropagatesErrors(t *testing.T) {
	state := &fakeSettingsState{
		keyspaceExists: true,
		metadataShape:  true,
		metadataMarker: true,
		metadata:       map[string]string{},
	}
	app := newSettingsTestApp(state)
	status, _ := callSettingsHandler(t, app,
		`{"newSettings":{"replication":"{'class':'SimpleStrategy','replication_factor':'1'}"}}`)
	if status != 400 {
		t.Fatalf("expected 400 for RF below default topology, got %d", status)
	}
	status, _ = callSettingsHandler(t, app, `{"newSettings":{}}`)
	if status != 400 {
		t.Fatalf("expected 400 for missing replication, got %d", status)
	}

	state.failMetadataInsert = errors.New("metadata insert failed")
	status, body := callSettingsHandler(t, app,
		`{"newSettings":{"replication":"{'class':'NetworkTopologyStrategy','dc1':'3'}"}}`)
	if status != 500 || !strings.Contains(body, "metadata insert failed") {
		t.Fatalf("expected real error propagation, got status=%d body=%q", status, body)
	}
}
