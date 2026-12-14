/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nfdmaster

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	nfdlisters "github.com/openshift/node-feature-discovery/api/generated/listers/nfd/v1alpha1"
	nfdv1alpha1 "github.com/openshift/node-feature-discovery/api/nfd/v1alpha1"
	"github.com/openshift/node-feature-discovery/pkg/features"
)

func TestGetNodeNameForObj(t *testing.T) {
	// Test missing label
	obj := &nfdv1alpha1.NodeFeature{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "bar"}}
	_, err := getNodeNameForObj(obj)
	assert.Error(t, err)

	// Test empty label
	obj.SetLabels(map[string]string{nfdv1alpha1.NodeFeatureObjNodeNameLabel: ""})
	_, err = getNodeNameForObj(obj)
	assert.Error(t, err)

	// Test proper node name
	obj.SetLabels(map[string]string{nfdv1alpha1.NodeFeatureObjNodeNameLabel: "node-1"})
	n, err := getNodeNameForObj(obj)
	assert.Nil(t, err)
	assert.Equal(t, n, "node-1")
}

func newTestNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"name": name,
			},
		},
	}
}

func TestIsNamespaceSelected(t *testing.T) {
	//nolint:staticcheck // See issue #2400 for migration to NewClientset
	fakeCli := fakeclient.NewSimpleClientset(newTestNamespace("fake"))
	fakeCli.PrependWatchReactor("*", func(action clienttesting.Action) (handled bool, ret watch.Interface, err error) {
		gvr := action.GetResource()
		ns := action.GetNamespace()
		watch, err := fakeCli.Tracker().Watch(gvr, ns)
		if err != nil {
			return false, nil, err
		}
		return true, watch, nil
	})

	c := &nfdController{namespace: "openshift-nfd"}

	testcases := []struct {
		name                         string
		objectNamespace              string
		nodeFeatureNamespaceSelector *metav1.LabelSelector
		expectedResult               bool
	}{
		{
			name:                         "no selector trusts only the operand namespace",
			objectNamespace:              "openshift-nfd",
			nodeFeatureNamespaceSelector: nil,
			expectedResult:               true,
		},
		{
			name:                         "no selector ignores a user namespace",
			objectNamespace:              "user-namespace",
			nodeFeatureNamespaceSelector: nil,
			expectedResult:               false,
		},
		{
			name:            "namespace not selected",
			objectNamespace: "random",
			nodeFeatureNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "name",
						Operator: metav1.LabelSelectorOpIn,
						Values:   []string{"fake"},
					},
				},
			},
			expectedResult: false,
		},
		{
			name:            "namespace is selected",
			objectNamespace: "fake",
			nodeFeatureNamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"name": "fake"},
			},
			expectedResult: true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.nodeFeatureNamespaceSelector == nil {
				c.namespaceLister = nil
			} else {
				labelMap, err := metav1.LabelSelectorAsSelector(tc.nodeFeatureNamespaceSelector)
				assert.Nil(t, err)
				lister, err := newNamespaceLister(fakeCli, labelMap)
				assert.Nil(t, err)
				t.Cleanup(lister.stop)
				c.namespaceLister = lister
			}
			res := c.isNamespaceSelected(tc.objectNamespace)
			assert.Equal(t, tc.expectedResult, res)
		})
	}
}

func TestGetAndMergeNodeFeaturesIgnoresOtherNamespaces(t *testing.T) {
	const (
		nfdNamespace  = "openshift-nfd"
		userNamespace = "user-namespace"
		nodeName      = "worker-1"
	)

	workerObject := nodeFeature(nfdNamespace, nodeName, nodeName, map[string]string{"trusted": "from-worker"}, "system.name", "nodename", "worker-1")
	userObject := nodeFeature(userNamespace, "injected", nodeName, map[string]string{"injected": "from-user"}, "kernel.config", "FAKE", "y")

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(workerObject); err != nil {
		t.Fatal(err)
	}
	if err := indexer.Add(userObject); err != nil {
		t.Fatal(err)
	}

	master := newFakeMaster()
	master.namespace = nfdNamespace
	master.nfdController = &nfdController{
		namespace:     nfdNamespace,
		featureLister: nfdlisters.NewNodeFeatureLister(indexer),
	}

	merged, err := master.getAndMergeNodeFeatures(nodeName)
	assert.NoError(t, err)
	// DisableAutoPrefix is process-wide and another test leaves it enabled,
	// so the label key depends on test order.
	assert.Equal(t, map[string]string{
		featureLabelKey("trusted"): "from-worker",
	}, merged.Spec.Labels)
	assert.Equal(t, map[string]string{"nodename": "worker-1"}, merged.Spec.Features.Attributes["system.name"].Elements)
	_, injectedFeatures := merged.Spec.Features.Attributes["kernel.config"]
	assert.False(t, injectedFeatures, "features from a NodeFeature outside the operand namespace must not be merged")
	_, injectedLabel := merged.Spec.Labels[featureLabelKey("injected")]
	assert.False(t, injectedLabel, "labels from a NodeFeature outside the operand namespace must not be merged")
}

// featureLabelKey returns the label key getAndMergeNodeFeatures produces for
// name, including the feature namespace prefix unless DisableAutoPrefix is on.
func featureLabelKey(name string) string {
	if features.NFDFeatureGate.Enabled(features.DisableAutoPrefix) {
		return name
	}
	return nfdv1alpha1.FeatureLabelNs + "/" + name
}

func nodeFeature(namespace, name, nodeName string, labels map[string]string, feature, key, value string) *nfdv1alpha1.NodeFeature {
	return &nfdv1alpha1.NodeFeature{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				nfdv1alpha1.NodeFeatureObjNodeNameLabel: nodeName,
			},
		},
		Spec: nfdv1alpha1.NodeFeatureSpec{
			Labels: labels,
			Features: nfdv1alpha1.Features{
				Attributes: map[string]nfdv1alpha1.AttributeFeatureSet{
					feature: {Elements: map[string]string{key: value}},
				},
			},
		},
	}
}
