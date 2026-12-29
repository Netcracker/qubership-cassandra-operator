package dbaas

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "github.com/Netcracker/qubership-cassandra-supplementary/api/v1alpha1"
	"github.com/Netcracker/qubership-cassandra-supplementary/pkg/utils"
	cql "github.com/Netcracker/qubership-cql-driver"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/constants"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/core"
	"github.com/gocql/gocql"
	"go.uber.org/zap"
	v1core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	dbaasOpsKeyspace             = "dbaas_ops"
	replicationProgressTable     = "replication_progress"
	diskHeadroomPercent          = 20
	cassandraDataDirectory       = "/var/lib/cassandra/data"
	replicationClassSimple       = "SimpleStrategy"
	replicationClassNetwork      = "NetworkTopologyStrategy"
	replicationClassLocal        = "LocalStrategy"
	replicationProgressTableName = dbaasOpsKeyspace + "." + replicationProgressTable
	cassandraDeploymentName      = "cassandra-operator"
)

var (
	dbaasKeyspaceIdentifierRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dbaasDCNameRegexp             = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// UpdateDbaasKeyspacesReplication raises existing DBaaS keyspaces to the
// topology strategy configured in CassandraSupplService, step-by-step,
// repairing after every ALTER KEYSPACE.
type UpdateDbaasKeyspacesReplication struct {
	core.DefaultExecutable
	// ResumeOnly is used by the pre-deploy builder to resume an interrupted
	// upgrade without touching the cluster when there is no unfinished row.
	ResumeOnly bool
}

func (r *UpdateDbaasKeyspacesReplication) Condition(ctx core.ExecutionContext) (bool, error) {
	spec, ok := ctx.Get(constants.ContextSpec).(*v1.CassandraSupplService)
	if !ok || spec == nil || !spec.Spec.Cassandra.Install {
		return false, nil
	}
	log, _ := ctx.Get(constants.ContextLogger).(*zap.Logger)
	if log == nil {
		log = zap.NewNop()
	}

	rawTarget := strings.TrimSpace(spec.Spec.Dbaas.TopologyStrategy)
	if rawTarget == "" {
		log.Info("DBaaS topology strategy is empty, skipping keyspace replication update")
		return false, nil
	}
	target, err := parseTargetReplication(rawTarget)
	if err != nil {
		return false, fmt.Errorf("invalid spec.dbaas.topologyStrategy: %w", err)
	}
	if r.ResumeOnly {
		if changed, ok := ctx.Get(constants.ContextSpecHasChanges).(bool); ok && changed {
			return false, nil
		}
	}

	ops, err := newCassandraDbaasKeyspaceOps(ctx)
	if err != nil {
		return false, err
	}
	dataCenters, err := ops.ClusterDataCenters()
	if err != nil {
		return false, err
	}
	if len(dataCenters) == 0 || !dataCenters[0].Deploy {
		return false, nil
	}
	if err := ops.ValidateTargetDataCenters(target); err != nil {
		return false, err
	}
	joined, err := ops.AllDataCentersJoined()
	if err != nil {
		return false, err
	}
	if !joined {
		return false, nil
	}
	if r.ResumeOnly {
		progress, exists, err := ops.LoadProgressIfExists()
		if err != nil {
			return false, err
		}
		if !exists || len(progress) == 0 {
			return false, nil
		}
	}
	return true, nil
}

func (r *UpdateDbaasKeyspacesReplication) Execute(ctx core.ExecutionContext) error {
	spec := ctx.Get(constants.ContextSpec).(*v1.CassandraSupplService)
	log, _ := ctx.Get(constants.ContextLogger).(*zap.Logger)
	if log == nil {
		log = zap.NewNop()
	}
	ops, err := newCassandraDbaasKeyspaceOps(ctx)
	if err != nil {
		return err
	}
	return migrateDbaasKeyspaces(spec, ops, r.ResumeOnly, log)
}

type dbaasReplication struct {
	Class           string
	SimpleRF        int
	DataCenters     map[string]int
	DataCenterOrder []string
}

func (r *dbaasReplication) format() string {
	switch r.Class {
	case replicationClassSimple:
		return fmt.Sprintf("{'class': '%s', 'replication_factor': '%d'}", replicationClassSimple, r.SimpleRF)
	case replicationClassNetwork:
		names := sortedIntKeys(r.DataCenters)
		parts := []string{fmt.Sprintf("'class': '%s'", replicationClassNetwork)}
		for _, dc := range names {
			parts = append(parts, fmt.Sprintf("'%s': '%d'", dc, r.DataCenters[dc]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case replicationClassLocal:
		return fmt.Sprintf("{'class': '%s'}", replicationClassLocal)
	default:
		return fmt.Sprintf("{'class': '%s'}", r.Class)
	}
}

func (r *dbaasReplication) clone() *dbaasReplication {
	if r == nil {
		return nil
	}
	out := &dbaasReplication{
		Class:    r.Class,
		SimpleRF: r.SimpleRF,
	}
	if r.DataCenters != nil {
		out.DataCenters = make(map[string]int, len(r.DataCenters))
		for dc, rf := range r.DataCenters {
			out.DataCenters[dc] = rf
		}
	}
	if len(r.DataCenterOrder) > 0 {
		out.DataCenterOrder = append([]string(nil), r.DataCenterOrder...)
	}
	return out
}

func (r *dbaasReplication) dataCenterNames() []string {
	if r == nil {
		return nil
	}
	if len(r.DataCenterOrder) > 0 {
		names := make([]string, 0, len(r.DataCenters))
		seen := map[string]bool{}
		for _, dc := range r.DataCenterOrder {
			if _, ok := r.DataCenters[dc]; ok && !seen[dc] {
				names = append(names, dc)
				seen[dc] = true
			}
		}
		if len(names) == len(r.DataCenters) {
			return names
		}
	}
	return sortedIntKeys(r.DataCenters)
}

func normalizeReplicationClass(raw string) string {
	value := unquoteCQLValue(strings.TrimSpace(raw))
	if idx := strings.LastIndex(value, "."); idx >= 0 {
		value = value[idx+1:]
	}
	return value
}

func parseReplicationMap(raw map[string]string) (*dbaasReplication, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("replication map is empty")
	}
	classRaw, ok := raw["class"]
	if !ok || strings.TrimSpace(classRaw) == "" {
		return nil, fmt.Errorf("replication class is required")
	}
	class := normalizeReplicationClass(classRaw)
	switch class {
	case replicationClassSimple:
		rfRaw, ok := raw["replication_factor"]
		if !ok {
			return nil, fmt.Errorf("replication_factor is required for SimpleStrategy")
		}
		rf, err := parsePositiveInt(rfRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid replication_factor: %w", err)
		}
		for key := range raw {
			if key != "class" && key != "replication_factor" {
				return nil, fmt.Errorf("unexpected key %q in SimpleStrategy replication", key)
			}
		}
		return &dbaasReplication{Class: replicationClassSimple, SimpleRF: rf}, nil
	case replicationClassNetwork:
		dcs := map[string]int{}
		for key, value := range raw {
			if key == "class" {
				continue
			}
			if !dbaasDCNameRegexp.MatchString(key) {
				return nil, fmt.Errorf("invalid data center name %q", key)
			}
			rf, err := parsePositiveInt(value)
			if err != nil {
				return nil, fmt.Errorf("invalid replication factor for data center %q: %w", key, err)
			}
			dcs[key] = rf
		}
		if len(dcs) == 0 {
			return nil, fmt.Errorf("NetworkTopologyStrategy requires at least one data center")
		}
		return &dbaasReplication{Class: replicationClassNetwork, DataCenters: dcs}, nil
	case replicationClassLocal:
		return &dbaasReplication{Class: replicationClassLocal}, nil
	default:
		// Unknown classes are preserved so system/custom keyspaces can be skipped.
		return &dbaasReplication{Class: class}, nil
	}
}

func parseReplicationCQL(value string) (*dbaasReplication, error) {
	s := strings.TrimSpace(value)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, fmt.Errorf("replication must be a CQL map enclosed in braces")
	}
	rest := strings.TrimSpace(s[1 : len(s)-1])
	if rest == "" {
		return nil, fmt.Errorf("replication map is empty")
	}
	entries, err := splitCQLTopLevel(rest, ',')
	if err != nil {
		return nil, err
	}
	raw := map[string]string{}
	keyOrder := make([]string, 0, len(entries))
	for _, entry := range entries {
		parts, err := splitCQLTopLevel(entry, ':')
		if err != nil {
			return nil, err
		}
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid replication entry %q", strings.TrimSpace(entry))
		}
		key := unquoteCQLValue(strings.TrimSpace(parts[0]))
		val := unquoteCQLValue(strings.TrimSpace(parts[1]))
		if key == "" || val == "" {
			return nil, fmt.Errorf("empty replication key or value")
		}
		if _, exists := raw[key]; exists {
			return nil, fmt.Errorf("duplicate replication key %q", key)
		}
		raw[key] = val
		keyOrder = append(keyOrder, key)
	}
	repl, err := parseReplicationMap(raw)
	if err != nil {
		return nil, err
	}
	if repl.Class == replicationClassNetwork {
		for _, key := range keyOrder {
			if key == "class" {
				continue
			}
			if _, ok := repl.DataCenters[key]; ok {
				repl.DataCenterOrder = append(repl.DataCenterOrder, key)
			}
		}
	}
	return repl, nil
}

func parseTargetReplication(value string) (*dbaasReplication, error) {
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("topology strategy is empty")
	}
	repl, err := parseReplicationCQL(value)
	if err != nil {
		return nil, err
	}
	switch repl.Class {
	case replicationClassSimple:
		if repl.SimpleRF < 1 {
			return nil, fmt.Errorf("SimpleStrategy replication_factor must be >= 1")
		}
	case replicationClassNetwork:
		if len(repl.DataCenters) == 0 {
			return nil, fmt.Errorf("NetworkTopologyStrategy requires at least one data center")
		}
		for dc, rf := range repl.DataCenters {
			if rf < 1 {
				return nil, fmt.Errorf("invalid replication factor %d for data center %q", rf, dc)
			}
		}
	default:
		return nil, fmt.Errorf("unsupported target replication class %q", repl.Class)
	}
	return repl, nil
}

func splitCQLTopLevel(s string, delimiter rune) ([]string, error) {
	var parts []string
	var current strings.Builder
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != 0 {
			current.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			current.WriteRune(r)
			continue
		}
		if r == delimiter {
			parts = append(parts, current.String())
			current.Reset()
			continue
		}
		current.WriteRune(r)
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in replication map")
	}
	parts = append(parts, current.String())
	return parts, nil
}

func unquoteCQLValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parsePositiveInt(raw string) (int, error) {
	value := strings.TrimSpace(unquoteCQLValue(raw))
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("must be an integer")
	}
	if n < 1 {
		return 0, fmt.Errorf("must be >= 1")
	}
	return n, nil
}

func validateKeyspaceIdentifier(name string) error {
	if !dbaasKeyspaceIdentifierRegexp.MatchString(name) {
		return fmt.Errorf("invalid keyspace identifier %q", name)
	}
	return nil
}

type replicationUpdatePlan struct {
	Next *dbaasReplication
	Done bool
}

// planNextReplicationStep returns the next safe step (RF +1 in one DC where
// applicable). Existing replication factors are never lowered.
func planNextReplicationStep(current, target *dbaasReplication) (replicationUpdatePlan, error) {
	if current == nil {
		return replicationUpdatePlan{}, fmt.Errorf("current replication is nil")
	}
	if target == nil {
		return replicationUpdatePlan{}, fmt.Errorf("target replication is nil")
	}
	switch target.Class {
	case replicationClassSimple, replicationClassNetwork:
	default:
		return replicationUpdatePlan{}, fmt.Errorf("unsupported target replication class %q", target.Class)
	}

	switch current.Class {
	case replicationClassSimple:
		if current.SimpleRF < 1 {
			return replicationUpdatePlan{}, fmt.Errorf("invalid SimpleStrategy replication factor")
		}
		switch target.Class {
		case replicationClassSimple:
			if current.SimpleRF < target.SimpleRF {
				nextRF := current.SimpleRF + 1
				if nextRF > target.SimpleRF {
					nextRF = target.SimpleRF
				}
				return replicationUpdatePlan{Next: &dbaasReplication{
					Class:    replicationClassSimple,
					SimpleRF: nextRF,
				}}, nil
			}
			return replicationUpdatePlan{Done: true}, nil
		case replicationClassNetwork:
			// Always convert SimpleStrategy to NetworkTopologyStrategy in
			// the first target DC, at min(current+1, target), or at current
			// RF if it is already >= target. Remaining target DCs are added
			// by subsequent NTS steps.
			dcNames := target.dataCenterNames()
			if len(dcNames) == 0 {
				return replicationUpdatePlan{}, fmt.Errorf("target NetworkTopologyStrategy has no data centers")
			}
			first := dcNames[0]
			nextRF := current.SimpleRF
			if current.SimpleRF < target.DataCenters[first] {
				nextRF = current.SimpleRF + 1
				if nextRF > target.DataCenters[first] {
					nextRF = target.DataCenters[first]
				}
			}
			return replicationUpdatePlan{Next: &dbaasReplication{
				Class:       replicationClassNetwork,
				DataCenters: map[string]int{first: nextRF},
			}}, nil
		}
	case replicationClassNetwork:
		switch target.Class {
		case replicationClassSimple:
			// Keep NetworkTopologyStrategy; raise only DCs already present
			// in the keyspace that are below target RF.
			stepDCs := make(map[string]int, len(current.DataCenters))
			for dc, rf := range current.DataCenters {
				stepDCs[dc] = rf
			}
			for _, dc := range current.dataCenterNames() {
				if stepDCs[dc] < target.SimpleRF {
					stepDCs[dc]++
					return replicationUpdatePlan{Next: &dbaasReplication{
						Class:       replicationClassNetwork,
						DataCenters: stepDCs,
					}}, nil
				}
			}
			return replicationUpdatePlan{Done: true}, nil
		case replicationClassNetwork:
			stepDCs := make(map[string]int, len(current.DataCenters)+len(target.DataCenters))
			for dc, rf := range current.DataCenters {
				if rf > 0 {
					stepDCs[dc] = rf
				}
			}
			for _, dc := range target.dataCenterNames() {
				targetRF := target.DataCenters[dc]
				currentRF := stepDCs[dc] // missing DC = 0
				if currentRF < targetRF {
					stepDCs[dc] = currentRF + 1
					return replicationUpdatePlan{Next: &dbaasReplication{
						Class:       replicationClassNetwork,
						DataCenters: stepDCs,
					}}, nil
				}
			}
			return replicationUpdatePlan{Done: true}, nil
		}
	default:
		return replicationUpdatePlan{}, fmt.Errorf("unsupported current replication class %q", current.Class)
	}
	return replicationUpdatePlan{}, fmt.Errorf("unsupported replication transition %s -> %s", current.Class, target.Class)
}

func validateSavedReplicationStep(step, current, target *dbaasReplication) error {
	if step == nil {
		return fmt.Errorf("saved progress step is empty")
	}
	if current == nil {
		return fmt.Errorf("current replication is nil")
	}
	if target == nil {
		return fmt.Errorf("target replication is nil")
	}
	switch step.Class {
	case replicationClassSimple:
		if step.SimpleRF < 1 {
			return fmt.Errorf("saved progress step has invalid SimpleStrategy RF %d", step.SimpleRF)
		}
		if current.Class != replicationClassSimple {
			return fmt.Errorf("saved progress step SimpleStrategy cannot be applied to %s", current.Class)
		}
		if step.SimpleRF < current.SimpleRF {
			return fmt.Errorf("saved progress step RF %d lowers current SimpleStrategy RF %d", step.SimpleRF, current.SimpleRF)
		}
		return nil
	case replicationClassNetwork:
		if len(step.DataCenters) == 0 {
			return fmt.Errorf("saved progress step has no data centers")
		}
		for dc, rf := range step.DataCenters {
			if !dbaasDCNameRegexp.MatchString(dc) {
				return fmt.Errorf("saved progress step has invalid data center name %q", dc)
			}
			if rf < 1 {
				return fmt.Errorf("saved progress step has invalid RF %d for data center %q", rf, dc)
			}
			if current.Class == replicationClassNetwork {
				if _, inCurrent := current.DataCenters[dc]; !inCurrent {
					if target.Class != replicationClassNetwork || target.DataCenters[dc] == 0 {
						return fmt.Errorf("saved progress step has unknown data center %q", dc)
					}
				}
			} else if target.Class != replicationClassNetwork || target.DataCenters[dc] == 0 {
				return fmt.Errorf("saved progress step has unknown data center %q", dc)
			}
		}
		switch current.Class {
		case replicationClassSimple:
			for dc, rf := range step.DataCenters {
				if rf < current.SimpleRF {
					return fmt.Errorf("saved progress step RF %d for data center %q lowers SimpleStrategy RF %d", rf, dc, current.SimpleRF)
				}
			}
		case replicationClassNetwork:
			for dc, currentRF := range current.DataCenters {
				stepRF, ok := step.DataCenters[dc]
				if !ok {
					return fmt.Errorf("saved progress step is missing current data center %q", dc)
				}
				if stepRF < currentRF {
					return fmt.Errorf("saved progress step RF %d for data center %q lowers current RF %d", stepRF, dc, currentRF)
				}
			}
		default:
			return fmt.Errorf("unsupported current replication class %q", current.Class)
		}
		return nil
	default:
		return fmt.Errorf("saved progress step has unsupported replication class %q", step.Class)
	}
}

func sortedIntKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isExcludedDbaasKeyspace(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "system") {
		return true
	}
	switch lower {
	case dbaasOpsKeyspace, "reaper_db", "ssh", "backup_markers", "solr_admin", "opscenter":
		return true
	default:
		return false
	}
}

func isDbaasKeyspaceEligible(current, target *dbaasReplication, hasMetadataShape, hasProgressRow bool) bool {
	if hasProgressRow {
		return true
	}
	if current == nil || !hasMetadataShape {
		return false
	}
	switch current.Class {
	case replicationClassSimple, replicationClassNetwork:
		plan, err := planNextReplicationStep(current, target)
		return err == nil && !plan.Done
	default:
		return false
	}
}

func diskExpansionRatio(current, target *dbaasReplication) float64 {
	if current == nil || target == nil {
		return 1
	}
	maxRatio := 1.0
	updateMax := func(ratio float64) {
		if ratio > maxRatio {
			maxRatio = ratio
		}
	}
	switch current.Class {
	case replicationClassSimple:
		base := current.SimpleRF
		if base < 1 {
			base = 1
		}
		switch target.Class {
		case replicationClassSimple:
			updateMax(float64(target.SimpleRF) / float64(base))
		case replicationClassNetwork:
			for _, targetRF := range target.DataCenters {
				updateMax(float64(targetRF) / float64(base))
			}
		}
	case replicationClassNetwork:
		switch target.Class {
		case replicationClassSimple:
			for _, currentRF := range current.DataCenters {
				base := currentRF
				if base < 1 {
					base = 1
				}
				if currentRF < target.SimpleRF {
					updateMax(float64(target.SimpleRF) / float64(base))
				}
			}
		case replicationClassNetwork:
			for dc, targetRF := range target.DataCenters {
				base := current.DataCenters[dc]
				if base < 1 {
					base = 1
				}
				updateMax(float64(targetRF) / float64(base))
			}
		}
	}
	return maxRatio
}

type clusterDataCenter struct {
	Name           string
	Deploy         bool
	ActiveReplicas int
}

type dbaasKeyspaceOps interface {
	ClusterDataCenters() ([]clusterDataCenter, error)
	ValidateTargetDataCenters(target *dbaasReplication) error
	AllDataCentersJoined() (bool, error)
	ListKeyspaces() (map[string]*dbaasReplication, error)
	DbaasMetadataKeyspaces() (map[string]bool, error)
	LoadProgressIfExists() (map[string]string, bool, error)
	EnsureProgressTable(target *dbaasReplication) error
	SaveProgress(keyspace, step string) error
	DeleteProgress(keyspace string) error
	GetKeyspaceReplication(keyspace string) (*dbaasReplication, error)
	AlterKeyspace(keyspace string, repl *dbaasReplication) error
	WaitSchemaAgreement() error
	UpdateMetadataReplication(keyspace string, repl *dbaasReplication) error
	CheckClusterPreconditions(keyspace string, diskRatio float64) error
	RepairLocalKeyspace(keyspace string) error
}

func validateTargetDataCenterNames(target *dbaasReplication, dataCenters []clusterDataCenter) error {
	if target == nil || target.Class != replicationClassNetwork {
		return nil
	}
	known := make(map[string]bool, len(dataCenters))
	for _, dc := range dataCenters {
		known[dc.Name] = true
	}
	for dc := range target.DataCenters {
		if !known[dc] {
			return fmt.Errorf("target topology strategy references unknown data center %q", dc)
		}
	}
	return nil
}

func migrateDbaasKeyspaces(spec *v1.CassandraSupplService, ops dbaasKeyspaceOps, resumeOnly bool, log *zap.Logger) error {
	if log == nil {
		log = zap.NewNop()
	}
	if spec == nil {
		return fmt.Errorf("CassandraSupplService spec is nil")
	}
	rawTarget := strings.TrimSpace(spec.Spec.Dbaas.TopologyStrategy)
	if rawTarget == "" {
		log.Info("DBaaS topology strategy is empty, skipping keyspace replication update")
		return nil
	}
	target, err := parseTargetReplication(rawTarget)
	if err != nil {
		return fmt.Errorf("invalid spec.dbaas.topologyStrategy: %w", err)
	}
	if err := ops.ValidateTargetDataCenters(target); err != nil {
		return err
	}
	progress, progressTableExists, err := ops.LoadProgressIfExists()
	if err != nil {
		return fmt.Errorf("load replication progress: %w", err)
	}
	if resumeOnly && (!progressTableExists || len(progress) == 0) {
		return nil
	}
	keyspaces, err := ops.ListKeyspaces()
	if err != nil {
		return fmt.Errorf("discover keyspaces: %w", err)
	}
	metadataShape, err := ops.DbaasMetadataKeyspaces()
	if err != nil {
		return fmt.Errorf("discover DBaaS metadata tables: %w", err)
	}
	candidates := map[string]bool{}
	for name, current := range keyspaces {
		if isExcludedDbaasKeyspace(name) {
			continue
		}
		_, hasProgress := progress[name]
		if isDbaasKeyspaceEligible(current, target, metadataShape[name], hasProgress) {
			candidates[name] = true
		}
	}
	for name := range progress {
		if !isExcludedDbaasKeyspace(name) {
			candidates[name] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if !progressTableExists {
		if err := ops.EnsureProgressTable(target); err != nil {
			return fmt.Errorf("ensure %s: %w", replicationProgressTableName, err)
		}
	}
	names := make([]string, 0, len(candidates))
	for name := range candidates {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := migrateDbaasKeyspace(ops, name, target, progress[name], log); err != nil {
			return fmt.Errorf("keyspace %s replication update failed: %w", name, err)
		}
	}
	return nil
}

func migrateDbaasKeyspace(ops dbaasKeyspaceOps, keyspace string, target *dbaasReplication, savedStep string, log *zap.Logger) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	for {
		current, err := ops.GetKeyspaceReplication(keyspace)
		if err != nil {
			return fmt.Errorf("read current replication: %w", err)
		}
		if strings.TrimSpace(savedStep) != "" {
			step, err := parseReplicationCQL(savedStep)
			if err != nil {
				return fmt.Errorf("parse saved progress step %q: %w", savedStep, err)
			}
			if err := validateSavedReplicationStep(step, current, target); err != nil {
				return err
			}
			if err := ops.CheckClusterPreconditions(keyspace, diskExpansionRatio(current, target)); err != nil {
				return fmt.Errorf("precheck before resuming saved step: %w", err)
			}
			log.Info("Resuming saved DBaaS keyspace replication step",
				zap.String("keyspace", keyspace),
				zap.String("step", step.format()))
			if err := applyReplicationStepAndRepair(ops, keyspace, step); err != nil {
				return err
			}
			savedStep = ""
			continue
		}

		plan, err := planNextReplicationStep(current, target)
		if err != nil {
			return err
		}
		if plan.Done {
			if err := ops.UpdateMetadataReplication(keyspace, current); err != nil {
				return fmt.Errorf("update keyspace metadata replication: %w", err)
			}
			if err := ops.DeleteProgress(keyspace); err != nil {
				return fmt.Errorf("delete progress row: %w", err)
			}
			log.Info("DBaaS keyspace replication reached target",
				zap.String("keyspace", keyspace),
				zap.String("replication", current.format()))
			return nil
		}
		if err := ops.CheckClusterPreconditions(keyspace, diskExpansionRatio(current, target)); err != nil {
			return fmt.Errorf("precheck before replication step: %w", err)
		}
		step := plan.Next
		if err := ops.SaveProgress(keyspace, step.format()); err != nil {
			return fmt.Errorf("save progress step: %w", err)
		}
		log.Info("Applying DBaaS keyspace replication step",
			zap.String("keyspace", keyspace),
			zap.String("step", step.format()))
		if err := applyReplicationStepAndRepair(ops, keyspace, step); err != nil {
			return err
		}
	}
}

func applyReplicationStepAndRepair(ops dbaasKeyspaceOps, keyspace string, step *dbaasReplication) error {
	if err := ops.AlterKeyspace(keyspace, step); err != nil {
		return fmt.Errorf("ALTER KEYSPACE: %w", err)
	}
	if err := ops.WaitSchemaAgreement(); err != nil {
		return fmt.Errorf("wait for schema agreement: %w", err)
	}
	if err := ops.RepairLocalKeyspace(keyspace); err != nil {
		return fmt.Errorf("repair keyspace: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Cassandra/Kubernetes implementation of dbaasKeyspaceOps
// ---------------------------------------------------------------------------

type cassandraDbaasKeyspaceOps struct {
	ctx         core.ExecutionContext
	spec        *v1.CassandraSupplService
	log         *zap.Logger
	helper      core.KubernetesHelper
	session     cql.Session
	dataCenters []clusterDataCenter
}

func newCassandraDbaasKeyspaceOps(ctx core.ExecutionContext) (*cassandraDbaasKeyspaceOps, error) {
	spec, ok := ctx.Get(constants.ContextSpec).(*v1.CassandraSupplService)
	if !ok || spec == nil {
		return nil, fmt.Errorf("CassandraSupplService spec is not initialized")
	}
	clientObj, ok := ctx.Get(constants.ContextClient).(client.Client)
	if !ok || clientObj == nil {
		return nil, fmt.Errorf("kubernetes client is not initialized")
	}
	request, ok := ctx.Get(constants.ContextRequest).(reconcile.Request)
	if !ok {
		return nil, fmt.Errorf("reconcile request is not initialized")
	}
	log, _ := ctx.Get(constants.ContextLogger).(*zap.Logger)
	if log == nil {
		log = zap.NewNop()
	}
	helper, ok := ctx.Get(utils.KubernetesHelperImpl).(core.KubernetesHelper)
	if !ok || helper == nil {
		return nil, fmt.Errorf("kubernetes helper is not initialized")
	}

	dataCenters, err := readCassandraDeploymentDataCenters(clientObj, request.Namespace)
	if err != nil {
		return nil, err
	}
	ops := &cassandraDbaasKeyspaceOps{
		ctx:         ctx,
		spec:        spec,
		log:         log,
		helper:      helper,
		dataCenters: dataCenters,
	}
	if len(dataCenters) == 0 {
		return ops, nil
	}

	clusterBuilder, ok := ctx.Get(utils.ContextClusterBuilder).(cql.ClusterBuilder)
	if !ok || clusterBuilder == nil {
		clusterBuilder = &cql.ClusterBuilderImpl{}
	}
	secret, err := core.ReadSecret(clientObj, spec.Spec.Cassandra.SecretName, request.Namespace)
	if err != nil {
		return nil, fmt.Errorf("read Cassandra secret %q: %w", spec.Spec.Cassandra.SecretName, err)
	}
	password := string(secret.Data[utils.Password])
	cluster := clusterBuilder.
		WithHost(core.OptionalString(spec.Spec.Cassandra.Host, fmt.Sprintf("%s.%s", utils.Cassandra, request.Namespace))).
		WithUser(string(secret.Data[utils.Username])).
		WithPassword(func() string { return password }).
		WithRootCertPath(utils.RootCertPath + spec.Spec.TLS.RootCAFileName).
		WithTLSEnabled(spec.Spec.TLS.Enabled).
		WithKeyspace("system").
		WithConsistency(gocql.Quorum).
		Build()
	session, err := cql.GetSession(cluster, gocql.Quorum)
	if err != nil {
		return nil, fmt.Errorf("connect to Cassandra: %w", err)
	}
	ops.session = session
	return ops, nil
}

func readCassandraDeploymentDataCenters(k8sClient client.Client, namespace string) ([]clusterDataCenter, error) {
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "netcracker.com",
		Version: "v1alpha1",
		Kind:    "CassandraDeployment",
	})
	err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: cassandraDeploymentName}, cr)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read CassandraDeployment %s/%s: %w", namespace, cassandraDeploymentName, err)
	}
	if install, found, err := unstructured.NestedBool(cr.Object, "spec", "cassandra", "install"); err != nil {
		return nil, fmt.Errorf("parse CassandraDeployment spec.cassandra.install: %w", err)
	} else if found && !install {
		return nil, nil
	}
	rawDCs, found, err := unstructured.NestedSlice(cr.Object, "spec", "cassandra", "deploymentSchema", "dataCenters")
	if err != nil {
		return nil, fmt.Errorf("parse CassandraDeployment dataCenters: %w", err)
	}
	if !found || len(rawDCs) == 0 {
		return nil, nil
	}
	result := make([]clusterDataCenter, 0, len(rawDCs))
	seen := map[string]bool{}
	for _, rawDC := range rawDCs {
		dcMap, ok := rawDC.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("invalid data center entry in CassandraDeployment")
		}
		name, _, err := unstructured.NestedString(dcMap, "name")
		if err != nil {
			return nil, fmt.Errorf("parse data center name: %w", err)
		}
		if name == "" {
			return nil, fmt.Errorf("CassandraDeployment has a data center with empty name")
		}
		if !dbaasDCNameRegexp.MatchString(name) {
			return nil, fmt.Errorf("invalid data center name %q in CassandraDeployment", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate data center name %q in CassandraDeployment", name)
		}
		seen[name] = true
		deploy, _, err := unstructured.NestedBool(dcMap, "deploy")
		if err != nil {
			return nil, fmt.Errorf("parse deploy flag for data center %q: %w", name, err)
		}
		replicas := anyToInt(dcMap["replicas"])
		active := replicas
		if removeRaw, ok := dcMap["removeNodes"].([]interface{}); ok {
			for replica := 0; replica < replicas; replica++ {
				removed := false
				for _, item := range removeRaw {
					removeMap, ok := item.(map[string]interface{})
					if !ok {
						continue
					}
					if _, exists := removeMap[fmt.Sprint(replica)]; exists {
						removed = true
						break
					}
				}
				if removed {
					active--
				}
			}
		}
		if active < 0 {
			active = 0
		}
		result = append(result, clusterDataCenter{Name: name, Deploy: deploy, ActiveReplicas: active})
	}
	return result, nil
}

func anyToInt(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	case float64:
		return int(n)
	case float32:
		return int(n)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return parsed
		}
	}
	return 0
}

func (o *cassandraDbaasKeyspaceOps) ClusterDataCenters() ([]clusterDataCenter, error) {
	result := make([]clusterDataCenter, len(o.dataCenters))
	copy(result, o.dataCenters)
	return result, nil
}

func (o *cassandraDbaasKeyspaceOps) ValidateTargetDataCenters(target *dbaasReplication) error {
	return validateTargetDataCenterNames(target, o.dataCenters)
}

func (o *cassandraDbaasKeyspaceOps) AllDataCentersJoined() (bool, error) {
	if o.session == nil {
		return false, fmt.Errorf("Cassandra session is not initialized")
	}
	iter := o.session.Query("SELECT count(*) FROM system.peers").Iter()
	peers := -1
	scanned := iter.Scan(&peers)
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("count Cassandra peers: %w", err)
	}
	if !scanned {
		return false, nil
	}
	expected := 0
	for _, dc := range o.dataCenters {
		expected += dc.ActiveReplicas
	}
	if expected == 0 {
		return false, nil
	}
	return peers+1 == expected, nil
}

func (o *cassandraDbaasKeyspaceOps) ListKeyspaces() (map[string]*dbaasReplication, error) {
	iter := o.session.Query("SELECT keyspace_name, replication FROM system_schema.keyspaces ALLOW FILTERING").Iter()
	result := map[string]*dbaasReplication{}
	var name string
	var raw map[string]string
	for iter.Scan(&name, &raw) {
		repl, err := parseReplicationMap(raw)
		if err != nil {
			o.log.Warn("Skipping keyspace with unparsable replication",
				zap.String("keyspace", name), zap.Error(err))
			continue
		}
		result[name] = repl
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("list Cassandra keyspaces: %w", err)
	}
	return result, nil
}

type dbaasMetadataColumn struct {
	kind string
	typ  string
}

func (o *cassandraDbaasKeyspaceOps) DbaasMetadataKeyspaces() (map[string]bool, error) {
	iter := o.session.Query(
		"SELECT keyspace_name, column_name, kind, type FROM system_schema.columns " +
			"WHERE table_name = 'metadata' ALLOW FILTERING").Iter()
	columnsByKeyspace := map[string]map[string]dbaasMetadataColumn{}
	var keyspace, column, kind, typ string
	for iter.Scan(&keyspace, &column, &kind, &typ) {
		cols, ok := columnsByKeyspace[keyspace]
		if !ok {
			cols = map[string]dbaasMetadataColumn{}
			columnsByKeyspace[keyspace] = cols
		}
		cols[column] = dbaasMetadataColumn{kind: kind, typ: typ}
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("discover DBaaS metadata tables: %w", err)
	}
	result := map[string]bool{}
	for keyspace, cols := range columnsByKeyspace {
		idCol, hasID := cols["id"]
		valueCol, hasValue := cols["value"]
		if len(cols) == 2 && hasID && hasValue &&
			idCol.kind == "partition_key" && idCol.typ == "text" && valueCol.typ == "text" {
			result[keyspace] = true
		}
	}
	return result, nil
}

func (o *cassandraDbaasKeyspaceOps) progressTableExists() (bool, error) {
	iter := o.session.Query(
		"SELECT table_name FROM system_schema.tables " +
			"WHERE keyspace_name = 'dbaas_ops' AND table_name = 'replication_progress' ALLOW FILTERING").Iter()
	var tableName string
	found := iter.Scan(&tableName)
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("check %s existence: %w", replicationProgressTableName, err)
	}
	return found && tableName == replicationProgressTable, nil
}

func (o *cassandraDbaasKeyspaceOps) LoadProgressIfExists() (map[string]string, bool, error) {
	exists, err := o.progressTableExists()
	if err != nil {
		return nil, false, err
	}
	result := map[string]string{}
	if !exists {
		return result, false, nil
	}
	iter := o.session.Query(
		fmt.Sprintf("SELECT keyspace_name, step_replication FROM %s", replicationProgressTableName)).Iter()
	var keyspace, step string
	for iter.Scan(&keyspace, &step) {
		result[keyspace] = step
	}
	if err := iter.Close(); err != nil {
		return nil, false, fmt.Errorf("load %s: %w", replicationProgressTableName, err)
	}
	return result, true, nil
}

func (o *cassandraDbaasKeyspaceOps) EnsureProgressTable(target *dbaasReplication) error {
	if target == nil {
		return fmt.Errorf("target replication is nil")
	}
	createKeyspace := fmt.Sprintf(
		"CREATE KEYSPACE IF NOT EXISTS %s WITH replication = %s", dbaasOpsKeyspace, target.format())
	if err := o.session.Query(createKeyspace).Exec(false); err != nil {
		return fmt.Errorf("create keyspace %s: %w", dbaasOpsKeyspace, err)
	}
	createTable := fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (keyspace_name text PRIMARY KEY, step_replication text)",
		replicationProgressTableName)
	if err := o.session.Query(createTable).Exec(false); err != nil {
		return fmt.Errorf("create table %s: %w", replicationProgressTableName, err)
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) SaveProgress(keyspace, step string) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	err := o.session.Query(
		fmt.Sprintf("INSERT INTO %s (keyspace_name, step_replication) VALUES (?, ?)", replicationProgressTableName),
		keyspace, step).Exec(false)
	if err != nil {
		return fmt.Errorf("save progress for %s: %w", keyspace, err)
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) DeleteProgress(keyspace string) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	err := o.session.Query(
		fmt.Sprintf("DELETE FROM %s WHERE keyspace_name = ?", replicationProgressTableName),
		keyspace).Exec(false)
	if err != nil {
		return fmt.Errorf("delete progress for %s: %w", keyspace, err)
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) GetKeyspaceReplication(keyspace string) (*dbaasReplication, error) {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return nil, err
	}
	iter := o.session.Query(
		"SELECT replication FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).Iter()
	var raw map[string]string
	found := iter.Scan(&raw)
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("read replication for %s: %w", keyspace, err)
	}
	if !found {
		return nil, fmt.Errorf("keyspace %q not found", keyspace)
	}
	repl, err := parseReplicationMap(raw)
	if err != nil {
		return nil, fmt.Errorf("parse replication for %s: %w", keyspace, err)
	}
	return repl, nil
}

func (o *cassandraDbaasKeyspaceOps) AlterKeyspace(keyspace string, repl *dbaasReplication) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	if repl == nil || (repl.Class != replicationClassNetwork && repl.Class != replicationClassSimple) {
		return fmt.Errorf("ALTER KEYSPACE target must use SimpleStrategy or NetworkTopologyStrategy")
	}
	stmt := fmt.Sprintf("ALTER KEYSPACE %s WITH replication = %s", keyspace, repl.format())
	if err := o.session.Query(stmt).Exec(false); err != nil {
		return fmt.Errorf("ALTER KEYSPACE %s failed: %w", keyspace, err)
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) schemaVersions() (map[string]bool, error) {
	versions := map[string]bool{}
	iter := o.session.Query("SELECT schema_version FROM system.local").Iter()
	var version string
	for iter.Scan(&version) {
		if version != "" {
			versions[version] = true
		}
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("read local schema version: %w", err)
	}
	iter = o.session.Query("SELECT schema_version FROM system.peers").Iter()
	for iter.Scan(&version) {
		if version != "" {
			versions[version] = true
		}
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("read peer schema versions: %w", err)
	}
	return versions, nil
}

func (o *cassandraDbaasKeyspaceOps) WaitSchemaAgreement() error {
	timeout := time.Duration(o.spec.Spec.WaitTimeout) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		versions, err := o.schemaVersions()
		if err != nil {
			return err
		}
		if len(versions) == 1 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("schema agreement not reached, found %d schema versions", len(versions))
		}
		time.Sleep(time.Second)
	}
}

func (o *cassandraDbaasKeyspaceOps) UpdateMetadataReplication(keyspace string, repl *dbaasReplication) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	if repl == nil || (repl.Class != replicationClassNetwork && repl.Class != replicationClassSimple) {
		return fmt.Errorf("metadata replication must use SimpleStrategy or NetworkTopologyStrategy")
	}
	query := fmt.Sprintf("INSERT INTO %s.metadata (id, value) VALUES (?, ?)", keyspace)
	if err := o.session.Query(query, "replication", repl.format()).Exec(false); err != nil {
		return fmt.Errorf("update %s.metadata replication: %w", keyspace, err)
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) sortedPods() ([]*v1core.Pod, error) {
	request := o.ctx.Get(constants.ContextRequest).(reconcile.Request)
	list, err := o.helper.ListPods(request.Namespace, map[string]string{
		utils.Service: utils.CassandraCluster,
	})
	if err != nil {
		return nil, err
	}
	if list == nil || len(list.Items) == 0 {
		return nil, fmt.Errorf("no Cassandra pods found")
	}
	pods := make([]*v1core.Pod, 0, len(list.Items))
	for i := range list.Items {
		pods = append(pods, &list.Items[i])
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	return pods, nil
}

func (o *cassandraDbaasKeyspaceOps) execOnPod(pod *v1core.Pod, cmd string) (string, error) {
	kubeConfig, _ := o.ctx.Get(constants.ContextKubeClient).(*rest.Config)
	containerName := ""
	if len(pod.Spec.Containers) > 0 {
		containerName = pod.Spec.Containers[0].Name
	}
	return o.helper.ExecRemote(o.log, kubeConfig, pod.Name, pod.Namespace, containerName, "bash", []string{cmd})
}

func (o *cassandraDbaasKeyspaceOps) CheckClusterPreconditions(keyspace string, diskRatio float64) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	pods, err := o.sortedPods()
	if err != nil {
		return err
	}

	for _, pod := range pods {
		out, err := o.execOnPod(pod,
			"ps -eo args 2>/dev/null | grep -E 'nodetool.*repair' | grep -v grep || true")
		if err != nil {
			return fmt.Errorf("check running repair on pod %s: %w", pod.Name, err)
		}
		if strings.TrimSpace(out) != "" {
			return fmt.Errorf("a repair is already running on pod %s", pod.Name)
		}
	}

	statusOut, err := o.execOnPod(pods[0], "nodetool status 2>&1")
	if err != nil {
		return fmt.Errorf("nodetool status failed on pod %s: %w; output: %s",
			pods[0].Name, err, strings.TrimSpace(statusOut))
	}
	if err := parseNodetoolStatusAllUN(statusOut); err != nil {
		return err
	}

	versions, err := o.schemaVersions()
	if err != nil {
		return err
	}
	if len(versions) != 1 {
		return fmt.Errorf("cluster has %d schema versions, expected exactly one", len(versions))
	}

	if diskRatio < 1 {
		diskRatio = 1
	}
	for _, pod := range pods {
		cmd := fmt.Sprintf(
			"dataKb=$(du -sk %s/%s 2>/dev/null | awk '{print $1}'); [ -n \"$dataKb\" ] || dataKb=0; "+
				"freeKb=$(df -Pk %s 2>/dev/null | awk 'NR==2 {print $4}'); echo \"$dataKb $freeKb\"",
			cassandraDataDirectory, keyspace, cassandraDataDirectory)
		out, err := o.execOnPod(pod, cmd)
		if err != nil {
			return fmt.Errorf("disk headroom check on pod %s: %w", pod.Name, err)
		}
		if err := checkDiskHeadroomOutput(pod.Name, keyspace, out, diskRatio); err != nil {
			return err
		}
	}
	return nil
}

func (o *cassandraDbaasKeyspaceOps) RepairLocalKeyspace(keyspace string) error {
	if err := validateKeyspaceIdentifier(keyspace); err != nil {
		return err
	}
	pods, err := o.sortedPods()
	if err != nil {
		return err
	}
	for _, pod := range pods {
		cmd := fmt.Sprintf("nodetool repair -full %s", keyspace)
		out, err := o.execOnPod(pod, cmd)
		if err != nil {
			return fmt.Errorf("nodetool repair failed on pod %s: %w; output: %s",
				pod.Name, err, strings.TrimSpace(out))
		}
		o.log.Info("Repaired DBaaS keyspace on Cassandra pod",
			zap.String("keyspace", keyspace), zap.String("pod", pod.Name))
	}
	return nil
}

func parseNodetoolStatusAllUN(output string) error {
	nodeCount := 0
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		status := fields[0]
		if len(status) != 2 || (status[0] != 'U' && status[0] != 'D') {
			continue
		}
		if status != "UN" {
			return fmt.Errorf("Cassandra node %s is %s, all nodes must be UN", fields[1], status)
		}
		nodeCount++
	}
	if nodeCount == 0 {
		return fmt.Errorf("nodetool status did not report any Cassandra nodes")
	}
	return nil
}

func checkDiskHeadroomOutput(podName, keyspace, output string, diskRatio float64) error {
	fields := strings.Fields(output)
	if len(fields) < 2 {
		return fmt.Errorf("disk headroom check on pod %s returned unexpected output %q", podName, strings.TrimSpace(output))
	}
	dataKb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return fmt.Errorf("disk headroom check on pod %s could not parse data size %q: %w", podName, fields[0], err)
	}
	freeKb, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return fmt.Errorf("disk headroom check on pod %s could not parse free space %q: %w", podName, fields[1], err)
	}
	if dataKb <= 0 {
		return nil
	}
	requiredKb := float64(dataKb) * diskRatio * (1 + float64(diskHeadroomPercent)/100.0)
	if float64(freeKb) < requiredKb {
		return fmt.Errorf("insufficient disk on pod %s for keyspace %s: free %d KiB, required about %.0f KiB",
			podName, keyspace, freeKb, requiredKb)
	}
	return nil
}
