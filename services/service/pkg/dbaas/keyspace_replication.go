package dbaas

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	v1 "github.com/Netcracker/qubership-cassandra-supplementary/api/v1alpha1"
	"github.com/Netcracker/qubership-cassandra-supplementary/pkg/utils"
	cql "github.com/Netcracker/qubership-cql-driver"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/constants"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/core"
	"github.com/gocql/gocql"
	"go.uber.org/zap"
	v1core "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	dbaasOpsKeyspace             = "dbaas_ops"
	replicationProgressTable     = "replication_progress"
	replicationProgressTableName = dbaasOpsKeyspace + "." + replicationProgressTable
	simpleStrategy               = "SimpleStrategy"
	networkStrategy              = "NetworkTopologyStrategy"
	replicationFactorKey         = "replication_factor"
	diskHeadroomPercent          = 20
	cassandraDataDirectory       = "/var/lib/cassandra/data"
)

var keyspaceNameRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type repl struct {
	class string
	rf    map[string]int
}

func parseRepl(value string) (repl, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return repl{}, fmt.Errorf("replication is empty")
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(s, "'", "\"")), &raw); err != nil {
		return repl{}, fmt.Errorf("parse replication: %w", err)
	}
	result := repl{rf: map[string]int{}}
	for key, val := range raw {
		if key == "class" {
			class, ok := val.(string)
			if !ok || strings.TrimSpace(class) == "" {
				return repl{}, fmt.Errorf("replication class must be a non-empty string")
			}
			if idx := strings.LastIndex(class, "."); idx >= 0 {
				class = class[idx+1:]
			}
			result.class = class
			continue
		}
		var n int
		switch v := val.(type) {
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return repl{}, fmt.Errorf("invalid replication factor for %q", key)
			}
			n = parsed
		case float64:
			if v < 1 || v != float64(int(v)) {
				return repl{}, fmt.Errorf("invalid replication factor for %q", key)
			}
			n = int(v)
		default:
			return repl{}, fmt.Errorf("invalid replication factor for %q", key)
		}
		if n < 1 {
			return repl{}, fmt.Errorf("replication factor for %q must be >= 1", key)
		}
		result.rf[key] = n
	}
	if result.class == "" {
		return repl{}, fmt.Errorf("replication class is required")
	}
	if len(result.rf) == 0 {
		return repl{}, fmt.Errorf("replication factor is required")
	}
	return result, nil
}

func parseReplMap(raw map[string]string) (repl, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return repl{}, err
	}
	return parseRepl(string(data))
}

func parseTarget(value string) (repl, error) {
	result, err := parseRepl(value)
	if err != nil {
		return repl{}, err
	}
	switch result.class {
	case simpleStrategy:
		if len(result.rf) != 1 || result.rf[replicationFactorKey] < 1 {
			return repl{}, fmt.Errorf("SimpleStrategy requires replication_factor")
		}
	case networkStrategy:
	default:
		return repl{}, fmt.Errorf("unsupported replication class %q", result.class)
	}
	return result, nil
}

func (r repl) format() string {
	keys := sortedKeys(r.rf)
	parts := []string{fmt.Sprintf("'class': '%s'", r.class)}
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("'%s': '%d'", key, r.rf[key]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func copyRepl(r repl) repl {
	out := repl{class: r.class, rf: make(map[string]int, len(r.rf))}
	for key, value := range r.rf {
		out.rf[key] = value
	}
	return out
}

// nextStep returns the next replication change, raising one RF at a time and
// never lowering an existing value.
func nextStep(cur, target repl, homeDC string) (repl, bool, error) {
	if target.class != simpleStrategy && target.class != networkStrategy {
		return repl{}, false, fmt.Errorf("unsupported target replication class %q", target.class)
	}
	switch cur.class {
	case simpleStrategy:
		curRF, ok := cur.rf[replicationFactorKey]
		if !ok {
			return repl{}, false, fmt.Errorf("current SimpleStrategy has no replication_factor")
		}
		switch target.class {
		case simpleStrategy:
			targetRF := target.rf[replicationFactorKey]
			if curRF >= targetRF {
				return repl{}, false, nil
			}
			return repl{class: simpleStrategy, rf: map[string]int{replicationFactorKey: curRF + 1}}, true, nil
		case networkStrategy:
			targetRF := target.rf[homeDC]
			nextRF := curRF + 1
			if nextRF > targetRF {
				nextRF = targetRF
			}
			if nextRF < curRF {
				nextRF = curRF
			}
			return repl{class: networkStrategy, rf: map[string]int{homeDC: nextRF}}, true, nil
		}
	case networkStrategy:
		switch target.class {
		case simpleStrategy:
			targetRF := target.rf[replicationFactorKey]
			for _, dc := range sortedKeys(cur.rf) {
				if cur.rf[dc] < targetRF {
					next := copyRepl(cur)
					next.rf[dc]++
					return next, true, nil
				}
			}
			return repl{}, false, nil
		case networkStrategy:
			for _, dc := range sortedKeys(target.rf) {
				if cur.rf[dc] < target.rf[dc] {
					next := copyRepl(cur)
					next.rf[dc]++
					return next, true, nil
				}
			}
			return repl{}, false, nil
		}
	default:
		return repl{}, false, fmt.Errorf("unsupported current replication class %q", cur.class)
	}
	return repl{}, false, fmt.Errorf("unsupported replication transition %s -> %s", cur.class, target.class)
}

func isExcludedKeyspace(name string) bool {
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

func validKeyspaceName(name string) bool {
	return keyspaceNameRegexp.MatchString(name)
}

type keyspaceOps interface {
	AllDCsJoined() (bool, error)
	ListKeyspaces() (map[string]repl, error)
	MetadataKeyspaces() (map[string]bool, error)
	LoadProgress() (map[string]bool, bool, error)
	EnsureProgress(target repl) error
	AddProgress(keyspace string) error
	RemoveProgress(keyspace string) error
	GetReplication(keyspace string) (repl, error)
	Alter(keyspace string, next repl) error
	CheckHealth(keyspace string) error
	Repair(keyspace string) error
	UpdateMetadata(keyspace string, current repl) error
}

func migrateDbaasKeyspaces(spec *v1.CassandraSupplService, ops keyspaceOps, target repl, resumeOnly bool, log *zap.Logger) error {
	if log == nil {
		log = zap.NewNop()
	}
	if spec == nil || spec.Spec.Cassandra.DeploymentSchema == nil || len(spec.Spec.Cassandra.DeploymentSchema.DataCenters) == 0 {
		return fmt.Errorf("CassandraSupplService has no data centers")
	}
	dataCenters := spec.Spec.Cassandra.DeploymentSchema.DataCenters
	if dataCenters[0] == nil || !dataCenters[0].Deploy {
		return nil
	}
	homeDC := dataCenters[0].Name
	if homeDC == "" {
		return fmt.Errorf("first data center name is empty")
	}

	progress, tableExists, err := ops.LoadProgress()
	if err != nil {
		return fmt.Errorf("load replication progress: %w", err)
	}
	if resumeOnly && (!tableExists || len(progress) == 0) {
		log.Info("No unfinished DBaaS keyspace replication progress")
		return nil
	}
	joined, err := ops.AllDCsJoined()
	if err != nil {
		return err
	}
	if !joined {
		log.Info("Not all Cassandra data centers have joined, skipping keyspace replication update")
		return nil
	}

	keyspaces, err := ops.ListKeyspaces()
	if err != nil {
		return fmt.Errorf("list keyspaces: %w", err)
	}
	metadataShape, err := ops.MetadataKeyspaces()
	if err != nil {
		return fmt.Errorf("discover DBaaS metadata tables: %w", err)
	}
	candidates := map[string]bool{}
	for name, current := range keyspaces {
		if isExcludedKeyspace(name) || !validKeyspaceName(name) {
			continue
		}
		if progress[name] {
			candidates[name] = true
			continue
		}
		if !metadataShape[name] {
			continue
		}
		if _, changed, err := nextStep(current, target, homeDC); err == nil && changed {
			candidates[name] = true
		}
	}
	for name := range progress {
		if _, ok := keyspaces[name]; !ok {
			if err := ops.RemoveProgress(name); err != nil {
				return fmt.Errorf("remove stale progress for %s: %w", name, err)
			}
			delete(progress, name)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if !tableExists {
		if err := ops.EnsureProgress(target); err != nil {
			return fmt.Errorf("ensure %s: %w", replicationProgressTableName, err)
		}
	}
	names := make([]string, 0, len(candidates))
	for name := range candidates {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := migrateKeyspace(ops, name, target, homeDC, progress[name], log); err != nil {
			return fmt.Errorf("keyspace %s replication update failed: %w", name, err)
		}
	}
	return nil
}

func migrateKeyspace(ops keyspaceOps, keyspace string, target repl, homeDC string, hasProgress bool, log *zap.Logger) error {
	current, err := ops.GetReplication(keyspace)
	if err != nil {
		return fmt.Errorf("read replication: %w", err)
	}
	checked := false
	if hasProgress {
		if err := ops.CheckHealth(keyspace); err != nil {
			return fmt.Errorf("health check: %w", err)
		}
		if err := ops.Repair(keyspace); err != nil {
			return fmt.Errorf("repair current replication: %w", err)
		}
		checked = true
		log.Info("Resuming DBaaS keyspace replication update",
			zap.String("keyspace", keyspace),
			zap.String("replication", current.format()))
	}
	for {
		next, changed, err := nextStep(current, target, homeDC)
		if err != nil {
			return err
		}
		if !changed {
			if err := ops.UpdateMetadata(keyspace, current); err != nil {
				return fmt.Errorf("update metadata replication: %w", err)
			}
			if hasProgress {
				if err := ops.RemoveProgress(keyspace); err != nil {
					return fmt.Errorf("delete progress row: %w", err)
				}
			}
			log.Info("DBaaS keyspace replication reached target",
				zap.String("keyspace", keyspace),
				zap.String("replication", current.format()))
			return nil
		}
		if !checked {
			if err := ops.CheckHealth(keyspace); err != nil {
				return fmt.Errorf("health check: %w", err)
			}
		}
		if !hasProgress {
			if err := ops.AddProgress(keyspace); err != nil {
				return fmt.Errorf("save progress: %w", err)
			}
			hasProgress = true
		}
		checked = false
		if err := ops.Alter(keyspace, next); err != nil {
			return fmt.Errorf("alter keyspace: %w", err)
		}
		if err := ops.Repair(keyspace); err != nil {
			return fmt.Errorf("repair keyspace: %w", err)
		}
		current = next
	}
}

type UpdateDbaasKeyspacesReplication struct {
	core.DefaultExecutable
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
	if _, err := parseTarget(rawTarget); err != nil {
		return false, fmt.Errorf("invalid spec.dbaas.topologyStrategy: %w", err)
	}
	deploymentSchema := spec.Spec.Cassandra.DeploymentSchema
	if deploymentSchema == nil || len(deploymentSchema.DataCenters) == 0 ||
		deploymentSchema.DataCenters[0] == nil || !deploymentSchema.DataCenters[0].Deploy {
		return false, nil
	}
	return true, nil
}

func (r *UpdateDbaasKeyspacesReplication) Execute(ctx core.ExecutionContext) error {
	spec := ctx.Get(constants.ContextSpec).(*v1.CassandraSupplService)
	log, _ := ctx.Get(constants.ContextLogger).(*zap.Logger)
	if log == nil {
		log = zap.NewNop()
	}
	rawTarget := strings.TrimSpace(spec.Spec.Dbaas.TopologyStrategy)
	if rawTarget == "" {
		log.Info("DBaaS topology strategy is empty, skipping keyspace replication update")
		return nil
	}
	target, err := parseTarget(rawTarget)
	if err != nil {
		return fmt.Errorf("invalid spec.dbaas.topologyStrategy: %w", err)
	}
	ops, err := newCassandraOps(ctx)
	if err != nil {
		return err
	}
	return migrateDbaasKeyspaces(spec, ops, target, r.ResumeOnly, log)
}

type cassandraOps struct {
	ctx     core.ExecutionContext
	spec    *v1.CassandraSupplService
	log     *zap.Logger
	helper  core.KubernetesHelper
	session cql.Session
}

func newCassandraOps(ctx core.ExecutionContext) (*cassandraOps, error) {
	spec, ok := ctx.Get(constants.ContextSpec).(*v1.CassandraSupplService)
	if !ok || spec == nil {
		return nil, fmt.Errorf("CassandraSupplService spec is not initialized")
	}
	k8sClient, ok := ctx.Get(constants.ContextClient).(client.Client)
	if !ok || k8sClient == nil {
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
	clusterBuilder, ok := ctx.Get(utils.ContextClusterBuilder).(cql.ClusterBuilder)
	if !ok || clusterBuilder == nil {
		clusterBuilder = &cql.ClusterBuilderImpl{}
	}
	secret, err := core.ReadSecret(k8sClient, spec.Spec.Cassandra.SecretName, request.Namespace)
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
	return &cassandraOps{ctx: ctx, spec: spec, log: log, helper: helper, session: session}, nil
}

func (o *cassandraOps) AllDCsJoined() (bool, error) {
	required := map[string]bool{}
	if o.spec.Spec.Cassandra.DeploymentSchema == nil {
		return false, nil
	}
	for _, dc := range o.spec.Spec.Cassandra.DeploymentSchema.DataCenters {
		if dc != nil && dc.Name != "" {
			required[dc.Name] = true
		}
	}
	if len(required) == 0 {
		return false, nil
	}
	seen := map[string]bool{}
	scan := func(query string) error {
		iter := o.session.Query(query).Iter()
		var dataCenter string
		for iter.Scan(&dataCenter) {
			if dataCenter != "" {
				seen[dataCenter] = true
			}
		}
		return iter.Close()
	}
	if err := scan("SELECT data_center FROM system.local"); err != nil {
		return false, fmt.Errorf("read local data center: %w", err)
	}
	if err := scan("SELECT data_center FROM system.peers"); err != nil {
		return false, fmt.Errorf("read peer data centers: %w", err)
	}
	for dc := range required {
		if !seen[dc] {
			return false, nil
		}
	}
	return true, nil
}

func (o *cassandraOps) ListKeyspaces() (map[string]repl, error) {
	iter := o.session.Query("SELECT keyspace_name, replication FROM system_schema.keyspaces ALLOW FILTERING").Iter()
	result := map[string]repl{}
	var name string
	var raw map[string]string
	for iter.Scan(&name, &raw) {
		parsed, err := parseReplMap(raw)
		if err != nil {
			o.log.Warn("Skipping keyspace with unparsable replication", zap.String("keyspace", name), zap.Error(err))
			continue
		}
		result[name] = parsed
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return result, nil
}

func (o *cassandraOps) MetadataKeyspaces() (map[string]bool, error) {
	iter := o.session.Query(
		"SELECT keyspace_name, column_name, kind, type FROM system_schema.columns " +
			"WHERE table_name = 'metadata' ALLOW FILTERING").Iter()
	type column struct{ kind, typ string }
	columnsByKeyspace := map[string]map[string]column{}
	var keyspace, name, kind, typ string
	for iter.Scan(&keyspace, &name, &kind, &typ) {
		cols := columnsByKeyspace[keyspace]
		if cols == nil {
			cols = map[string]column{}
			columnsByKeyspace[keyspace] = cols
		}
		cols[name] = column{kind: kind, typ: typ}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	result := map[string]bool{}
	for keyspace, cols := range columnsByKeyspace {
		id, hasID := cols["id"]
		value, hasValue := cols["value"]
		if len(cols) == 2 && hasID && hasValue &&
			id.kind == "partition_key" && id.typ == "text" && value.typ == "text" {
			result[keyspace] = true
		}
	}
	return result, nil
}

func (o *cassandraOps) LoadProgress() (map[string]bool, bool, error) {
	iter := o.session.Query(
		"SELECT table_name FROM system_schema.tables " +
			"WHERE keyspace_name = 'dbaas_ops' AND table_name = 'replication_progress' ALLOW FILTERING").Iter()
	var tableName string
	exists := iter.Scan(&tableName)
	if err := iter.Close(); err != nil {
		return nil, false, err
	}
	result := map[string]bool{}
	if !exists || tableName != replicationProgressTable {
		return result, false, nil
	}
	iter = o.session.Query(fmt.Sprintf("SELECT keyspace_name FROM %s", replicationProgressTableName)).Iter()
	var keyspace string
	for iter.Scan(&keyspace) {
		result[keyspace] = true
	}
	if err := iter.Close(); err != nil {
		return nil, false, err
	}
	return result, true, nil
}

func (o *cassandraOps) EnsureProgress(target repl) error {
	createKeyspace := fmt.Sprintf(
		"CREATE KEYSPACE IF NOT EXISTS %s WITH replication = %s", dbaasOpsKeyspace, target.format())
	if err := o.session.Query(createKeyspace).Exec(false); err != nil {
		return err
	}
	createTable := fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (keyspace_name text PRIMARY KEY)", replicationProgressTableName)
	return o.session.Query(createTable).Exec(false)
}

func (o *cassandraOps) AddProgress(keyspace string) error {
	return o.session.Query(
		fmt.Sprintf("INSERT INTO %s (keyspace_name) VALUES (?)", replicationProgressTableName), keyspace).Exec(false)
}

func (o *cassandraOps) RemoveProgress(keyspace string) error {
	return o.session.Query(
		fmt.Sprintf("DELETE FROM %s WHERE keyspace_name = ?", replicationProgressTableName), keyspace).Exec(false)
}

func (o *cassandraOps) GetReplication(keyspace string) (repl, error) {
	iter := o.session.Query(
		"SELECT replication FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).Iter()
	var raw map[string]string
	found := iter.Scan(&raw)
	if err := iter.Close(); err != nil {
		return repl{}, err
	}
	if !found {
		return repl{}, fmt.Errorf("keyspace %q not found", keyspace)
	}
	return parseReplMap(raw)
}

func (o *cassandraOps) Alter(keyspace string, next repl) error {
	stmt := fmt.Sprintf("ALTER KEYSPACE %s WITH replication = %s", keyspace, next.format())
	return o.session.Query(stmt).Exec(false)
}

func (o *cassandraOps) UpdateMetadata(keyspace string, current repl) error {
	query := fmt.Sprintf("INSERT INTO %s.metadata (id, value) VALUES (?, ?)", keyspace)
	return o.session.Query(query, "replication", current.format()).Exec(false)
}

func (o *cassandraOps) sortedPods() ([]*v1core.Pod, error) {
	request := o.ctx.Get(constants.ContextRequest).(reconcile.Request)
	list, err := o.helper.ListPods(request.Namespace, map[string]string{utils.Service: utils.CassandraCluster})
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

func (o *cassandraOps) execOnPod(pod *v1core.Pod, cmd string) (string, error) {
	kubeConfig, _ := o.ctx.Get(constants.ContextKubeClient).(*rest.Config)
	containerName := ""
	if len(pod.Spec.Containers) > 0 {
		containerName = pod.Spec.Containers[0].Name
	}
	return o.helper.ExecRemote(o.log, kubeConfig, pod.Name, pod.Namespace, containerName, "bash", []string{cmd})
}

func (o *cassandraOps) CheckHealth(keyspace string) error {
	pods, err := o.sortedPods()
	if err != nil {
		return err
	}
	statusOut, err := o.execOnPod(pods[0], "nodetool status 2>&1")
	if err != nil {
		return fmt.Errorf("nodetool status on pod %s: %w; output: %s", pods[0].Name, err, strings.TrimSpace(statusOut))
	}
	if err := parseNodetoolStatusAllUN(statusOut); err != nil {
		return err
	}
	if err := o.checkSchemaAgreement(); err != nil {
		return err
	}
	for _, pod := range pods {
		cmd := fmt.Sprintf(
			"dataKb=$(du -sk %s/%s 2>/dev/null | awk '{print $1}'); [ -n \"$dataKb\" ] || dataKb=0; "+
				"freeKb=$(df -Pk %s 2>/dev/null | awk 'NR==2 {print $4}'); echo \"$dataKb $freeKb\"",
			cassandraDataDirectory, keyspace, cassandraDataDirectory)
		out, err := o.execOnPod(pod, cmd)
		if err != nil {
			return fmt.Errorf("disk check on pod %s: %w", pod.Name, err)
		}
		if err := checkDiskHeadroom(pod.Name, keyspace, out); err != nil {
			return err
		}
	}
	return nil
}

func (o *cassandraOps) checkSchemaAgreement() error {
	versions := map[string]bool{}
	scan := func(query string) error {
		iter := o.session.Query(query).Iter()
		var version string
		for iter.Scan(&version) {
			if version != "" {
				versions[version] = true
			}
		}
		return iter.Close()
	}
	if err := scan("SELECT schema_version FROM system.local"); err != nil {
		return err
	}
	if err := scan("SELECT schema_version FROM system.peers"); err != nil {
		return err
	}
	if len(versions) != 1 {
		return fmt.Errorf("cluster has %d schema versions, expected exactly one", len(versions))
	}
	return nil
}

func (o *cassandraOps) Repair(keyspace string) error {
	pods, err := o.sortedPods()
	if err != nil {
		return err
	}
	for _, pod := range pods {
		out, err := o.execOnPod(pod, fmt.Sprintf("nodetool repair -full %s", keyspace))
		if err != nil {
			return fmt.Errorf("nodetool repair on pod %s: %w; output: %s", pod.Name, err, strings.TrimSpace(out))
		}
		o.log.Info("Repaired DBaaS keyspace", zap.String("keyspace", keyspace), zap.String("pod", pod.Name))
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

func checkDiskHeadroom(podName, keyspace, output string) error {
	fields := strings.Fields(output)
	if len(fields) < 2 {
		return fmt.Errorf("disk check on pod %s returned unexpected output %q", podName, strings.TrimSpace(output))
	}
	dataKb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return fmt.Errorf("disk check on pod %s could not parse data size %q", podName, fields[0])
	}
	freeKb, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return fmt.Errorf("disk check on pod %s could not parse free space %q", podName, fields[1])
	}
	if dataKb <= 0 {
		return nil
	}
	requiredKb := float64(dataKb) * (1 + float64(diskHeadroomPercent)/100)
	if float64(freeKb) < requiredKb {
		return fmt.Errorf("insufficient disk on pod %s for keyspace %s: free %d KiB, required about %.0f KiB",
			podName, keyspace, freeKb, requiredKb)
	}
	return nil
}
