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

package compatibility

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"

	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

type KubernetesVersionCandidate struct {
	Resource               string
	DiscoveryGroupVersions []string
	SupportedVersions      []string
}

type KubernetesVersionConfig struct {
	APIName    string
	Candidates []KubernetesVersionCandidate
}

type kubernetesVersionResolver struct {
	discoveryClient discovery.DiscoveryInterface
	config          KubernetesVersionConfig
}

func NewKubernetesVersionResolver(
	discoveryClient discovery.DiscoveryInterface,
	config KubernetesVersionConfig,
) VersionResolver {
	return &kubernetesVersionResolver{
		discoveryClient: discoveryClient,
		config:          config,
	}
}

func (r *kubernetesVersionResolver) Get(_ context.Context) (string, error) {
	return r.discover()
}

func (r *kubernetesVersionResolver) Refresh(_ context.Context) (string, error) {
	return r.discover()
}

func (r *kubernetesVersionResolver) discover() (string, error) {
	if len(r.config.Candidates) == 0 {
		return "", fmt.Errorf("%s has no Kubernetes API candidates", r.config.APIName)
	}

	var lastNotFoundErr error
	for _, candidate := range r.config.Candidates {
		discoveredGroupVersion, resource, err := native.FindSupportedAPIResource(
			r.discoveryClient,
			candidate.Resource,
			candidate.DiscoveryGroupVersions...,
		)
		if err != nil {
			if native.IsAPIResourceNotFound(err) {
				lastNotFoundErr = err
				continue
			}
			return "", fmt.Errorf("discover %s: %w", r.config.APIName, err)
		}

		version := discoveredGroupVersion
		if resource.Version != "" {
			version = schema.GroupVersion{Group: resource.Group, Version: resource.Version}.String()
		}
		if !candidateSupportsVersion(candidate, version) {
			return "", fmt.Errorf(
				"%s advertises unsupported request group/version %q", candidate.Resource, version)
		}

		return version, nil
	}

	return "", fmt.Errorf("discover %s: %w", r.config.APIName, lastNotFoundErr)
}

func candidateSupportsVersion(candidate KubernetesVersionCandidate, version string) bool {
	for _, supportedVersion := range candidate.SupportedVersions {
		if version == supportedVersion {
			return true
		}
	}
	return false
}
