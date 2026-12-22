/*
Copyright 2022 The Katalyst Authors.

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

package lifecycle

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/pointer"

	nodeapis "github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	fakeclient "github.com/kubewharf/katalyst-api/pkg/client/clientset/versioned/fake"
	katalyst_base "github.com/kubewharf/katalyst-core/cmd/base"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-controller/app/options"
)

func TestCNRLifecycle_Run(t *testing.T) {
	t.Parallel()

	type fields struct {
		node *corev1.Node
		cnr  *nodeapis.CustomNodeResource
	}
	tests := []struct {
		name    string
		fields  fields
		wantCNR *nodeapis.CustomNodeResource
	}{
		{
			name: "test-create",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"test": "test",
						},
					},
				},
			},
			wantCNR: &nodeapis.CustomNodeResource{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
					Labels: map[string]string{
						"test": "test",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "v1",
							Kind:               "Node",
							Name:               "node1",
							UID:                "",
							Controller:         pointer.Bool(true),
							BlockOwnerDeletion: pointer.Bool(true),
						},
					},
				},
			},
		},
		{
			name: "test-update",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"test": "test-1",
						},
					},
				},
				cnr: &nodeapis.CustomNodeResource{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"test": "test",
						},
					},
				},
			},
			wantCNR: &nodeapis.CustomNodeResource{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
					Labels: map[string]string{
						"test": "test-1",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "v1",
							Kind:               "Node",
							Name:               "node1",
							UID:                "",
							Controller:         pointer.Bool(true),
							BlockOwnerDeletion: pointer.Bool(true),
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			genericCtx, err := katalyst_base.GenerateFakeGenericContext([]runtime.Object{tt.fields.node}, []runtime.Object{tt.fields.cnr})
			assert.NoError(t, err)

			conf, err := options.NewOptions().Config()
			require.NoError(t, err)
			require.NotNil(t, conf)

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			cl, err := NewCNRLifecycle(ctx,
				conf.GenericConfiguration,
				conf.GenericControllerConfiguration,
				conf.ControllersConfiguration.CNRLifecycleConfig,
				genericCtx.Client,
				genericCtx.KubeInformerFactory.Core().V1().Nodes(),
				genericCtx.InternalInformerFactory.Node().V1alpha1().CustomNodeResources(),
				genericCtx.EmitterPool.GetDefaultMetricsEmitter(),
			)
			assert.NoError(t, err)

			// test cache not synced
			err = cl.sync(tt.fields.node.Name)
			assert.NoError(t, err)

			genericCtx.KubeInformerFactory.Start(cl.ctx.Done())
			genericCtx.InternalInformerFactory.Start(cl.ctx.Done())
			go cl.Run()

			syncCtx, stopSync := context.WithTimeout(ctx, 10*time.Second)
			defer stopSync()
			require.True(t, cache.WaitForCacheSync(syncCtx.Done(), cl.nodeListerSynced, cl.cnrListerSynced))
			waitForCNR := func() {
				require.Eventually(t, func() bool {
					got, err := cl.cnrLister.Get(tt.fields.node.Name)
					return err == nil && reflect.DeepEqual(tt.wantCNR, got)
				}, 10*time.Second, 10*time.Millisecond, "CNR must converge in the informer cache")
			}
			waitForCNR()

			gotCNR, err := cl.cnrLister.Get(tt.fields.node.Name)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantCNR, gotCNR)

			var createsBefore int
			fakeClient := cl.client.InternalClient.(*fakeclient.Clientset)
			for _, action := range fakeClient.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "customnoderesources" {
					createsBefore++
				}
			}
			// test recreate
			err = cl.client.InternalClient.NodeV1alpha1().CustomNodeResources().Delete(context.Background(), tt.fields.node.Name, metav1.DeleteOptions{})
			assert.NoError(t, err)
			require.Eventually(t, func() bool {
				creates := 0
				for _, action := range fakeClient.Actions() {
					if action.GetVerb() == "create" && action.GetResource().Resource == "customnoderesources" {
						creates++
					}
				}
				return creates > createsBefore
			}, 10*time.Second, 10*time.Millisecond, "deletion must trigger a new CNR create")
			waitForCNR()

			gotCNR, err = cl.cnrLister.Get(tt.fields.node.Name)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantCNR, gotCNR)
		})
	}
}

func TestCNRLifecycle_updateOrCreateCNR(t *testing.T) {
	t.Parallel()

	type fields struct {
		node          *corev1.Node
		cnr           *nodeapis.CustomNodeResource
		labelKeepKeys sets.String
	}
	tests := []struct {
		name       string
		fields     fields
		wantLabels map[string]string
	}{
		{
			name: "test-update",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"test": "test-1",
						},
					},
				},
				cnr: &nodeapis.CustomNodeResource{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"test": "test",
						},
					},
				},
			},
			wantLabels: map[string]string{
				"test": "test-1",
			},
		},
		{
			name: "clean-stale-label",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"a": "1",
						},
					},
				},
				cnr: &nodeapis.CustomNodeResource{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"a":     "1",
							"stale": "x",
						},
					},
				},
			},
			wantLabels: map[string]string{
				"a": "1",
			},
		},
		{
			name: "keep-list-preserve",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"a": "1",
						},
					},
				},
				cnr: &nodeapis.CustomNodeResource{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"a":    "1",
							"keep": "old",
						},
					},
				},
				labelKeepKeys: sets.NewString("keep"),
			},
			wantLabels: map[string]string{
				"a":    "1",
				"keep": "old",
			},
		},
		{
			name: "keep-list-overridden-by-node",
			fields: fields{
				node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"keep": "new",
						},
					},
				},
				cnr: &nodeapis.CustomNodeResource{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
						Labels: map[string]string{
							"keep": "old",
						},
					},
				},
				labelKeepKeys: sets.NewString("keep"),
			},
			wantLabels: map[string]string{
				"keep": "new",
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			genericCtx, err := katalyst_base.GenerateFakeGenericContext([]runtime.Object{tt.fields.node}, []runtime.Object{tt.fields.cnr})
			assert.NoError(t, err)

			conf, err := options.NewOptions().Config()
			require.NoError(t, err)
			require.NotNil(t, conf)

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			cl, err := NewCNRLifecycle(ctx,
				conf.GenericConfiguration,
				conf.GenericControllerConfiguration,
				conf.ControllersConfiguration.CNRLifecycleConfig,
				genericCtx.Client,
				genericCtx.KubeInformerFactory.Core().V1().Nodes(),
				genericCtx.InternalInformerFactory.Node().V1alpha1().CustomNodeResources(),
				genericCtx.EmitterPool.GetDefaultMetricsEmitter(),
			)
			assert.NoError(t, err)

			if tt.fields.labelKeepKeys != nil {
				cl.labelKeepKeys = tt.fields.labelKeepKeys
			}

			err = cl.updateOrCreateCNR(tt.fields.node)
			assert.NoError(t, err)

			gotCNR, err := cl.client.InternalClient.NodeV1alpha1().CustomNodeResources().Get(
				context.Background(), tt.fields.node.Name, metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tt.wantLabels, gotCNR.Labels)
		})
	}
}
