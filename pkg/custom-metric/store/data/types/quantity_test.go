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

package types

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestMetricItemQuantityPrecision(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		value float64
		want  string
	}{
		{10000000001, "10000000001e0"},
		{-10000000001, "-10000000001e0"},
		{9007199254740991, "9007199254740991e0"},
		{9999999999, "9999999999"},
		{1e10, "10e9"},
		{1e-5, "10e-6"},
		{-0.125, "-0.125"},
		{0, "0"},
	} {
		tt := tt
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()

			want := resource.MustParse(tt.want)
			for _, item := range []Item{
				NewInternalItem(tt.value, 0),
				&AggregatedItem{Value: tt.value},
			} {
				got := item.GetQuantity()
				if got.Cmp(want) != 0 || got.Format != want.Format {
					t.Errorf("%T.GetQuantity() = %s (%s), want %s (%s)", item, got.String(), got.Format, tt.want, want.Format)
				}
			}
		})
	}
}
