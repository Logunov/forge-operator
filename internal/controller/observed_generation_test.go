/*
Copyright 2026 Dan Molik.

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

package controller

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// TestStatusObservedGeneration checks that every kind whose status reports
// conditions also reports status.observedGeneration, so tools that wait on
// a resource (kstatus, Argo CD, Flux, kubectl wait) can tell whether its
// conditions describe the current spec.
func TestStatusObservedGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := hyperv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for kind, typ := range scheme.KnownTypes(hyperv1.SchemeGroupVersion) {
		status, ok := typ.FieldByName("Status")
		if !ok || status.Type.Kind() != reflect.Struct {
			continue
		}
		if _, ok := status.Type.FieldByName("Conditions"); !ok {
			continue
		}
		f, ok := status.Type.FieldByName("ObservedGeneration")
		if !ok || f.Type.Kind() != reflect.Int64 {
			t.Errorf("%s: status has conditions but no int64 observedGeneration", kind)
		}
	}
}
