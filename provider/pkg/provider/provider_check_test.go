// Copyright 2016-2026, Pulumi Corporation.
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

package provider

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	structpb "google.golang.org/protobuf/types/known/structpb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	fakeclients "github.com/pulumi/pulumi-kubernetes/provider/v4/pkg/clients/fake"
)

const checkTestURN = "urn:pulumi:test::test::kubernetes:core/v1:ConfigMap::cm"

var checkTestUnknown = resource.MakeComputed(resource.NewStringProperty(""))

func checkTestConfigMap(namespace *resource.PropertyValue, data resource.PropertyValue) resource.PropertyMap {
	meta := resource.PropertyMap{"name": resource.NewStringProperty("cm")}
	if namespace != nil {
		meta["namespace"] = *namespace
	}
	return resource.PropertyMap{
		"apiVersion": resource.NewStringProperty("v1"),
		"kind":       resource.NewStringProperty("ConfigMap"),
		"metadata":   resource.NewObjectProperty(meta),
		"data":       resource.NewObjectProperty(resource.PropertyMap{"key": data}),
	}
}

func checkTestProvider(t *testing.T) (*kubeProvider, *fakeclients.SimpleDynamicClient) {
	k, err := makeKubeProvider(newMockHost(&mockEngine{t: t}), "kubernetes", "v0.0.0",
		[]byte("{}"), []byte("{}"), []byte("{}"))
	require.NoError(t, err)
	cs, _, _, client := fakeclients.NewSimpleDynamicClient()
	k.clientSet = cs
	k.defaultNamespace = "provider-default"
	k.enableSecrets = true
	return k, client
}

func checkTestMarshal(t *testing.T, pm resource.PropertyMap) *structpb.Struct {
	s, err := plugin.MarshalProperties(pm, plugin.MarshalOptions{KeepUnknowns: true, SkipNulls: false, KeepSecrets: true})
	require.NoError(t, err)
	return s
}

// TestCheck_DefaultNamespace checks that Check fills in the provider's default namespace only when the
// namespace is unset, and that it leaves a namespace that is unknown during preview unknown.
func TestCheck_DefaultNamespace(t *testing.T) {
	ptr := func(v resource.PropertyValue) *resource.PropertyValue { return &v }

	tests := []struct {
		name string
		news resource.PropertyMap
		// want is the checked namespace; nil means the namespace must be unknown.
		want *resource.PropertyValue
	}{
		{
			name: "unknown namespace and unknown secret data stay unknown",
			news: checkTestConfigMap(ptr(checkTestUnknown), resource.MakeSecret(checkTestUnknown)),
		},
		{
			name: "unknown namespace with all other inputs known stays unknown",
			news: checkTestConfigMap(ptr(checkTestUnknown), resource.NewStringProperty("value")),
		},
		{
			name: "unset namespace gets the default namespace",
			news: checkTestConfigMap(nil, resource.NewStringProperty("value")),
			want: ptr(resource.NewStringProperty("provider-default")),
		},
		{
			name: "empty namespace gets the default namespace",
			news: checkTestConfigMap(ptr(resource.NewStringProperty("")), resource.NewStringProperty("value")),
			want: ptr(resource.NewStringProperty("provider-default")),
		},
		{
			name: "unset namespace with unknown data gets the default namespace",
			news: checkTestConfigMap(nil, checkTestUnknown),
			want: ptr(resource.NewStringProperty("provider-default")),
		},
		{
			name: "known namespace is kept",
			news: checkTestConfigMap(ptr(resource.NewStringProperty("app")), checkTestUnknown),
			want: ptr(resource.NewStringProperty("app")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := checkTestProvider(t)

			resp, err := k.Check(context.Background(), &pulumirpc.CheckRequest{
				Urn:  checkTestURN,
				News: checkTestMarshal(t, tt.news),
			})
			require.NoError(t, err)
			require.Empty(t, resp.GetFailures())

			checked, err := plugin.UnmarshalProperties(resp.GetInputs(), plugin.MarshalOptions{
				KeepUnknowns: true, SkipNulls: false, KeepSecrets: true,
			})
			require.NoError(t, err)
			require.True(t, checked["metadata"].IsObject(), "metadata: %v", checked["metadata"])
			namespace, has := checked["metadata"].ObjectValue()["namespace"]
			require.True(t, has, "checked inputs have no namespace: %v", checked)

			if tt.want == nil {
				assert.True(t, namespace.IsComputed(), "namespace: %v", namespace)
			} else {
				assert.Equal(t, *tt.want, namespace)
			}
			// Check never changes the data, known or unknown.
			assert.Equal(t, tt.news["data"], checked["data"])
		})
	}
}

// TestCreatePreview_UnknownNamespaceSkipsDryRun checks that the preview of a create whose only unknown input
// is its namespace sends no request to the cluster, so that no dry run happens in the default namespace.
func TestCreatePreview_UnknownNamespaceSkipsDryRun(t *testing.T) {
	k, client := checkTestProvider(t)
	k.serverSideApplyMode = true

	checked, err := k.Check(context.Background(), &pulumirpc.CheckRequest{
		Urn:  checkTestURN,
		News: checkTestMarshal(t, checkTestConfigMap(&checkTestUnknown, resource.NewStringProperty("value"))),
	})
	require.NoError(t, err)
	require.Empty(t, checked.GetFailures())

	created, err := k.Create(context.Background(), &pulumirpc.CreateRequest{
		Urn:        checkTestURN,
		Properties: checked.GetInputs(),
		Preview:    true,
	})
	require.NoError(t, err)
	assert.Empty(t, client.Actions(), "the preview sent requests to the cluster")
	assert.Empty(t, created.GetId())
	assert.True(t, proto.Equal(checked.GetInputs(), created.GetProperties()),
		"create preview changed the checked inputs: %v", created.GetProperties())
}

// TestDiff_UnknownNamespace checks that Diff reports a namespace that is unknown during preview as a change that
// replaces the object, and that it still compares an unset or empty namespace as the default namespace.
func TestDiff_UnknownNamespace(t *testing.T) {
	ptr := func(v resource.PropertyValue) *resource.PropertyValue { return &v }
	configMap := func(namespace string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "cm", "namespace": namespace}, "data": map[string]any{"key": "value"}}
	}

	tests := []struct {
		name    string
		urn     string
		old     map[string]any
		news    resource.PropertyMap
		replace bool
	}{
		{
			name:    "unknown namespace replaces an object in the default namespace",
			old:     configMap(defaultNamespace),
			news:    checkTestConfigMap(ptr(checkTestUnknown), resource.NewStringProperty("value")),
			replace: true,
		},
		{
			name:    "unknown namespace replaces an object in another namespace",
			old:     configMap("open"),
			news:    checkTestConfigMap(ptr(checkTestUnknown), resource.NewStringProperty("value")),
			replace: true,
		},
		{
			name: "unset namespace is the default namespace",
			old:  configMap(defaultNamespace),
			news: checkTestConfigMap(nil, resource.NewStringProperty("value")),
		},
		{
			name: "empty namespace is the default namespace",
			old:  configMap(defaultNamespace),
			news: checkTestConfigMap(ptr(resource.NewStringProperty("")), resource.NewStringProperty("value")),
		},
		{
			name: "same known namespace",
			old:  configMap(defaultNamespace),
			news: checkTestConfigMap(ptr(resource.NewStringProperty(defaultNamespace)), resource.NewStringProperty("value")),
		},
		{
			name:    "other known namespace replaces",
			old:     configMap(defaultNamespace),
			news:    checkTestConfigMap(ptr(resource.NewStringProperty("open")), resource.NewStringProperty("value")),
			replace: true,
		},
		{
			name: "unknown namespace of a kind without namespaces is cleared",
			urn:  "urn:pulumi:test::test::kubernetes:core/v1:Namespace::ns",
			old:  map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "ns"}},
			news: resource.PropertyMap{
				"apiVersion": resource.NewStringProperty("v1"),
				"kind":       resource.NewStringProperty("Namespace"),
				"metadata": resource.NewObjectProperty(resource.PropertyMap{
					"name": resource.NewStringProperty("ns"), "namespace": checkTestUnknown,
				}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			urn := tt.urn
			if urn == "" {
				urn = checkTestURN
			}
			k, _ := checkTestProvider(t)
			k.serverSideApplyMode = true
			k.defaultNamespace = defaultNamespace
			old := &unstructured.Unstructured{Object: tt.old}
			olds := checkpointObject(old, old.DeepCopy(), nil, "v1", "pulumi-kubernetes")

			checked, err := k.Check(context.Background(), &pulumirpc.CheckRequest{
				Urn: urn, Olds: checkTestMarshal(t, olds), News: checkTestMarshal(t, tt.news),
			})
			require.NoError(t, err)
			require.Empty(t, checked.GetFailures())

			resp, err := k.Diff(context.Background(), &pulumirpc.DiffRequest{
				Urn:       urn,
				Id:        old.GetName(),
				Olds:      checkTestMarshal(t, olds),
				OldInputs: checkTestMarshal(t, olds["__inputs"].ObjectValue()),
				News:      checked.GetInputs(),
			})
			require.NoError(t, err)

			if tt.replace {
				assert.Equal(t, pulumirpc.DiffResponse_DIFF_SOME, resp.GetChanges())
				assert.Equal(t, []string{"metadata.namespace"}, resp.GetReplaces())
				require.Contains(t, resp.GetDetailedDiff(), "metadata.namespace")
				assert.Equal(t, pulumirpc.PropertyDiff_UPDATE_REPLACE, resp.GetDetailedDiff()["metadata.namespace"].GetKind())
			} else {
				assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.GetChanges(), "diff: %v", resp.GetDetailedDiff())
				assert.Empty(t, resp.GetReplaces())
			}
			assert.False(t, resp.GetDeleteBeforeReplace())
		})
	}
}
