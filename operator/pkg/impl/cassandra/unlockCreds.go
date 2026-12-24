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
	"github.com/Netcracker/qubership-cassandra-operator/api/v1alpha1"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/constants"
	"github.com/Netcracker/qubership-nosqldb-operator-core/pkg/core"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// credentialsLockAnnotation is set to "true" by the credential-manager pre-upgrade hook
// and is released only by manager.ActualizeCreds.
const credentialsLockAnnotation = "locked-for-watcher"

// UnlockCassandraCredentials releases a stale credentials lock. UpdateCassandraCredentials is nested in
// the Cassandra step, which is skipped when the spec is unchanged, so the lock could stay forever.
// This step always runs, but acts only if the Secret is still locked.
type UnlockCassandraCredentials struct {
	core.DefaultExecutable
}

func (r *UnlockCassandraCredentials) Condition(ctx core.ExecutionContext) (bool, error) {
	spec := ctx.Get(constants.ContextSpec).(*v1alpha1.CassandraDeployment)
	request := ctx.Get(constants.ContextRequest).(reconcile.Request)
	k8sClient := ctx.Get(constants.ContextClient).(client.Client)

	secret, err := core.ReadSecret(k8sClient, spec.Spec.Cassandra.SecretName, request.Namespace)
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return secret.Annotations[credentialsLockAnnotation] == "true", nil
}

func (r *UnlockCassandraCredentials) Execute(ctx core.ExecutionContext) error {
	log := ctx.Get(constants.ContextLogger).(*zap.Logger)
	log.Warn("Cassandra credentials secret is still locked after reconcile, unlocking it")
	return (&UpdateCassandraCredentials{}).Execute(ctx)
}
