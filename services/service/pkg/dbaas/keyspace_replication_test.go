package dbaas

import (
	"errors"
	"strings"
	"testing"

	v1 "github.com/Netcracker/qubership-cassandra-supplementary/api/v1alpha1"
	"go.uber.org/zap"
)

type fakeOps struct {
	keyspaces           map[string]repl
	metadata            map[string]bool
	progress            map[string]bool
	progressTableExists bool
	joined              bool
	events              []string
	alterCalls          int
	repairCalls         int
	failRepairAt        int
}

func newFakeOps(keyspaces map[string]repl) *fakeOps {
	return &fakeOps{
		keyspaces: keyspaces,
		metadata:  map[string]bool{},
		progress:  map[string]bool{},
		joined:    true,
	}
}

func (f *fakeOps) AllDCsJoined() (bool, error) { return f.joined, nil }

func (f *fakeOps) ListKeyspaces() (map[string]repl, error) {
	result := map[string]repl{}
	for name, value := range f.keyspaces {
		result[name] = copyRepl(value)
	}
	return result, nil
}

func (f *fakeOps) MetadataKeyspaces() (map[string]bool, error) {
	result := map[string]bool{}
	for name, ok := range f.metadata {
		result[name] = ok
	}
	return result, nil
}

func (f *fakeOps) LoadProgress() (map[string]bool, bool, error) {
	result := map[string]bool{}
	for name := range f.progress {
		result[name] = true
	}
	return result, f.progressTableExists, nil
}

func (f *fakeOps) EnsureProgress(target repl) error {
	f.progressTableExists = true
	f.events = append(f.events, "ensure_progress:"+target.format())
	return nil
}

func (f *fakeOps) AddProgress(keyspace string) error {
	f.progressTableExists = true
	f.progress[keyspace] = true
	f.events = append(f.events, "add_progress:"+keyspace)
	return nil
}

func (f *fakeOps) RemoveProgress(keyspace string) error {
	delete(f.progress, keyspace)
	f.events = append(f.events, "remove_progress:"+keyspace)
	return nil
}

func (f *fakeOps) GetReplication(keyspace string) (repl, error) {
	value, ok := f.keyspaces[keyspace]
	if !ok {
		return repl{}, errors.New("keyspace not found")
	}
	return copyRepl(value), nil
}

func (f *fakeOps) Alter(keyspace string, next repl) error {
	f.alterCalls++
	f.keyspaces[keyspace] = copyRepl(next)
	f.events = append(f.events, "alter:"+keyspace+":"+next.format())
	return nil
}

func (f *fakeOps) CheckHealth(keyspace string) error {
	f.events = append(f.events, "check_health:"+keyspace)
	return nil
}

func (f *fakeOps) Repair(keyspace string) error {
	f.repairCalls++
	if f.failRepairAt > 0 && f.repairCalls == f.failRepairAt {
		f.events = append(f.events, "repair_fail:"+keyspace)
		return errors.New("repair interrupted")
	}
	f.events = append(f.events, "repair:"+keyspace)
	return nil
}

func (f *fakeOps) UpdateMetadata(keyspace string, current repl) error {
	f.events = append(f.events, "metadata:"+keyspace+":"+current.format())
	return nil
}

func testSpec(topology string) *v1.CassandraSupplService {
	return &v1.CassandraSupplService{
		Spec: v1.CassandraServiceSpec{
			Cassandra: v1.Cassandra{
				Install: true,
				DeploymentSchema: &v1.DeploymentSchema{DataCenters: []*v1.DataCenter{
					{Name: "dc1", Replicas: 3, Deploy: true},
				}},
			},
			Dbaas: v1.Dbaas{Install: true, TopologyStrategy: topology},
		},
	}
}

func mustRepl(t *testing.T, value string) repl {
	t.Helper()
	result, err := parseRepl(value)
	if err != nil {
		t.Fatalf("parse repl %q: %v", value, err)
	}
	return result
}

func mustTarget(t *testing.T, value string) repl {
	t.Helper()
	result, err := parseTarget(value)
	if err != nil {
		t.Fatalf("parse target %q: %v", value, err)
	}
	return result
}

func TestNextStep(t *testing.T) {
	cases := []struct {
		name    string
		cur     repl
		target  repl
		homeDC  string
		want    string
		changed bool
	}{
		{
			name:    "Simple raises by one",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			target:  mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'3'}"),
			homeDC:  "dc1",
			want:    "{'class': 'SimpleStrategy', 'replication_factor': '2'}",
			changed: true,
		},
		{
			name:    "Simple equal is no-op",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			target:  mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			homeDC:  "dc1",
			changed: false,
		},
		{
			name:    "Simple never lowers",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'5'}"),
			target:  mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'3'}"),
			homeDC:  "dc1",
			changed: false,
		},
		{
			name:    "Simple to NTS uses home DC and min cur+1 target",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3','dc2':'2'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}",
			changed: true,
		},
		{
			name:    "Simple to NTS uses dataCenters first DC",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3','dc2':'4'}"),
			homeDC:  "dc2",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc2': '2'}",
			changed: true,
		},
		{
			name:    "Simple to NTS never lowers",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'5'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '5'}",
			changed: true,
		},
		{
			name:    "Simple to NTS converts at equal RF",
			cur:     mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'1'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '1'}",
			changed: true,
		},
		{
			name:    "NTS raises one DC and keeps others",
			cur:     mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'1','dc2':'5','legacy':'4'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3','dc2':'2','dc3':'2'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '2', 'dc2': '5', 'legacy': '4'}",
			changed: true,
		},
		{
			name:    "NTS adds missing DC by one",
			cur:     mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3','dc2':'2'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '1'}",
			changed: true,
		},
		{
			name:    "NTS never lowers",
			cur:     mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'5','dc2':'6'}"),
			target:  mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'2','dc2':'2'}"),
			homeDC:  "dc1",
			changed: false,
		},
		{
			name:    "NTS to Simple stays NTS and raises existing DC",
			cur:     mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'1','dc2':'5','legacy':'4'}"),
			target:  mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'3'}"),
			homeDC:  "dc1",
			want:    "{'class': 'NetworkTopologyStrategy', 'dc1': '2', 'dc2': '5', 'legacy': '4'}",
			changed: true,
		},
		{
			name:    "NTS to Simple no-op when existing DCs are high enough",
			cur:     mustRepl(t, "{'class':'NetworkTopologyStrategy','dc1':'3','dc2':'5'}"),
			target:  mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'3'}"),
			homeDC:  "dc1",
			changed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next, changed, err := nextStep(tc.cur, tc.target, tc.homeDC)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if changed && next.format() != tc.want {
				t.Fatalf("next = %s, want %s", next.format(), tc.want)
			}
		})
	}
}

func TestRestartMidRepair(t *testing.T) {
	target := mustTarget(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}")
	spec := testSpec(target.format())
	ops := newFakeOps(map[string]repl{
		"appks": mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
	})
	ops.metadata["appks"] = true
	ops.failRepairAt = 1

	if err := migrateDbaasKeyspaces(spec, ops, target, false, zap.NewNop()); err == nil {
		t.Fatal("expected repair failure")
	}
	if !ops.progress["appks"] {
		t.Fatal("progress row must remain on failure")
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}" {
		t.Fatalf("unexpected replication after failed repair: %s", got)
	}

	ops.failRepairAt = 0
	if err := migrateDbaasKeyspaces(spec, ops, target, true, zap.NewNop()); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected final replication: %s", got)
	}
	if ops.progress["appks"] {
		t.Fatal("progress row must be removed after completion")
	}
	want := []string{
		"ensure_progress:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"check_health:appks",
		"add_progress:appks",
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '2'}",
		"repair_fail:appks",
		"check_health:appks",
		"repair:appks",
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"repair:appks",
		"metadata:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"remove_progress:appks",
	}
	if strings.Join(ops.events, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected event sequence:\n got: %v\nwant: %v", ops.events, want)
	}
}

func TestSecondRunDoesNothing(t *testing.T) {
	target := mustTarget(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}")
	spec := testSpec(target.format())
	ops := newFakeOps(map[string]repl{
		"appks": mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
	})
	ops.metadata["appks"] = true
	if err := migrateDbaasKeyspaces(spec, ops, target, false, zap.NewNop()); err != nil {
		t.Fatalf("first migration failed: %v", err)
	}
	eventsBefore := append([]string(nil), ops.events...)
	altersBefore := ops.alterCalls
	repairsBefore := ops.repairCalls

	if err := migrateDbaasKeyspaces(spec, ops, target, false, zap.NewNop()); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}
	if err := migrateDbaasKeyspaces(spec, ops, target, true, zap.NewNop()); err != nil {
		t.Fatalf("resume-only migration failed: %v", err)
	}
	if strings.Join(ops.events, "|") != strings.Join(eventsBefore, "|") ||
		ops.alterCalls != altersBefore || ops.repairCalls != repairsBefore {
		t.Fatalf("second run must do nothing: events=%v alters=%d repairs=%d",
			ops.events, ops.alterCalls, ops.repairCalls)
	}
}

func TestDroppedKeyspaceStaleProgressRemoved(t *testing.T) {
	target := mustTarget(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}")
	spec := testSpec(target.format())
	ops := newFakeOps(map[string]repl{
		"z_app": mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
	})
	ops.metadata["z_app"] = true
	ops.progressTableExists = true
	ops.progress["a_dropped"] = true

	if err := migrateDbaasKeyspaces(spec, ops, target, false, zap.NewNop()); err != nil {
		t.Fatalf("migration failed with stale progress row: %v", err)
	}
	if ops.progress["a_dropped"] {
		t.Fatal("stale progress row for dropped keyspace was not removed")
	}
	if len(ops.progress) != 0 {
		t.Fatalf("expected no progress rows after migration, got %v", ops.progress)
	}
	if got := ops.keyspaces["z_app"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("expected keyspace after dropped keyspace to migrate, got %s", got)
	}
}

func TestResumeWithoutProgressDoesNotCreateDbaasOps(t *testing.T) {
	target := mustTarget(t, "{'class':'NetworkTopologyStrategy','dc1':'3'}")
	spec := testSpec(target.format())
	ops := newFakeOps(map[string]repl{
		"appks": mustRepl(t, "{'class':'SimpleStrategy','replication_factor':'1'}"),
	})
	ops.metadata["appks"] = true

	if err := migrateDbaasKeyspaces(spec, ops, target, true, zap.NewNop()); err != nil {
		t.Fatalf("resume-only no-progress run failed: %v", err)
	}
	if len(ops.events) != 0 || ops.progressTableExists || ops.alterCalls != 0 || ops.repairCalls != 0 {
		t.Fatalf("expected complete no-op, events=%v progressTable=%v alters=%d repairs=%d",
			ops.events, ops.progressTableExists, ops.alterCalls, ops.repairCalls)
	}
}
