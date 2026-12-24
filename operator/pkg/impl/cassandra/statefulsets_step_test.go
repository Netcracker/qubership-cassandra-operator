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
	"testing"

	"github.com/Netcracker/qubership-cassandra-operator/api/v1alpha1"
)

func TestIsDRDeployment(t *testing.T) {
	tests := []struct {
		name string
		spec *v1alpha1.CassandraDeployment
		want bool
	}{
		{
			name: "nil spec",
			spec: nil,
			want: false,
		},
		{
			name: "single DC non-DR deployment",
			spec: deploymentWithDataCenters(&v1alpha1.DataCenter{Name: "dc1", Deploy: true}),
			want: false,
		},
		{
			name: "HA multi-DC non-DR deployment",
			spec: deploymentWithDataCenters(
				&v1alpha1.DataCenter{Name: "dc1", Deploy: true},
				&v1alpha1.DataCenter{Name: "dc2", Deploy: true},
			),
			want: false,
		},
		{
			name: "DR deployment with active local DC",
			spec: deploymentWithDataCenters(
				&v1alpha1.DataCenter{Name: "dc1", Deploy: true},
				&v1alpha1.DataCenter{Name: "dc2", Deploy: false},
			),
			want: true,
		},
		{
			name: "DR standby deployment with existing remote DC",
			spec: deploymentWithDataCenters(
				&v1alpha1.DataCenter{Name: "dc1", Deploy: false},
				&v1alpha1.DataCenter{Name: "dc2", Deploy: true},
			),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDRDeployment(tt.spec); got != tt.want {
				t.Fatalf("isDRDeployment() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildJvmExtraOpts(t *testing.T) {
	resetOpt := "-D" + resetBootstrapProgressKey + "=false"
	tests := []struct {
		name      string
		userValue string
		want      string
	}{
		{
			name:      "empty user value",
			userValue: "",
			want:      resetOpt,
		},
		{
			name:      "whitespace user value",
			userValue: "   ",
			want:      resetOpt,
		},
		{
			name:      "existing user opts",
			userValue: "-XX:+UseG1GC",
			want:      "-XX:+UseG1GC " + resetOpt,
		},
		{
			name:      "user already sets property false",
			userValue: "-D" + resetBootstrapProgressKey + "=false",
			want:      "-D" + resetBootstrapProgressKey + "=false",
		},
		{
			name:      "user already sets property true",
			userValue: "-D" + resetBootstrapProgressKey + "=true",
			want:      "-D" + resetBootstrapProgressKey + "=true",
		},
		{
			name:      "user opts with property already set",
			userValue: "-XX:+UseG1GC -D" + resetBootstrapProgressKey + "=true",
			want:      "-XX:+UseG1GC -D" + resetBootstrapProgressKey + "=true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildJvmExtraOpts(tt.userValue); got != tt.want {
				t.Fatalf("buildJvmExtraOpts(%q) = %q, want %q", tt.userValue, got, tt.want)
			}
		})
	}
}

func deploymentWithDataCenters(dcs ...*v1alpha1.DataCenter) *v1alpha1.CassandraDeployment {
	return &v1alpha1.CassandraDeployment{
		Spec: v1alpha1.CassandraSpec{
			Cassandra: v1alpha1.Cassandra{
				DeploymentSchema: &v1alpha1.DeploymentSchema{
					DataCenters: dcs,
				},
			},
		},
	}
}
