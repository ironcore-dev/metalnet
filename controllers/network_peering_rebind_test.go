// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"net/netip"

	. "github.com/ironcore-dev/ironcore/utils/testing"
	mb "github.com/ironcore-dev/metalbond"
	mbproto "github.com/ironcore-dev/metalbond/pb"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	"github.com/ironcore-dev/metalnet/metalbond"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Network peering rebinding", Label("network"), func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)

	It("removes the former peer's imports and does not replay them", func() {
		const (
			vniA1 int32 = 17200
			vniA2 int32 = 17201
			vniA3 int32 = 17202
		)

		createNetwork := func(name string, vni int32, peers ...int32) *metalnetv1alpha1.Network {
			GinkgoHelper()
			network := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        vni,
					PeeredIDs: peers,
				},
			}
			Expect(k8sClient.Create(ctx, network)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, network))).To(Succeed())
				Expect(networkReconcile(ctx, *network)).To(Succeed())
			})
			Expect(networkReconcile(ctx, *network)).To(Succeed())
			return network
		}

		createLocalNetwork := func(name string, vni int32, ip netip.Addr, peers ...int32) *metalnetv1alpha1.Network {
			GinkgoHelper()
			network := createNetwork(name, vni, peers...)

			iface := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name + "-interface",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{Name: network.Name},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs:        []metalnetv1alpha1.IP{{Addr: ip}},
				},
			}
			Expect(k8sClient.Create(ctx, iface)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, iface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			})
			Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
			return network
		}

		By("establishing local A1-A2 and declaring a remote-only A3")
		networkA1 := createLocalNetwork("peering-rebind-a1", vniA1, netip.MustParseAddr("10.172.0.1"), vniA2)
		networkA2 := createLocalNetwork("peering-rebind-a2", vniA2, netip.MustParseAddr("10.172.0.2"), vniA1)
		networkA3 := createNetwork("peering-rebind-a3", vniA3, vniA1)
		for _, network := range []*metalnetv1alpha1.Network{networkA1, networkA2, networkA3} {
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		}

		announce := func(vni int32, prefix netip.Prefix) metalbond.Destination {
			GinkgoHelper()
			destination := metalbond.Destination{Prefix: prefix}
			hop := metalbond.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     mb.VNI(vni),
				TargetHopType: mbproto.NextHopType_STANDARD,
			}
			Expect(metalbondRouteUtil.AnnounceRoute(ctx, mb.VNI(vni), destination, hop)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				if metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(vni), destination, hop) {
					Expect(metalbondRouteUtil.WithdrawRoute(ctx, mb.VNI(vni), destination, hop)).To(Succeed())
				}
			})
			return destination
		}

		hasImportedRoute := func(lookupVNI, nextHopVNI int32, prefix netip.Prefix) bool {
			GinkgoHelper()
			routes, err := dpdkClient.ListRoutes(ctx, uint32(lookupVNI))
			Expect(err).NotTo(HaveOccurred())
			for _, route := range routes.Items {
				if route.Spec.Prefix != nil && *route.Spec.Prefix == prefix &&
					route.Spec.NextHop != nil && route.Spec.NextHop.VNI == uint32(nextHopVNI) {
					return true
				}
			}
			return false
		}

		expectImportedRoute := func(lookupVNI, nextHopVNI int32, prefix netip.Prefix, wanted bool) {
			GinkgoHelper()
			Eventually(func() bool {
				return hasImportedRoute(lookupVNI, nextHopVNI, prefix)
			}).Should(Equal(wanted), "route %s in VNI %d via VNI %d", prefix, lookupVNI, nextHopVNI)
		}

		prefixA1 := netip.MustParsePrefix("100.66.0.0/24")
		prefixA3 := netip.MustParsePrefix("100.67.0.0/24")
		announce(vniA1, prefixA1)
		announce(vniA3, prefixA3)

		By("confirming the old route is really installed and A3 is not imported yet")
		expectImportedRoute(vniA2, vniA1, prefixA1, true)
		expectImportedRoute(vniA1, vniA3, prefixA3, false)

		By("changing only A1 from A2 to A3")
		base := networkA1.DeepCopy()
		networkA1.Spec.PeeredIDs = []int32{vniA3}
		Expect(k8sClient.Patch(ctx, networkA1, client.MergeFrom(base))).To(Succeed())
		Expect(networkReconcile(ctx, *networkA1)).To(Succeed())

		By("removing A2's old route while converging and preserving A1-A3")
		expectImportedRoute(vniA2, vniA1, prefixA1, false)
		expectImportedRoute(vniA1, vniA3, prefixA3, true)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(networkA2), networkA2)).To(Succeed())
		Expect(networkA2.Status.Peerings).To(ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
			ID: vniA1, State: metalnetv1alpha1.NetworkPeeringStatePending,
		}))
		Expect(metalnetCache.GetPendingPeeredVNIs(uint32(vniA2)).UnsortedList()).To(ConsistOf(uint32(vniA1)))

		By("ensuring A2 reconciliation cannot restore the withdrawn import from Metalbond")
		for range 2 {
			Expect(networkReconcile(ctx, *networkA2)).To(Succeed())
			Expect(networkReconcile(ctx, *networkA3)).To(Succeed())
			Expect(hasImportedRoute(vniA2, vniA1, prefixA1)).To(BeFalse())
			Expect(hasImportedRoute(vniA1, vniA3, prefixA3)).To(BeTrue())
		}

		By("allowing A1 to explicitly restore the A2 peering")
		base = networkA1.DeepCopy()
		networkA1.Spec.PeeredIDs = []int32{vniA3, vniA2}
		Expect(k8sClient.Patch(ctx, networkA1, client.MergeFrom(base))).To(Succeed())
		Expect(networkReconcile(ctx, *networkA1)).To(Succeed())
		Expect(networkReconcile(ctx, *networkA2)).To(Succeed())
		expectImportedRoute(vniA2, vniA1, prefixA1, true)
		expectImportedRoute(vniA1, vniA3, prefixA3, true)

		By("keeping the shared A1 subscription after restoration")
		Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(vniA1))).To(BeTrue())
	})
})
