package cassandra

import "testing"

func TestParseCQLReplicationStrict(t *testing.T) {
	repl, err := ParseCQLReplication("{'class':'SimpleStrategy','replication_factor':'3'}")
	if err != nil || repl.Class != SimpleStrategyClass || repl.SimpleRF != 3 {
		t.Fatalf("unexpected parse result: %+v err=%v", repl, err)
	}
	nts, err := ParseCQLReplication("{'class':'org.apache.cassandra.locator.NetworkTopologyStrategy','dc1':'3','dc2':2}")
	if err != nil || nts.DataCenters["dc1"] != 3 || nts.DataCenters["dc2"] != 2 {
		t.Fatalf("unexpected NTS parse result: %+v err=%v", nts, err)
	}
	for _, invalid := range []string{
		"{'class':'SimpleStrategy','replication_factor':'0'}",
		"{'class':'SimpleStrategy','replication_factor':'1'};DROP KEYSPACE x",
		"{'class':'LocalStrategy'}",
		"{'class':'NetworkTopologyStrategy'}",
		"{'class':'NetworkTopologyStrategy','dc1':'1','dc1':'2'}",
		"{'class':'SimpleStrategy','replication_factor':'1','extra':'x'}",
		"",
	} {
		if _, err := ParseCQLReplication(invalid); err == nil {
			t.Fatalf("expected invalid replication rejection: %s", invalid)
		}
	}
}

func TestValidateReplicationAgainstDefault(t *testing.T) {
	if _, err := ValidateReplicationAgainstDefault(
		"{'class':'SimpleStrategy','replication_factor':'1'}",
		"{'class':'SimpleStrategy','replication_factor':'3'}"); err == nil {
		t.Fatal("expected RF below default rejection")
	}
	got, err := ValidateReplicationAgainstDefault(
		"{'class':'SimpleStrategy','replication_factor':'3'}",
		"{'class':'SimpleStrategy','replication_factor':'3'}")
	if err != nil || got != "{'class': 'SimpleStrategy', 'replication_factor': '3'}" {
		t.Fatalf("unexpected canonical value %q err=%v", got, err)
	}
	if _, err := ValidateReplicationAgainstDefault(
		"{'class':'NetworkTopologyStrategy','dc1':'1'}",
		"{'class':'NetworkTopologyStrategy','dc1':'3'}"); err == nil {
		t.Fatal("expected NTS below default rejection")
	}
	if _, err := ValidateReplicationAgainstDefault(
		"{'class':'NetworkTopologyStrategy','dc1':'3'}",
		"{'class':'NetworkTopologyStrategy','dc1':'3'}"); err != nil {
		t.Fatalf("expected NTS equal default accepted: %v", err)
	}
	if _, err := ValidateReplicationAgainstDefault(
		"{'class':'NetworkTopologyStrategy','dc2':'3'}",
		"{'class':'NetworkTopologyStrategy','dc1':'3'}"); err == nil {
		t.Fatal("expected missing default data center rejection")
	}
}
