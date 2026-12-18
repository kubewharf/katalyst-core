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

package service_discovery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	katalystbase "github.com/kubewharf/katalyst-core/cmd/base"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
)

func TestServiceSinglePortSDManage(t *testing.T) {
	t.Parallel()

	server1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer func() {
		server1.Close()
		server2.Close()
	}()
	u1, err := url.Parse(server1.URL)
	assert.NoError(t, err)
	port1, err := strconv.Atoi(u1.Port())
	assert.NoError(t, err)

	u2, err := url.Parse(server2.URL)
	assert.NoError(t, err)
	port2, err := strconv.Atoi(u2.Port())
	assert.NoError(t, err)

	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns-t",
			Name:      "name-t",
		},
	}

	endpoint := &v1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns-t",
			Name:      "name-t",
		},
		Subsets: []v1.EndpointSubset{
			{
				Addresses: []v1.EndpointAddress{{
					IP: u1.Hostname(),
				}},
				Ports: []v1.EndpointPort{
					{
						Name:     "port-t",
						Port:     int32(port1),
						Protocol: v1.ProtocolTCP,
					},
				},
			},
			{
				Addresses: []v1.EndpointAddress{{
					IP: u2.Hostname(),
				}},
				Ports: []v1.EndpointPort{
					{
						Name:     "port-t",
						Port:     int32(port2),
						Protocol: v1.ProtocolTCP,
					},
				},
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	genericCtx := newServiceDiscoveryContext(false, service, endpoint)

	conf := &generic.ServiceDiscoveryConf{
		Name: ServiceDiscoveryServiceSinglePort,
		ServiceSinglePortSDConf: &generic.ServiceSinglePortSDConf{
			Namespace: "ns-t",
			Name:      "name-t",
			PortName:  "port-t",
		},
	}
	m, err := GetSDManager(ctx, genericCtx, conf)
	require.NoError(t, err)
	sd := m.(*serviceSinglePortSDManager)
	require.NotNil(t, sd.epLister)
	require.Nil(t, sd.sliceLister)

	genericCtx.KubeInformerFactory.Start(ctx.Done())
	require.NoError(t, m.Run())
	require.Len(t, genericCtx.KubeInformerFactory.WaitForCacheSync(ctx.Done()), 2)

	endpoints, err := m.GetEndpoints()
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("[%v]:%v", u1.Hostname(), port1),
		fmt.Sprintf("[%v]:%v", u2.Hostname(), port2),
	},
		endpoints)
}

func TestServiceSinglePortSDManagerEndpointSlices(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	server1 := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server2 := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server1.Close)
	t.Cleanup(server2.Close)
	u1, err := url.Parse(server1.URL)
	require.NoError(t, err)
	u2, err := url.Parse(server2.URL)
	require.NoError(t, err)
	port1, err := strconv.Atoi(u1.Port())
	require.NoError(t, err)
	port2, err := strconv.Atoi(u2.Port())
	require.NoError(t, err)

	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns-t", Name: "slice-1",
			Labels: map[string]string{discoveryv1.LabelServiceName: "name-t"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: ptr.To("port-t"), Port: ptr.To(int32(port1)), Protocol: ptr.To(v1.ProtocolTCP)},
		},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{u1.Hostname(), u1.Hostname()},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
	}
	second := slice.DeepCopy()
	second.Name = "slice-2"
	second.Ports = []discoveryv1.EndpointPort{{Name: ptr.To("port-t"), Port: ptr.To(int32(port2))}}
	second.Endpoints = []discoveryv1.Endpoint{{Addresses: []string{u2.Hostname()}}}
	duplicate := slice.DeepCopy()
	duplicate.Name = "duplicate"
	notReady := second.DeepCopy()
	notReady.Name = "not-ready"
	notReady.Endpoints[0].Conditions.Ready = ptr.To(false)
	notReady.Ports[0].Port = ptr.To(int32(port1))
	otherService := second.DeepCopy()
	otherService.Name = "other-service"
	otherService.Labels[discoveryv1.LabelServiceName] = "other-service"
	otherNamespace := second.DeepCopy()
	otherNamespace.Namespace = "other-ns"
	service := &v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-t", Name: "name-t"}}
	genericCtx := newServiceDiscoveryContext(true, service, slice, second, duplicate, notReady, otherService, otherNamespace)
	m, err := NewServiceSinglePortSDManager(ctx, genericCtx, serviceDiscoveryTestConf())
	require.NoError(t, err)
	sd := m.(*serviceSinglePortSDManager)
	require.NotNil(t, sd.sliceLister)
	require.Nil(t, sd.epLister)
	genericCtx.KubeInformerFactory.Start(ctx.Done())
	require.NoError(t, m.Run())
	require.Len(t, genericCtx.KubeInformerFactory.WaitForCacheSync(ctx.Done()), 2)

	endpoints, err := m.GetEndpoints()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("[%s]:%d", u1.Hostname(), port1),
		fmt.Sprintf("[%s]:%d", u2.Hostname(), port2),
	}, endpoints)
	for _, action := range genericCtx.Client.KubeClient.(*fake.Clientset).Actions() {
		assert.NotEqual(t, "endpoints", action.GetResource().Resource)
	}
}

func TestServiceSinglePortSDManagerFiltersEndpointSlices(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		modify func(*discoveryv1.EndpointSlice)
	}{
		{name: "not ready", modify: func(s *discoveryv1.EndpointSlice) { s.Endpoints[0].Conditions.Ready = ptr.To(false) }},
		{name: "wrong port name", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Name = ptr.To("other") }},
		{name: "missing port name", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Name = nil }},
		{name: "missing port", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = nil }},
		{name: "zero port", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = ptr.To(int32(0)) }},
		{name: "negative port", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = ptr.To(int32(-1)) }},
		{name: "out of range port", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = ptr.To(int32(65536)) }},
		{name: "UDP", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Protocol = ptr.To(v1.ProtocolUDP) }},
		{name: "SCTP", modify: func(s *discoveryv1.EndpointSlice) { s.Ports[0].Protocol = ptr.To(v1.ProtocolSCTP) }},
		{name: "other service", modify: func(s *discoveryv1.EndpointSlice) { s.Labels[discoveryv1.LabelServiceName] = "other" }},
		{name: "other namespace", modify: func(s *discoveryv1.EndpointSlice) { s.Namespace = "other" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			t.Cleanup(server.Close)
			u, err := url.Parse(server.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(u.Port())
			require.NoError(t, err)
			slice := &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns-t", Name: "slice-t",
					Labels: map[string]string{discoveryv1.LabelServiceName: "name-t"},
				},
				Ports:     []discoveryv1.EndpointPort{{Name: ptr.To("port-t"), Port: ptr.To(int32(port))}},
				Endpoints: []discoveryv1.Endpoint{{Addresses: []string{u.Hostname()}}},
			}
			tc.modify(slice)
			genericCtx := newServiceDiscoveryContext(true,
				&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-t", Name: "name-t"}}, slice)
			m, err := NewServiceSinglePortSDManager(ctx, genericCtx, serviceDiscoveryTestConf())
			require.NoError(t, err)
			genericCtx.KubeInformerFactory.Start(ctx.Done())
			require.NoError(t, m.Run())
			endpoints, err := m.GetEndpoints()
			require.Error(t, err)
			assert.Empty(t, endpoints)
		})
	}
}

func TestServiceSinglePortSDManagerEmptySlicesDoNotUseEndpoints(t *testing.T) {
	t.Parallel()

	for _, withSlice := range []bool{false, true} {
		t.Run(fmt.Sprintf("slice_exists_%t", withSlice), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			t.Cleanup(server.Close)
			u, err := url.Parse(server.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(u.Port())
			require.NoError(t, err)
			objects := []runtime.Object{
				&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-t", Name: "name-t"}},
				&v1.Endpoints{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns-t", Name: "name-t"},
					Subsets: []v1.EndpointSubset{{
						Addresses: []v1.EndpointAddress{{IP: u.Hostname()}},
						Ports:     []v1.EndpointPort{{Name: "port-t", Port: int32(port)}},
					}},
				},
			}
			if withSlice {
				objects = append(objects, &discoveryv1.EndpointSlice{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "ns-t", Name: "empty-slice",
						Labels: map[string]string{discoveryv1.LabelServiceName: "name-t"},
					},
				})
			}
			genericCtx := newServiceDiscoveryContext(true, objects...)
			m, err := NewServiceSinglePortSDManager(ctx, genericCtx, serviceDiscoveryTestConf())
			require.NoError(t, err)
			genericCtx.KubeInformerFactory.Start(ctx.Done())
			require.NoError(t, m.Run())
			endpoints, err := m.GetEndpoints()
			require.Error(t, err)
			assert.Empty(t, endpoints)
		})
	}
}

func TestServiceSinglePortSDManagerDiscoveryError(t *testing.T) {
	t.Parallel()

	for _, discoveryErr := range []error{
		apierrors.NewForbidden(schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"}, "", fmt.Errorf("denied")),
		fmt.Errorf("connection refused"),
	} {
		t.Run(discoveryErr.Error(), func(t *testing.T) {
			t.Parallel()
			genericCtx := newServiceDiscoveryContext(false)
			kubeClient := genericCtx.Client.KubeClient.(*fake.Clientset)
			kubeClient.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, discoveryErr
			})
			m, err := NewServiceSinglePortSDManager(context.Background(), genericCtx, serviceDiscoveryTestConf())
			require.ErrorIs(t, err, discoveryErr)
			assert.Nil(t, m)
			assert.Len(t, kubeClient.Actions(), 1)
		})
	}
}

func newServiceDiscoveryContext(supportsSlices bool, objects ...runtime.Object) *katalystbase.GenericContext {
	kubeClient := fake.NewSimpleClientset(objects...)
	kubeClient.Resources = []*metav1.APIResourceList{{
		GroupVersion: v1.SchemeGroupVersion.String(),
		APIResources: []metav1.APIResource{{Name: "endpoints", Namespaced: true}},
	}}
	if supportsSlices {
		kubeClient.Resources = append(kubeClient.Resources, &metav1.APIResourceList{
			GroupVersion: discoveryv1.SchemeGroupVersion.String(),
			APIResources: []metav1.APIResource{{Name: "endpointslices", Namespaced: true}},
		})
	}
	return &katalystbase.GenericContext{
		Client:              &client.GenericClientSet{KubeClient: kubeClient, DiscoveryClient: kubeClient.Discovery()},
		KubeInformerFactory: informers.NewSharedInformerFactory(kubeClient, 0),
	}
}

func serviceDiscoveryTestConf() *generic.ServiceDiscoveryConf {
	return &generic.ServiceDiscoveryConf{
		Name: ServiceDiscoveryServiceSinglePort,
		ServiceSinglePortSDConf: &generic.ServiceSinglePortSDConf{
			Namespace: "ns-t", Name: "name-t", PortName: "port-t",
		},
	}
}
