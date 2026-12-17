// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"net/netip"

	. "github.com/ironcore-dev/ironcore/utils/testing"
	mb "github.com/ironcore-dev/metalbond"
	mbproto "github.com/ironcore-dev/metalbond/pb"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Network self-peering", Label("network"), func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)

	It("rejects self-peering on create", func() {
		network := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "self-peering-create",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{
				ID:        16000,
				PeeredIDs: []int32{16000},
			},
		}

		err := k8sClient.Create(ctx, network)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid-object error, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("a network cannot peer with itself")))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(network), &metalnetv1alpha1.Network{}))).To(BeTrue())
	})

	It("rejects self-peering on update", func() {
		network := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "self-peering-update",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{
				ID:        16001,
				PeeredIDs: []int32{16002},
			},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())

		network.Spec.PeeredIDs = []int32{network.Spec.ID}
		err := k8sClient.Update(ctx, network)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid-object error, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("a network cannot peer with itself")))

		persisted := &metalnetv1alpha1.Network{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(network), persisted)).To(Succeed())
		Expect(persisted.Spec.PeeredIDs).To(ConsistOf(int32(16002)))
	})

	It("preserves local routes when removing a legacy self-peering", func() {
		const vni = uint32(16003)
		network := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "legacy-self-peering",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{ID: int32(vni)},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())
		Expect(networkReconcile(ctx, *network)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		})

		networkInterface := &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "legacy-self-peering-interface",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: network.Name},
				NodeName:   &testNode,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs: []metalnetv1alpha1.IP{{
					Addr: netip.MustParseAddr("10.160.3.1"),
				}},
				Hostname: &testHost,
			},
		}
		Expect(k8sClient.Create(ctx, networkInterface)).To(Succeed())
		Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, networkInterface)).To(Succeed())
			Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())
		})

		// Ensure the controller-created default route exists before installing an
		// ordinary own-VNI STANDARD route.
		Expect(networkReconcile(ctx, *network)).To(Succeed())
		ownPrefix := netip.MustParsePrefix("10.160.3.100/32")
		ownDestination := mb.Destination{IPVersion: mb.IPV4, Prefix: ownPrefix}
		ownNextHop := mb.NextHop{
			TargetAddress: netip.MustParseAddr("::1"),
			Type:          mbproto.NextHopType_STANDARD,
		}
		Expect(metalnetMBClient.AddRoute(mb.VNI(vni), ownDestination, ownNextHop)).To(Succeed())
		DeferCleanup(func() {
			Expect(metalnetMBClient.RemoveRoute(mb.VNI(vni), ownDestination, ownNextHop)).To(Succeed())
		})

		expectLocalRoutes := func() {
			GinkgoHelper()
			routes, err := dpdkClient.ListRoutes(ctx, vni)
			Expect(err).NotTo(HaveOccurred())
			for _, prefix := range []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), ownPrefix} {
				Expect(routes.Items).To(ContainElement(SatisfyAll(
					HaveField("Spec.Prefix.String()", prefix.String()),
					HaveField("Spec.NextHop.VNI", vni),
				)), "local route %s in VNI %d", prefix, vni)
			}
		}
		expectLocalRoutes()

		// Simulate a self-peering persisted before API validation was introduced.
		// The current spec is already valid and contains no self-reference, so
		// reconciliation takes the ordinary missing-peer cleanup path.
		Expect(metalnetCache.AddVniToPeerVnis(vni, vni)).To(Succeed())
		Expect(networkReconcile(ctx, *network)).To(Succeed())

		peers, _ := metalnetCache.GetPeerVnis(vni)
		Expect(peers.Has(vni)).To(BeFalse())
		expectLocalRoutes()
	})
})
