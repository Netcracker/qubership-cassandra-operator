package pkg

import (
	"testing"

	v1 "github.com/Netcracker/qubership-cassandra-supplementary/api/v1alpha1"
	"github.com/Netcracker/qubership-cassandra-supplementary/pkg/utils"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/constants"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/core"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPreDeployBuilderSetsKubernetesHelper(t *testing.T) {
	spec := &v1.CassandraSupplService{
		Spec: v1.CassandraServiceSpec{
			Cassandra: v1.Cassandra{
				Install: true,
				DeploymentSchema: &v1.DeploymentSchema{DataCenters: []*v1.DataCenter{
					{Name: "dc1", Replicas: 3, Deploy: true},
				}},
			},
			Dbaas: v1.Dbaas{
				Install:          true,
				TopologyStrategy: "{'class': 'SimpleStrategy', 'replication_factor': '3'}",
			},
		},
	}
	ctx := core.GetExecutionContext(map[string]interface{}{
		constants.ContextSpec:           spec,
		constants.ContextClient:         fake.NewClientBuilder().Build(),
		constants.ContextSpecHasChanges: false,
	})

	_ = (&PreDeployBuilder{}).Build(ctx)

	if _, ok := ctx.Get(utils.KubernetesHelperImpl).(core.KubernetesHelper); !ok {
		t.Fatal("PreDeployBuilder must set KubernetesHelperImpl before adding the resume step")
	}
}
