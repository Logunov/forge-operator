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
	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

var _ = DescribeTable("Valkey certificate issuer",
	func(spec hyperspikeiov1.ForgeSpec, want *valkeyv1.IssuerRef) {
		Expect(valkeyIssuer(&hyperspikeiov1.Forge{Spec: spec})).To(Equal(want))
	},
	Entry("without an issuer", hyperspikeiov1.ForgeSpec{CertIssuerType: certv1.ClusterIssuerKind}, nil),
	Entry("with a namespaced issuer", hyperspikeiov1.ForgeSpec{CertIssuer: "ca", CertIssuerType: certv1.IssuerKind},
		&valkeyv1.IssuerRef{Name: "ca", Kind: certv1.IssuerKind}),
	Entry("defaults to a ClusterIssuer", hyperspikeiov1.ForgeSpec{CertIssuer: "ca"},
		&valkeyv1.IssuerRef{Name: "ca", Kind: certv1.ClusterIssuerKind}),
)
