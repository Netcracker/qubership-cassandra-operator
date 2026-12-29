package dbaas

import (
	"errors"
	"strings"
	"testing"

	v1 "github.com/Netcracker/qubership-cassandra-supplementary/api/v1alpha1"
	"go.uber.org/zap"
)

type fakeDbaasKeyspaceOps struct {
	keyspaces           map[string]*dbaasReplication
	metadataShape       map[string]bool
	progress            map[string]string
	progressTableExists bool
	dataCenters         []clusterDataCenter
	allJoined           bool
	events              []string
	precheckCalls       int
	alterCalls          int
	repairCalls         int
	failRepairAt        int
}

func newFakeDbaasOps(keyspaces map[string]*dbaasReplication, metadataShape map[string]bool) *fakeDbaasKeyspaceOps {
	return &fakeDbaasKeyspaceOps{
		keyspaces:     keyspaces,
		metadataShape: metadataShape,
		progress:      map[string]string{},
		dataCenters: []clusterDataCenter{
			{Name: "dc1", Deploy: true, ActiveReplicas: 3},
			{Name: "dc2", Deploy: true, ActiveReplicas: 3},
			{Name: "dc3", Deploy: true, ActiveReplicas: 3},
		},
		allJoined: true,
	}
}

func (f *fakeDbaasKeyspaceOps) ClusterDataCenters() ([]clusterDataCenter, error) {
	result := make([]clusterDataCenter, len(f.dataCenters))
	copy(result, f.dataCenters)
	return result, nil
}

func (f *fakeDbaasKeyspaceOps) ValidateTargetDataCenters(target *dbaasReplication) error {
	return validateTargetDataCenterNames(target, f.dataCenters)
}

func (f *fakeDbaasKeyspaceOps) AllDataCentersJoined() (bool, error) { return f.allJoined, nil }

func (f *fakeDbaasKeyspaceOps) ListKeyspaces() (map[string]*dbaasReplication, error) {
	result := map[string]*dbaasReplication{}
	for name, repl := range f.keyspaces {
		result[name] = repl.clone()
	}
	return result, nil
}

func (f *fakeDbaasKeyspaceOps) DbaasMetadataKeyspaces() (map[string]bool, error) {
	result := map[string]bool{}
	for name, ok := range f.metadataShape {
		result[name] = ok
	}
	return result, nil
}

func (f *fakeDbaasKeyspaceOps) LoadProgressIfExists() (map[string]string, bool, error) {
	result := map[string]string{}
	for name, step := range f.progress {
		result[name] = step
	}
	return result, f.progressTableExists, nil
}

func (f *fakeDbaasKeyspaceOps) EnsureProgressTable(target *dbaasReplication) error {
	f.progressTableExists = true
	f.events = append(f.events, "ensure_progress:"+target.format())
	return nil
}

func (f *fakeDbaasKeyspaceOps) SaveProgress(keyspace, step string) error {
	f.progressTableExists = true
	f.progress[keyspace] = step
	f.events = append(f.events, "save_progress:"+keyspace+":"+step)
	return nil
}

func (f *fakeDbaasKeyspaceOps) DeleteProgress(keyspace string) error {
	delete(f.progress, keyspace)
	f.events = append(f.events, "delete_progress:"+keyspace)
	return nil
}

func (f *fakeDbaasKeyspaceOps) GetKeyspaceReplication(keyspace string) (*dbaasReplication, error) {
	repl, ok := f.keyspaces[keyspace]
	if !ok {
		return nil, errors.New("keyspace not found")
	}
	return repl.clone(), nil
}

func (f *fakeDbaasKeyspaceOps) AlterKeyspace(keyspace string, repl *dbaasReplication) error {
	f.alterCalls++
	f.keyspaces[keyspace] = repl.clone()
	f.events = append(f.events, "alter:"+keyspace+":"+repl.format())
	return nil
}

func (f *fakeDbaasKeyspaceOps) WaitSchemaAgreement() error {
	f.events = append(f.events, "wait_schema")
	return nil
}

func (f *fakeDbaasKeyspaceOps) UpdateMetadataReplication(keyspace string, repl *dbaasReplication) error {
	f.events = append(f.events, "metadata:"+keyspace+":"+repl.format())
	return nil
}

func (f *fakeDbaasKeyspaceOps) CheckClusterPreconditions(keyspace string, diskRatio float64) error {
	f.precheckCalls++
	f.events = append(f.events, "precheck:"+keyspace)
	return nil
}

func (f *fakeDbaasKeyspaceOps) RepairLocalKeyspace(keyspace string) error {
	f.repairCalls++
	if f.failRepairAt > 0 && f.repairCalls == f.failRepairAt {
		f.events = append(f.events, "repair_fail:"+keyspace)
		return errors.New("repair interrupted")
	}
	f.events = append(f.events, "repair:"+keyspace)
	return nil
}

func dbaasTestServiceSpec(topology string, replicas ...int) *v1.CassandraSupplService {
	dcs := []*v1.DataCenter{}
	if len(replicas) == 0 {
		replicas = []int{3}
	}
	for i, r := range replicas {
		dcs = append(dcs, &v1.DataCenter{
			Name:     "dc" + string(rune('1'+i)),
			Replicas: r,
			Deploy:   true,
		})
	}
	return &v1.CassandraSupplService{
		Spec: v1.CassandraServiceSpec{
			Cassandra: v1.Cassandra{
				Install:          true,
				DeploymentSchema: &v1.DeploymentSchema{DataCenters: dcs},
			},
			Dbaas: v1.Dbaas{
				Install:          true,
				TopologyStrategy: topology,
			},
		},
	}
}

func mustDbaasReplication(t *testing.T, raw map[string]string) *dbaasReplication {
	t.Helper()
	repl, err := parseReplicationMap(raw)
	if err != nil {
		t.Fatalf("parse replication %v: %v", raw, err)
	}
	return repl
}

func mustDbaasCQLReplication(t *testing.T, value string) *dbaasReplication {
	t.Helper()
	repl, err := parseReplicationCQL(value)
	if err != nil {
		t.Fatalf("parse CQL replication %q: %v", value, err)
	}
	return repl
}

func mustTargetReplication(t *testing.T, value string) *dbaasReplication {
	t.Helper()
	repl, err := parseTargetReplication(value)
	if err != nil {
		t.Fatalf("parse target replication %q: %v", value, err)
	}
	return repl
}

func TestParseTargetReplicationStrict(t *testing.T) {
	simple, err := parseTargetReplication("{'class': 'SimpleStrategy', 'replication_factor': '3'}")
	if err != nil || simple.Class != replicationClassSimple || simple.SimpleRF != 3 {
		t.Fatalf("unexpected Simple parse: %+v err=%v", simple, err)
	}
	nts, err := parseTargetReplication("{'class': 'org.apache.cassandra.locator.NetworkTopologyStrategy', 'dc2': 2, 'dc1': 3}")
	if err != nil || nts.DataCenters["dc1"] != 3 || nts.DataCenters["dc2"] != 2 {
		t.Fatalf("unexpected NTS parse: %+v err=%v", nts, err)
	}
	if got := strings.Join(nts.dataCenterNames(), ","); got != "dc2,dc1" {
		t.Fatalf("expected target data center order preserved, got %s", got)
	}
	if _, err := parseTargetReplication("{'class': 'SimpleStrategy', 'replication_factor': 1}"); err != nil {
		t.Fatalf("expected valid Simple target: %v", err)
	}
	for _, invalid := range []string{
		"",
		"   ",
		"{'class': 'SimpleStrategy', 'replication_factor': 0}",
		"{'class': 'SimpleStrategy', 'replication_factor': 1, 'extra': 1}",
		"{'class': 'SimpleStrategy', 'replication_factor': 1}; DROP KEYSPACE x",
		"{'class': 'LocalStrategy'}",
		"{'class': 'NetworkTopologyStrategy'}",
		"{'class': 'NetworkTopologyStrategy', 'dc1': 1, 'dc1': 2}",
		"{'class': 'UnknownStrategy', 'replication_factor': 1}",
		"not a map",
	} {
		if _, err := parseTargetReplication(invalid); err == nil {
			t.Fatalf("expected invalid target rejection: %s", invalid)
		}
	}
	if err := validateKeyspaceIdentifier("ks;DROP"); err == nil {
		t.Fatal("expected invalid keyspace identifier rejection")
	}
}

func TestPlanSimpleToSimple(t *testing.T) {
	target := mustTargetReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 3}")
	current := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	plan, err := planNextReplicationStep(current, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'SimpleStrategy', 'replication_factor': '2'}" {
		t.Fatalf("expected Simple RF2 step, got %+v err=%v", plan, err)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'SimpleStrategy', 'replication_factor': '3'}" {
		t.Fatalf("expected Simple RF3 step, got %+v err=%v", plan, err)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || !plan.Done {
		t.Fatalf("expected Simple done, got %+v err=%v", plan, err)
	}

	// Equal or higher current Simple RF is never changed or lowered.
	equal := mustTargetReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	current = mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	plan, err = planNextReplicationStep(current, equal)
	if err != nil || !plan.Done {
		t.Fatalf("expected equal Simple RF to be no-op, got %+v err=%v", plan, err)
	}
	above := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 5}")
	plan, err = planNextReplicationStep(above, target)
	if err != nil || !plan.Done {
		t.Fatalf("expected higher Simple RF not lowered, got %+v err=%v", plan, err)
	}
}

func TestPlanSimpleToNTS(t *testing.T) {
	target := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 3, 'dc2': 2}")
	current := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	plan, err := planNextReplicationStep(current, target)
	if err != nil || plan.Done {
		t.Fatalf("expected conversion step, got %+v err=%v", plan, err)
	}
	if got := plan.Next.format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}" {
		t.Fatalf("unexpected first Simple->NTS step: %s", got)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected second Simple->NTS step: %+v err=%v", plan, err)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '1'}" {
		t.Fatalf("unexpected third Simple->NTS step: %+v err=%v", plan, err)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '2'}" {
		t.Fatalf("unexpected fourth Simple->NTS step: %+v err=%v", plan, err)
	}
	plan, err = planNextReplicationStep(plan.Next, target)
	if err != nil || !plan.Done {
		t.Fatalf("expected Simple->NTS done, got %+v err=%v", plan, err)
	}

	// First DC uses target order; high Simple RF is preserved on conversion.
	orderTarget := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc2': 2, 'dc1': 3}")
	plan, err = planNextReplicationStep(current, orderTarget)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc2': '2'}" {
		t.Fatalf("expected first target DC raised on conversion, got %+v err=%v", plan, err)
	}
	high := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 5}")
	plan, err = planNextReplicationStep(high, target)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc1': '5'}" {
		t.Fatalf("expected conversion at current high RF, got %+v err=%v", plan, err)
	}
	currentHighNTS := plan.Next
	for {
		plan, err = planNextReplicationStep(currentHighNTS, target)
		if err != nil {
			t.Fatalf("unexpected high RF conversion error: %v", err)
		}
		if plan.Done {
			break
		}
		currentHighNTS = plan.Next
	}
	if currentHighNTS.DataCenters["dc1"] != 5 || currentHighNTS.DataCenters["dc2"] != 2 {
		t.Fatalf("expected high RF never lowered and other DCs raised to target, got %+v", currentHighNTS.DataCenters)
	}

	// Conversion always happens even when Simple RF already equals target RF.
	equalTarget := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 1}")
	plan, err = planNextReplicationStep(current, equalTarget)
	if err != nil || plan.Done || plan.Next.format() != "{'class': 'NetworkTopologyStrategy', 'dc1': '1'}" {
		t.Fatalf("expected Simple->NTS conversion at equal RF, got %+v err=%v", plan, err)
	}
}

func TestPlanNTSToNTS(t *testing.T) {
	target := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 3, 'dc2': 2, 'dc3': 2}")
	current := mustDbaasCQLReplication(t,
		"{'class': 'NetworkTopologyStrategy', 'dc1': '1', 'dc2': '5', 'legacy': '4'}")
	var steps []string
	for {
		plan, err := planNextReplicationStep(current, target)
		if err != nil {
			t.Fatalf("unexpected plan error: %v", err)
		}
		if plan.Done {
			break
		}
		steps = append(steps, plan.Next.format())
		current = plan.Next
	}
	want := []string{
		"{'class': 'NetworkTopologyStrategy', 'dc1': '2', 'dc2': '5', 'legacy': '4'}",
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'legacy': '4'}",
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'dc3': '1', 'legacy': '4'}",
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'dc3': '2', 'legacy': '4'}",
	}
	if strings.Join(steps, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected NTS->NTS steps:\n got: %v\nwant: %v", steps, want)
	}
	if current.DataCenters["dc2"] != 5 || current.DataCenters["legacy"] != 4 {
		t.Fatalf("higher and other DCs must remain unchanged: %+v", current.DataCenters)
	}

	// All target DCs already at or above target => no update.
	current = mustDbaasCQLReplication(t,
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'legacy': '4'}")
	noUpdateTarget := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 2, 'dc2': 2}")
	plan, err := planNextReplicationStep(current, noUpdateTarget)
	if err != nil || !plan.Done {
		t.Fatalf("expected NTS no-op, got %+v err=%v", plan, err)
	}
}

func TestPlanNTSToSimple(t *testing.T) {
	target := mustTargetReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 3}")
	current := mustDbaasCQLReplication(t,
		"{'class': 'NetworkTopologyStrategy', 'dc1': '1', 'dc2': '5', 'legacy': '4'}")
	var steps []string
	for {
		plan, err := planNextReplicationStep(current, target)
		if err != nil {
			t.Fatalf("unexpected plan error: %v", err)
		}
		if plan.Done {
			break
		}
		steps = append(steps, plan.Next.format())
		current = plan.Next
	}
	want := []string{
		"{'class': 'NetworkTopologyStrategy', 'dc1': '2', 'dc2': '5', 'legacy': '4'}",
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'legacy': '4'}",
	}
	if strings.Join(steps, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected NTS->Simple steps:\n got: %v\nwant: %v", steps, want)
	}
	if current.Class != replicationClassNetwork {
		t.Fatalf("expected NTS class kept, got %s", current.Class)
	}
	// dc3/dc4 are deployment DCs but were not in the keyspace; they must not be added.
	if _, exists := current.DataCenters["dc3"]; exists {
		t.Fatalf("NTS->Simple must not add new DCs: %+v", current.DataCenters)
	}
	if current.DataCenters["dc2"] != 5 || current.DataCenters["legacy"] != 4 {
		t.Fatalf("NTS->Simple must not lower or touch higher DCs: %+v", current.DataCenters)
	}

	allAtOrAbove := mustDbaasCQLReplication(t,
		"{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5'}")
	plan, err := planNextReplicationStep(allAtOrAbove, target)
	if err != nil || !plan.Done {
		t.Fatalf("expected NTS->Simple no-op when all existing DCs >= target RF, got %+v err=%v", plan, err)
	}
}

func TestDbaasKeyspaceEligibilityAndExclusions(t *testing.T) {
	simpleTarget := mustTargetReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 3}")
	ntsTarget := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 3}")
	simple1 := mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"})
	simple3 := mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "3"})
	below := mustDbaasReplication(t, map[string]string{"class": "NetworkTopologyStrategy", "dc1": "1"})
	atTarget := mustDbaasReplication(t, map[string]string{"class": "NetworkTopologyStrategy", "dc1": "3"})
	above := mustDbaasReplication(t, map[string]string{"class": "NetworkTopologyStrategy", "dc1": "5"})
	local := mustDbaasReplication(t, map[string]string{"class": "LocalStrategy"})

	if !isDbaasKeyspaceEligible(simple1, simpleTarget, true, false) {
		t.Fatal("SimpleStrategy below target should be eligible")
	}
	if isDbaasKeyspaceEligible(simple3, simpleTarget, true, false) {
		t.Fatal("SimpleStrategy at target must not be eligible")
	}
	if !isDbaasKeyspaceEligible(simple1, ntsTarget, true, false) {
		t.Fatal("SimpleStrategy->NTS should always be eligible")
	}
	if !isDbaasKeyspaceEligible(simple3, ntsTarget, true, false) {
		t.Fatal("SimpleStrategy->NTS should be eligible even when RF >= target")
	}
	if isDbaasKeyspaceEligible(simple1, simpleTarget, false, false) {
		t.Fatal("keyspace without DBaaS metadata shape must not be eligible")
	}
	if !isDbaasKeyspaceEligible(simple1, simpleTarget, false, true) {
		t.Fatal("keyspace with progress row must always remain eligible")
	}
	if !isDbaasKeyspaceEligible(below, ntsTarget, true, false) {
		t.Fatal("NTS keyspace below target should be eligible")
	}
	if isDbaasKeyspaceEligible(atTarget, ntsTarget, true, false) {
		t.Fatal("NTS keyspace already at target must not be eligible")
	}
	if isDbaasKeyspaceEligible(above, ntsTarget, true, false) {
		t.Fatal("NTS keyspace above target must not be eligible for lowering")
	}
	if isDbaasKeyspaceEligible(local, ntsTarget, true, false) {
		t.Fatal("LocalStrategy keyspace must not be eligible")
	}
	for _, excluded := range []string{"system", "system_auth", "system_schema", "dbaas_ops", "reaper_db", "ssh", "backup_markers"} {
		if !isExcludedDbaasKeyspace(excluded) {
			t.Fatalf("expected %s to be excluded", excluded)
		}
	}
	if isExcludedDbaasKeyspace("app_db") {
		t.Fatal("application keyspace must not be excluded")
	}
}

func TestDbaasKeyspacesUpgradeRF1Data(t *testing.T) {
	spec := dbaasTestServiceSpec("{'class': 'NetworkTopologyStrategy', 'dc1': '3'}")
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"}),
		},
		map[string]bool{"appks": true},
	)
	if err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected final replication: %s", got)
	}
	if len(ops.progress) != 0 {
		t.Fatalf("expected progress row deleted, got %v", ops.progress)
	}
	if ops.alterCalls != 2 || ops.repairCalls != 2 {
		t.Fatalf("expected 2 alters and 2 repairs, got alters=%d repairs=%d events=%v",
			ops.alterCalls, ops.repairCalls, ops.events)
	}
	sequence := []string{}
	for _, event := range ops.events {
		if strings.HasPrefix(event, "alter:") || strings.HasPrefix(event, "repair:") ||
			strings.HasPrefix(event, "wait_schema") || strings.HasPrefix(event, "metadata:") ||
			strings.HasPrefix(event, "delete_progress:") {
			sequence = append(sequence, event)
		}
	}
	want := []string{
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '2'}",
		"wait_schema",
		"repair:appks",
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"wait_schema",
		"repair:appks",
		"metadata:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"delete_progress:appks",
	}
	if strings.Join(sequence, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected operation sequence:\n got: %v\nwant: %v", sequence, want)
	}
}

func TestDbaasKeyspacesComparisonMigrations(t *testing.T) {
	cases := []struct {
		name          string
		target        string
		current       map[string]string
		wantFinal     string
		wantAlters    int
		wantRepairs   int
		metadataShape bool
	}{
		{
			name:          "Simple to Simple raises stepwise",
			target:        "{'class': 'SimpleStrategy', 'replication_factor': 3}",
			current:       map[string]string{"class": "SimpleStrategy", "replication_factor": "1"},
			wantFinal:     "{'class': 'SimpleStrategy', 'replication_factor': '3'}",
			wantAlters:    2,
			wantRepairs:   2,
			metadataShape: true,
		},
		{
			name:          "Simple to NTS always converts",
			target:        "{'class': 'NetworkTopologyStrategy', 'dc1': 3}",
			current:       map[string]string{"class": "SimpleStrategy", "replication_factor": "3"},
			wantFinal:     "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
			wantAlters:    1,
			wantRepairs:   1,
			metadataShape: true,
		},
		{
			name:          "NTS to NTS raises missing and lower DCs only",
			target:        "{'class': 'NetworkTopologyStrategy', 'dc1': 3, 'dc2': 2, 'dc3': 2}",
			current:       map[string]string{"class": "NetworkTopologyStrategy", "dc1": "1", "dc2": "5", "legacy": "4"},
			wantFinal:     "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'dc3': '2', 'legacy': '4'}",
			wantAlters:    4,
			wantRepairs:   4,
			metadataShape: true,
		},
		{
			name:          "NTS to Simple keeps NTS and raises existing DCs only",
			target:        "{'class': 'SimpleStrategy', 'replication_factor': 3}",
			current:       map[string]string{"class": "NetworkTopologyStrategy", "dc1": "1", "dc2": "5", "legacy": "4"},
			wantFinal:     "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5', 'legacy': '4'}",
			wantAlters:    2,
			wantRepairs:   2,
			metadataShape: true,
		},
		{
			name:          "Simple RF1 with two replicas no change",
			target:        "{'class': 'SimpleStrategy', 'replication_factor': 1}",
			current:       map[string]string{"class": "SimpleStrategy", "replication_factor": "1"},
			wantFinal:     "{'class': 'SimpleStrategy', 'replication_factor': '1'}",
			wantAlters:    0,
			wantRepairs:   0,
			metadataShape: true,
		},
		{
			name:          "NTS already meeting target no change",
			target:        "{'class': 'NetworkTopologyStrategy', 'dc1': 2}",
			current:       map[string]string{"class": "NetworkTopologyStrategy", "dc1": "3", "dc2": "5"},
			wantFinal:     "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '5'}",
			wantAlters:    0,
			wantRepairs:   0,
			metadataShape: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replicas := []int{3}
			if strings.Contains(tc.name, "two replicas") {
				replicas = []int{2}
			}
			spec := dbaasTestServiceSpec(tc.target, replicas...)
			ops := newFakeDbaasOps(
				map[string]*dbaasReplication{"appks": mustDbaasReplication(t, tc.current)},
				map[string]bool{"appks": tc.metadataShape},
			)
			if err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop()); err != nil {
				t.Fatalf("migration failed: %v", err)
			}
			if got := ops.keyspaces["appks"].format(); got != tc.wantFinal {
				t.Fatalf("unexpected final replication: got %s want %s", got, tc.wantFinal)
			}
			if ops.alterCalls != tc.wantAlters || ops.repairCalls != tc.wantRepairs {
				t.Fatalf("unexpected alter/repair counts: got %d/%d want %d/%d events=%v",
					ops.alterCalls, ops.repairCalls, tc.wantAlters, tc.wantRepairs, ops.events)
			}
			if len(ops.progress) != 0 {
				t.Fatalf("expected progress cleared, got %v", ops.progress)
			}
		})
	}
}

func TestDbaasKeyspacesProgressRowAlwaysUnfinishedWork(t *testing.T) {
	spec := dbaasTestServiceSpec("{'class': 'NetworkTopologyStrategy', 'dc1': 3}")
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t,
				map[string]string{"class": "NetworkTopologyStrategy", "dc1": "2"}),
		},
		map[string]bool{},
	)
	ops.progressTableExists = true
	ops.progress["appks"] = "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}"
	if err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected final replication: %s", got)
	}
	if len(ops.progress) != 0 {
		t.Fatalf("expected progress row cleared, got %v", ops.progress)
	}
	if ops.alterCalls < 2 {
		t.Fatalf("expected saved step reapplied before advancing, events=%v", ops.events)
	}
}

func TestDbaasKeyspacesRestartMidRepair(t *testing.T) {
	spec := dbaasTestServiceSpec("{'class': 'NetworkTopologyStrategy', 'dc1': 3}")
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"}),
		},
		map[string]bool{"appks": true},
	)
	ops.failRepairAt = 1
	err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop())
	if err == nil {
		t.Fatal("expected migration failure during repair")
	}
	if ops.progress["appks"] != "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}" {
		t.Fatalf("expected saved progress step to remain, got %v", ops.progress)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}" {
		t.Fatalf("expected current replication at first step, got %s", got)
	}

	// Simulate operator restart: a new call resumes the saved step, re-applies
	// the ALTER and repairs it before advancing.
	ops.failRepairAt = 0
	if err := migrateDbaasKeyspaces(spec, ops, true, zap.NewNop()); err != nil {
		t.Fatalf("resume migration failed: %v", err)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3'}" {
		t.Fatalf("unexpected final replication after resume: %s", got)
	}
	if len(ops.progress) != 0 {
		t.Fatalf("expected progress cleared after completion, got %v", ops.progress)
	}
	sequence := []string{}
	for _, event := range ops.events {
		if strings.HasPrefix(event, "alter:") || strings.HasPrefix(event, "repair:") ||
			strings.HasPrefix(event, "repair_fail:") || strings.HasPrefix(event, "metadata:") {
			sequence = append(sequence, event)
		}
	}
	want := []string{
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '2'}",
		"repair_fail:appks",
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '2'}",
		"repair:appks",
		"alter:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
		"repair:appks",
		"metadata:appks:{'class': 'NetworkTopologyStrategy', 'dc1': '3'}",
	}
	if strings.Join(sequence, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected restart sequence:\n got: %v\nwant: %v", sequence, want)
	}
}

func TestDbaasKeyspacesSecondRunDoesNothing(t *testing.T) {
	spec := dbaasTestServiceSpec("{'class': 'NetworkTopologyStrategy', 'dc1': 3}")
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"}),
		},
		map[string]bool{"appks": true},
	)
	if err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	eventsBefore := len(ops.events)
	if err := migrateDbaasKeyspaces(spec, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("second migration failed: %v", err)
	}
	if err := migrateDbaasKeyspaces(spec, ops, true, zap.NewNop()); err != nil {
		t.Fatalf("resume-only migration failed: %v", err)
	}
	if len(ops.events) != eventsBefore || ops.alterCalls != 2 || ops.repairCalls != 2 {
		t.Fatalf("second run must do nothing: events=%v alters=%d repairs=%d",
			ops.events, ops.alterCalls, ops.repairCalls)
	}
}

func TestDbaasKeyspacesOnlyServicesChartChanges(t *testing.T) {
	// CassandraDeployment DC details (fake ops.dataCenters) stay unchanged;
	// only CassandraSupplService.dbaas.topologyStrategy changes.
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"}),
		},
		map[string]bool{"appks": true},
	)
	before := dbaasTestServiceSpec("{'class': 'SimpleStrategy', 'replication_factor': 1}")
	if err := migrateDbaasKeyspaces(before, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("initial no-op migration failed: %v", err)
	}
	if ops.alterCalls != 0 {
		t.Fatalf("initial matching topology must do nothing, events=%v", ops.events)
	}
	after := dbaasTestServiceSpec("{'class': 'NetworkTopologyStrategy', 'dc1': 3, 'dc2': 3, 'dc3': 3}")
	if err := migrateDbaasKeyspaces(after, ops, false, zap.NewNop()); err != nil {
		t.Fatalf("services-only upgrade migration failed: %v", err)
	}
	if got := ops.keyspaces["appks"].format(); got != "{'class': 'NetworkTopologyStrategy', 'dc1': '3', 'dc2': '3', 'dc3': '3'}" {
		t.Fatalf("unexpected final replication: %s", got)
	}
	if ops.alterCalls != 8 || ops.repairCalls != 8 {
		t.Fatalf("expected stepwise update to all DCs, got alters=%d repairs=%d", ops.alterCalls, ops.repairCalls)
	}
}

func TestDbaasKeyspacesTargetValidation(t *testing.T) {
	ops := newFakeDbaasOps(
		map[string]*dbaasReplication{
			"appks": mustDbaasReplication(t, map[string]string{"class": "SimpleStrategy", "replication_factor": "1"}),
		},
		map[string]bool{"appks": true},
	)
	// Empty target skips without touching ops.
	eventsBefore := len(ops.events)
	if err := migrateDbaasKeyspaces(dbaasTestServiceSpec(""), ops, false, zap.NewNop()); err != nil {
		t.Fatalf("empty target should skip: %v", err)
	}
	if len(ops.events) != eventsBefore || ops.alterCalls != 0 {
		t.Fatalf("empty target must not perform operations: %v", ops.events)
	}
	// Malformed target fails.
	if err := migrateDbaasKeyspaces(dbaasTestServiceSpec("{'class':'SimpleStrategy','replication_factor':'0'}"), ops, false, zap.NewNop()); err == nil {
		t.Fatal("expected invalid target error")
	}
	// Target NTS referencing unknown data center fails cluster DC-name health check.
	if err := migrateDbaasKeyspaces(dbaasTestServiceSpec("{'class':'NetworkTopologyStrategy','missing':'3'}"), ops, false, zap.NewNop()); err == nil {
		t.Fatal("expected unknown target data center error")
	}
}

func TestValidateSavedReplicationStep(t *testing.T) {
	target := mustTargetReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': 3}")
	current := mustDbaasCQLReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}")
	lower := mustDbaasCQLReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': '1'}")
	if err := validateSavedReplicationStep(lower, current, target); err == nil {
		t.Fatal("expected saved lower step rejection")
	}
	valid := mustDbaasCQLReplication(t, "{'class': 'NetworkTopologyStrategy', 'dc1': '2'}")
	if err := validateSavedReplicationStep(valid, current, target); err != nil {
		t.Fatalf("expected saved step validation success: %v", err)
	}
	// Saved Simple step is valid for Simple-only migration and cannot lower RF.
	simpleTarget := mustTargetReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 3}")
	simpleCurrent := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	savedSimple := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 2}")
	if err := validateSavedReplicationStep(savedSimple, simpleCurrent, simpleTarget); err != nil {
		t.Fatalf("expected valid saved Simple step: %v", err)
	}
	lowerSimple := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 1}")
	simpleCurrent2 := mustDbaasCQLReplication(t, "{'class': 'SimpleStrategy', 'replication_factor': 2}")
	if err := validateSavedReplicationStep(lowerSimple, simpleCurrent2, simpleTarget); err == nil {
		t.Fatal("expected saved lower Simple step rejection")
	}
}

func TestDbaasKeyspacePrecheckHelpers(t *testing.T) {
	okStatus := `Datacenter: dc1
--  Address     Load       Tokens  Owns (effective)  Host ID  Rack
UN  10.0.0.1   1.2 GiB    256     100.0%            id1      rack1
UN  10.0.0.2   1.1 GiB    256     100.0%            id2      rack1
`
	if err := parseNodetoolStatusAllUN(okStatus); err != nil {
		t.Fatalf("unexpected status error: %v", err)
	}
	if err := parseNodetoolStatusAllUN(strings.Replace(okStatus, "UN  10.0.0.2", "DN  10.0.0.2", 1)); err == nil {
		t.Fatal("expected DN node rejection")
	}
	if err := checkDiskHeadroomOutput("pod-0", "ks", "1000 2000", 3); err == nil {
		t.Fatal("expected insufficient disk error")
	}
	if err := checkDiskHeadroomOutput("pod-0", "ks", "1000 5000", 3); err != nil {
		t.Fatalf("expected sufficient disk, got %v", err)
	}
	if err := checkDiskHeadroomOutput("pod-0", "ks", "0 0", 3); err != nil {
		t.Fatalf("empty keyspace should skip disk check, got %v", err)
	}
}
