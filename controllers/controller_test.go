// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"

	. "github.com/ironcore-dev/ironcore/utils/testing"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	dpdkapi "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	dpdkerrors "github.com/ironcore-dev/dpservice/go/dpservice-go/errors"
	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/proto"
	mb "github.com/ironcore-dev/metalbond"
	mbproto "github.com/ironcore-dev/metalbond/pb"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	"github.com/ironcore-dev/metalnet/internal"
	"github.com/ironcore-dev/metalnet/metalbond"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("Network Controller", Label("network"), Ordered, func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)

	Context("When creating a Network", Ordered, func() {
		It("should create successfully", func() {
			network = &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-network",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        111,
					PeeredIDs: []int32{2, 3},
					PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{
						{
							ID:       2,
							Prefixes: []metalnetv1alpha1.IPPrefix{}, // Add desired IPPrefixes here
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, network)).To(Succeed())
			// Ensure it's created
			createdNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "test-network",
			}, createdNetwork)).To(Succeed())

			// Equal() uses reflect.DeepEqual to compare (it compares whole structs recursively)
			Expect(createdNetwork).To(Equal(network))

			vniAvail, err := dpdkClient.GetVni(ctx, 111, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeFalse())
		})

		It("should reconcile successfully", func() {
			// Create and initialize network reconciler
			Expect(networkReconcile(ctx, *network)).To(Succeed())

			// Fetch the updated Network object from k8s
			fetchedNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Name:      network.Name,
				Namespace: network.Namespace,
			}, fetchedNetwork)).To(Succeed())

			Expect(fetchedNetwork.Spec.ID).To(Equal(int32(111)))
		})

		It("should fail when already existing", func() {
			Expect(k8sClient.Create(ctx, network)).ToNot(Succeed())
		})

		It("should update successfully", func() {
			// Update the k8s network object
			patchNetwork := network.DeepCopy()
			patchNetwork.Spec.PeeredIDs = []int32{4, 5}
			Expect(k8sClient.Patch(ctx, patchNetwork, client.MergeFrom(network))).To(Succeed())

			Expect(networkReconcile(ctx, *network)).To(Succeed())

			// Fetch updated k8s network object
			updatedNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Name:      network.Name,
				Namespace: network.Namespace,
			}, updatedNetwork)).To(Succeed())

			Expect(updatedNetwork.Spec.PeeredIDs).To(Equal([]int32{4, 5}))
		})
		It("should reconcile peering status and routes when both VNIs are local", func() {
			By("creating a network")
			network = &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-network",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        111,
					PeeredIDs: []int32{112},
					PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{{
						ID: 112,
						Prefixes: []metalnetv1alpha1.IPPrefix{{
							Prefix: netip.MustParsePrefix("10.0.0.0/24"),
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, network)).To(Succeed())

			By("ensuring network is created")
			Eventually(Get(network)).Should(Succeed())

			Expect(networkReconcile(ctx, *network)).To(Succeed())

			By("defining NetworkInterface object to use created network")
			networkInterface := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-network-interface",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{
						Name: network.Name,
					},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs: []metalnetv1alpha1.IP{
						{
							Addr: netip.MustParseAddr("10.0.0.3"),
						},
					},
					Hostname: &testHost,
				},
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, networkInterface)).To(Succeed())

			Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

			Eventually(Get(networkInterface)).Should(Succeed())
			By("inspecting the created network interface state")
			Expect(networkInterface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

			By("fetching the VNI object from dpservice")
			vniAvail, err := dpdkClient.GetVni(ctx, 111, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeTrue())

			By("creating second network to use in peering")
			network2 := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-network2",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        112,
					PeeredIDs: []int32{network.Spec.ID},
				},
			}
			Expect(k8sClient.Create(ctx, network2)).To(Succeed())

			By("ensuring network is created")
			Eventually(Get(network2)).Should(Succeed())
			// Create and initialize network reconciler
			Expect(networkReconcile(ctx, *network2)).To(Succeed())

			By("defining a new NetworkInterface object to use created network")
			networkInterface2 := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-network-interface2",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{
						Name: "test-network2",
					},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs: []metalnetv1alpha1.IP{
						{
							Addr: netip.MustParseAddr("10.0.0.4"),
						},
					},
				},
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, networkInterface2)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, networkInterface)).To(Succeed())
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())
				Expect(k8sClient.Delete(ctx, networkInterface2)).To(Succeed())
				Expect(ifaceReconcile(ctx, *networkInterface2)).To(Succeed())
				Expect(k8sClient.Delete(ctx, network2)).To(Succeed())
				Expect(networkReconcile(ctx, *network2)).To(Succeed())
			})

			Expect(ifaceReconcile(ctx, *networkInterface2)).To(Succeed())
			// Fetch the updated Iface object from k8s
			Eventually(Get(networkInterface2)).Should(Succeed())
			Expect(networkInterface2.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

			By("fetching the VNI object from dpservice")
			vniAvail, err = dpdkClient.GetVni(ctx, 112, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeTrue())

			Expect(networkReconcile(ctx, *network)).To(Succeed())
			Expect(networkReconcile(ctx, *network2)).To(Succeed())

			By("validating peering status")
			Eventually(Object(network)).Should(SatisfyAll(
				HaveField("Status.Peerings", ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
					ID:    network2.Spec.ID,
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				}))))

			Eventually(Object(network2)).Should(SatisfyAll(
				HaveField("Status.Peerings", ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
					ID:    network.Spec.ID,
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				}))))

			// Use a distinct prefix and drive received-route callbacks directly.
			// No received-RIB next hop remains to reinstall it after withdrawal.
			dest := mb.Destination{
				IPVersion: mb.IPV4,
				Prefix:    netip.MustParsePrefix("10.0.0.50/32"),
			}
			hop := mb.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     uint32(network2.Spec.ID),
				Type:          mbproto.NextHopType_STANDARD,
			}
			expectRoute := func(vni uint32) {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, vni)
				Expect(err).NotTo(HaveOccurred(), "listing routes in VNI %d", vni)
				Expect(routes.Items).To(ContainElement(SatisfyAll(
					HaveField("Spec.Prefix.String()", dest.Prefix.String()),
					HaveField("Spec.NextHop.VNI", uint32(network2.Spec.ID)),
					HaveField("Spec.NextHop.IP.String()", hop.TargetAddress.String()),
				)), "route in VNI %d", vni)
			}
			expectNoRoute := func(vni uint32) {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, vni)
				Expect(err).NotTo(HaveOccurred(), "listing routes in VNI %d", vni)
				Expect(routes.Items).NotTo(ContainElement(
					HaveField("Spec.Prefix.String()", dest.Prefix.String()),
				), "route in VNI %d", vni)
			}
			DeferCleanup(func() {
				Expect(metalnetMBClient.RemoveRoute(mb.VNI(network2.Spec.ID), dest, hop)).To(Succeed())
			})

			By("installing a STANDARD route in B and importing it into A")
			expectNoRoute(uint32(network.Spec.ID))
			expectNoRoute(uint32(network2.Spec.ID))
			Expect(metalnetMBClient.AddRoute(mb.VNI(network2.Spec.ID), dest, hop)).To(Succeed())
			expectRoute(uint32(network.Spec.ID))
			expectRoute(uint32(network2.Spec.ID))

			By("reconciling networks again without overwriting status or routes")
			Expect(networkReconcile(ctx, *network)).To(Succeed())
			Expect(networkReconcile(ctx, *network2)).To(Succeed())
			expectRoute(uint32(network.Spec.ID))
			expectRoute(uint32(network2.Spec.ID))

			By("validating peering status again")
			Eventually(Object(network)).Should(SatisfyAll(
				HaveField("Status.Peerings", ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
					ID:    network2.Spec.ID,
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				}))))

			Eventually(Object(network2)).Should(SatisfyAll(
				HaveField("Status.Peerings", ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
					ID:    network.Spec.ID,
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				}))))

			By("withdrawing the source route from B while the peerings still exist")
			Expect(metalnetMBClient.RemoveRoute(mb.VNI(network2.Spec.ID), dest, hop)).To(Succeed())
			expectNoRoute(uint32(network.Spec.ID))
			expectNoRoute(uint32(network2.Spec.ID))

			By("reinstalling the route before removing the peerings")
			Expect(metalnetMBClient.AddRoute(mb.VNI(network2.Spec.ID), dest, hop)).To(Succeed())
			expectRoute(uint32(network.Spec.ID))
			expectRoute(uint32(network2.Spec.ID))

			By("Removing peeredIDs")
			// Update the k8s network object
			baseNetwork := network.DeepCopy()
			network.Spec.PeeredIDs = []int32{}
			Expect(k8sClient.Patch(ctx, network, client.MergeFrom(baseNetwork))).To(Succeed())

			// Update the k8s network object
			baseNetwork2 := network2.DeepCopy()
			network2.Spec.PeeredIDs = []int32{}
			Expect(k8sClient.Patch(ctx, network2, client.MergeFrom(baseNetwork2))).To(Succeed())

			Expect(networkReconcile(ctx, *network)).To(Succeed())
			Expect(networkReconcile(ctx, *network2)).To(Succeed())

			By("Verifying peering information removed from status")
			Eventually(Object(network)).Should(SatisfyAll(
				HaveField("Status.Peerings", BeEmpty())))

			Eventually(Object(network2)).Should(SatisfyAll(
				HaveField("Status.Peerings", BeEmpty())))

			By("removing A's imported route while preserving B's own route and subscription")
			expectNoRoute(uint32(network.Spec.ID))
			expectRoute(uint32(network2.Spec.ID))
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(network2.Spec.ID))).To(BeTrue())
			for _, vni := range []uint32{uint32(network.Spec.ID), uint32(network2.Spec.ID)} {
				vniAvail, err := dpdkClient.GetVni(ctx, vni, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue(), "VNI %d must retain its local interface", vni)
			}
		})

		It("should not error when the local VNI has no dpdk route table yet", func() {
			// HandlePeeringRoutes receives UPDATEs announced on the PEER vni
			// and reverse-looks up which local vnis declared a peering with
			// it. For each such local vni, it gates on GetVni(localVNI).InUse
			// and silently skips when the local vni's dpdk route table is
			// not yet allocated (no local interface). Driving this path
			// directly must short-circuit cleanly without surfacing an error.

			const localVNI uint32 = 900
			const peerVNI mb.VNI = 901

			By("confirming the local VNI has no dpdk table")
			vniAvail, err := dpdkClient.GetVni(ctx, localVNI, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeFalse())

			By("seeding the cache: local 900 peers with 901")
			Expect(metalnetCache.AddVniToPeerVnis(localVNI, uint32(peerVNI))).To(Succeed())
			DeferCleanup(func() {
				Expect(metalnetCache.RemoveVniFromPeerVnis(localVNI, uint32(peerVNI))).To(Succeed())
			})

			By("simulating a peered-route UPDATE on the peer vni before any local interface exists")
			dest := mb.Destination{
				IPVersion: mb.IPV4,
				Prefix:    netip.MustParsePrefix("10.99.0.0/24"),
			}
			hop := mb.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     uint32(peerVNI),
				Type:          mbproto.NextHopType_STANDARD,
			}
			Expect(metalnetMBClient.HandlePeeringRoutes(peerVNI, dest, hop, true)).To(Succeed())

			By("re-asserting the local VNI is still not materialized in dpdk")
			vniAvail, err = dpdkClient.GetVni(ctx, localVNI, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeFalse())
		})

		It("should reconcile the route lifecycle for a remote-only peer", func() {
			const localVNI int32 = 920
			const peerVNI uint32 = 921

			expectVniInUse := func(vni uint32, inUse bool) {
				GinkgoHelper()
				vniAvail, err := dpdkClient.GetVni(ctx, vni, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred(), "getting VNI %d", vni)
				Expect(vniAvail.Spec.InUse).To(Equal(inUse), "availability of VNI %d", vni)
			}

			By("confirming neither VNI has a local interface yet")
			expectVniInUse(uint32(localVNI), false)
			expectVniInUse(peerVNI, false)

			By("creating the local network with a declared (remote) peering")
			localNet := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-local",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        localVNI,
					PeeredIDs: []int32{int32(peerVNI)},
				},
			}
			Expect(k8sClient.Create(ctx, localNet)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, localNet)).To(Succeed())
				Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			})
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())

			By("creating an interface in the local network so dpdk allocates the VNI table")
			iface := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-local-iface",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{Name: localNet.Name},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs: []metalnetv1alpha1.IP{
						{Addr: netip.MustParseAddr("10.0.9.1")},
					},
				},
			}
			Expect(k8sClient.Create(ctx, iface)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, iface)).To(Succeed())
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			})
			Expect(ifaceReconcile(ctx, *iface)).To(Succeed())

			By("confirming A is available while B remains remote-only")
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, false)

			By("establishing the peering through network reconciliation, without seeding the cache")
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			peers, ok := metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(ok).To(BeTrue())
			Expect(peers.UnsortedList()).To(ConsistOf(peerVNI))
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
			expectPeeringReady := func() {
				GinkgoHelper()
				Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
					metalnetv1alpha1.NetworkPeeringStatus{
						ID:    int32(peerVNI),
						State: metalnetv1alpha1.NetworkPeeringStateReady,
					},
				)))
			}
			expectPeeringReady()

			// Drive the full received-route callbacks, including the own-VNI
			// path for absent B. This does not seed metalbond's received RIB
			// or exercise wire delivery or alternate-hop recovery.
			peerPrefix := netip.MustParsePrefix("10.99.9.1/32")
			dest := mb.Destination{
				IPVersion: mb.IPV4,
				Prefix:    peerPrefix,
			}
			hop := mb.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     peerVNI,
				Type:          mbproto.NextHopType_STANDARD,
			}
			expectRoute := func() {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, uint32(localVNI))
				Expect(err).NotTo(HaveOccurred())
				Expect(routes.Items).To(ContainElement(SatisfyAll(
					HaveField("Spec.Prefix.String()", peerPrefix.String()),
					HaveField("Spec.NextHop.VNI", peerVNI),
					HaveField("Spec.NextHop.IP.String()", hop.TargetAddress.String()),
				)))
			}
			expectNoRoute := func() {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, uint32(localVNI))
				Expect(err).NotTo(HaveOccurred())
				Expect(routes.Items).NotTo(ContainElement(
					HaveField("Spec.Prefix.String()", peerPrefix.String()),
				))
			}
			DeferCleanup(func() {
				Expect(metalnetMBClient.RemoveRoute(mb.VNI(peerVNI), dest, hop)).To(Succeed())
			})

			By("adding a STANDARD route from remote-only B through the full callback")
			expectNoRoute()
			Expect(metalnetMBClient.AddRoute(mb.VNI(peerVNI), dest, hop)).To(Succeed())
			expectRoute()
			expectVniInUse(peerVNI, false)

			By("preserving the imported route and Ready status on unchanged reconciliation")
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			expectRoute()
			expectPeeringReady()

			By("withdrawing the route through the full callback while B remains unavailable")
			Expect(metalnetMBClient.RemoveRoute(mb.VNI(peerVNI), dest, hop)).To(Succeed())
			expectNoRoute()
			expectVniInUse(peerVNI, false)

			By("reinstalling the route before removing the peering")
			Expect(metalnetMBClient.AddRoute(mb.VNI(peerVNI), dest, hop)).To(Succeed())
			expectRoute()
			base := localNet.DeepCopy()
			localNet.Spec.PeeredIDs = nil
			Expect(k8sClient.Patch(ctx, localNet, client.MergeFrom(base))).To(Succeed())
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())

			By("releasing the last import and remote subscription without removing A's interface")
			expectNoRoute()
			peers, _ = metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers).To(BeEmpty())
			Expect(metalnetCache.GetPendingPeeredVNIs(uint32(localVNI))).To(BeEmpty())
			Expect(metalnetCache.IsVniPeered(peerVNI)).To(BeFalse())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeFalse())
			Eventually(Object(localNet)).Should(HaveField("Status.Peerings", BeEmpty()))
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, false)
		})

		It("should replay a stored peer route when the first local interface appears", func() {
			const localVNI int32 = 927
			const peerVNI uint32 = 928
			dest := metalbond.Destination{Prefix: netip.MustParsePrefix("10.99.13.1/32")}
			hop := metalbond.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     mb.VNI(peerVNI),
				TargetHopType: mbproto.NextHopType_STANDARD,
			}
			expectVniInUse := func(vni uint32, inUse bool) {
				GinkgoHelper()
				vniAvail, err := dpdkClient.GetVni(ctx, vni, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred(), "getting VNI %d", vni)
				Expect(vniAvail.Spec.InUse).To(Equal(inUse), "availability of VNI %d", vni)
			}

			By("creating A with a desired remote peer B but no local interface")
			expectVniInUse(uint32(localVNI), false)
			expectVniInUse(peerVNI, false)
			localNet := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-first-interface-replay",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        localVNI,
					PeeredIDs: []int32{int32(peerVNI)},
				},
			}
			Expect(k8sClient.Create(ctx, localNet)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, localNet)).To(Succeed())
				Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			})
			trackedRoutes := &replayTrackingRouteUtil{RouteUtil: metalbondRouteUtil}
			Expect(networkReconcileWithRouteUtil(ctx, *localNet, trackedRoutes)).To(Succeed())

			By("storing B's route in metalbond before A has a route table")
			// In production, B's VM route would originate on another host and
			// already exist on the metalbond server before A subscribes.
			// Simulate that pre-existing route data without a second publisher
			// by seeding this test client's announcement store. B has no local
			// interface: this is a fixture, not a real locally originated route.
			// GetRoutesForVni replays both announced and received routes, so
			// this exercises reconciliation/import when A's interface appears.
			// It does not test the server's initial subscription delivery over
			// the wire.
			DeferCleanup(func(ctx SpecContext) {
				if metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(peerVNI), dest, hop) {
					Expect(metalbondRouteUtil.WithdrawRoute(ctx, mb.VNI(peerVNI), dest, hop)).To(Succeed())
				}
			})
			Expect(metalbondRouteUtil.AnnounceRoute(ctx, mb.VNI(peerVNI), dest, hop)).To(Succeed())
			Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(peerVNI), dest, hop)).To(BeTrue())

			By("deferring peering setup and replay while A remains unavailable")
			Expect(networkReconcileWithRouteUtil(ctx, *localNet, trackedRoutes)).To(Succeed())
			Expect(trackedRoutes.replayedVnis).To(BeEmpty())
			peers, _ := metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers).To(BeEmpty())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeFalse())
			expectVniInUse(uint32(localVNI), false)
			expectVniInUse(peerVNI, false)

			By("creating A's first local interface without re-announcing B's route")
			iface := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-first-interface",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{Name: localNet.Name},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs: []metalnetv1alpha1.IP{
						{Addr: netip.MustParseAddr("10.0.13.1")},
					},
				},
			}
			Expect(k8sClient.Create(ctx, iface)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, iface)).To(Succeed())
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			})
			Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, false)
			routes, err := dpdkClient.ListRoutes(ctx, uint32(localVNI))
			Expect(err).NotTo(HaveOccurred())
			Expect(routes.Items).NotTo(ContainElement(
				HaveField("Spec.Prefix.String()", dest.Prefix.String()),
			))

			By("replaying the previously stored route through network reconciliation")
			// Do not call AddRoute or AnnounceRoute again: reconciliation must
			// import the route stored before the interface existed.
			Expect(networkReconcileWithRouteUtil(ctx, *localNet, trackedRoutes)).To(Succeed())
			Expect(trackedRoutes.replayedVnis).To(ConsistOf(mb.VNI(localVNI), mb.VNI(peerVNI)))
			routes, err = dpdkClient.ListRoutes(ctx, uint32(localVNI))
			Expect(err).NotTo(HaveOccurred())
			Expect(routes.Items).To(ContainElement(SatisfyAll(
				HaveField("Spec.Prefix.String()", dest.Prefix.String()),
				HaveField("Spec.NextHop.VNI", peerVNI),
				HaveField("Spec.NextHop.IP.String()", hop.TargetAddress.String()),
			)))
			peers, _ = metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers.UnsortedList()).To(ConsistOf(peerVNI))
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
			Expect(metalnetCache.GetPendingPeeredVNIs(uint32(localVNI))).To(BeEmpty())
			Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
				metalnetv1alpha1.NetworkPeeringStatus{
					ID:    int32(peerVNI),
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				},
			)))
			expectVniInUse(peerVNI, false)
		})

		It("should retry an errored peering without a spec-cache difference", func() {
			const localVNI int32 = 922
			const peerVNI uint32 = 923
			peerPrefix := netip.MustParsePrefix("10.99.10.0/24")

			By("creating the local network and an interface to allocate its route table")
			localNet := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-retry",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        localVNI,
					PeeredIDs: []int32{int32(peerVNI)},
				},
			}
			Expect(k8sClient.Create(ctx, localNet)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, localNet)).To(Succeed())
				Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			})

			iface := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "peering-retry-iface",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef: corev1.LocalObjectReference{Name: localNet.Name},
					NodeName:   &testNode,
					IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
					IPs: []metalnetv1alpha1.IP{
						{Addr: netip.MustParseAddr("10.0.10.1")},
					},
				},
			}
			Expect(k8sClient.Create(ctx, iface)).To(Succeed())
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, iface)).To(Succeed())
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
			})

			// This successful reconcile establishes A→B in both spec and cache.
			// The next reconcile deliberately applies an unchanged spec.
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())

			By("announcing a remote prefix, then deleting its imported local route")
			hop := metalbond.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     mb.VNI(peerVNI),
				TargetHopType: mbproto.NextHopType_STANDARD,
			}
			Expect(metalbondRouteUtil.AnnounceRoute(ctx, mb.VNI(peerVNI), metalbond.Destination{Prefix: peerPrefix}, hop)).To(Succeed())
			DeferCleanup(func() {
				Expect(metalbondRouteUtil.WithdrawRoute(ctx, mb.VNI(peerVNI), metalbond.Destination{Prefix: peerPrefix}, hop)).To(Succeed())
			})
			_, err := dpdkClient.DeleteRoute(ctx, uint32(localVNI), &peerPrefix)
			Expect(err).NotTo(HaveOccurred())

			By("explicitly marking the desired peering as errored")
			// This injects the failed state; the preceding DeleteRoute removes
			// the dataplane state which a successful retry must restore.
			statusBase := localNet.DeepCopy()
			localNet.Status.Peerings = []metalnetv1alpha1.NetworkPeeringStatus{{
				ID:    localNet.Spec.PeeredIDs[0],
				State: metalnetv1alpha1.NetworkPeeringStateError,
			}}
			Expect(k8sClient.Status().Patch(ctx, localNet, client.MergeFrom(statusBase))).To(Succeed())

			By("reconciling the unchanged spec and observing the retry")
			trackedRoutes := &replayTrackingRouteUtil{RouteUtil: metalbondRouteUtil}
			Expect(networkReconcileWithRouteUtil(ctx, *localNet, trackedRoutes)).To(Succeed())
			Expect(trackedRoutes.replayedVnis).To(ConsistOf(mb.VNI(localVNI), mb.VNI(peerVNI)))

			routes, err := dpdkClient.ListRoutes(ctx, uint32(localVNI))
			Expect(err).NotTo(HaveOccurred())
			Expect(routes.Items).To(ContainElement(SatisfyAll(
				HaveField("Spec.Prefix.String()", peerPrefix.String()),
				HaveField("Spec.NextHop.VNI", peerVNI),
			)))

			updatedNet := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(localNet), updatedNet)).To(Succeed())
			Expect(updatedNet.Status.Peerings).To(ConsistOf(metalnetv1alpha1.NetworkPeeringStatus{
				ID:    localNet.Spec.PeeredIDs[0],
				State: metalnetv1alpha1.NetworkPeeringStateReady,
			}))
		})

		It("should keep a peer subscribed after its last local interface is deleted", func() {
			const localVNI int32 = 929
			const peerVNI uint32 = 930

			createLocalNetwork := func(name string, vni int32, ip netip.Addr, peeredIDs ...int32) (*metalnetv1alpha1.Network, *metalnetv1alpha1.NetworkInterface) {
				GinkgoHelper()
				net := &metalnetv1alpha1.Network{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkSpec{
						ID:        vni,
						PeeredIDs: peeredIDs,
					},
				}
				Expect(k8sClient.Create(ctx, net)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) {
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, net))).To(Succeed())
					Expect(networkReconcile(ctx, *net)).To(Succeed())
				})

				iface := &metalnetv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name + "-iface",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkInterfaceSpec{
						NetworkRef: corev1.LocalObjectReference{Name: net.Name},
						NodeName:   &testNode,
						IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
						IPs: []metalnetv1alpha1.IP{
							{Addr: ip},
						},
					},
				}
				Expect(k8sClient.Create(ctx, iface)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) {
					// B's interface is explicitly deleted during the test.
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, iface))).To(Succeed())
					Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
				})
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
				Expect(networkReconcile(ctx, *net)).To(Succeed())
				return net, iface
			}
			expectVniInUse := func(vni uint32, inUse bool) {
				GinkgoHelper()
				vniAvail, err := dpdkClient.GetVni(ctx, vni, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred(), "getting VNI %d", vni)
				Expect(vniAvail.Spec.InUse).To(Equal(inUse), "availability of VNI %d", vni)
			}

			By("establishing A to B peering with one local interface in each VNI")
			peerNet, peerIface := createLocalNetwork("peering-last-interface-b", int32(peerVNI), netip.MustParseAddr("10.0.14.2"))
			localNet, _ := createLocalNetwork("peering-last-interface-a", localVNI, netip.MustParseAddr("10.0.14.1"), int32(peerVNI))
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, true)
			peers, _ := metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers.UnsortedList()).To(ConsistOf(peerVNI))
			Expect(metalnetCache.IsVniPeered(peerVNI)).To(BeTrue())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
			Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
				metalnetv1alpha1.NetworkPeeringStatus{
					ID:    int32(peerVNI),
					State: metalnetv1alpha1.NetworkPeeringStateReady,
				},
			)))

			By("deleting only B's last interface, keeping both networks and A's peering")
			Expect(k8sClient.Delete(ctx, peerIface)).To(Succeed())
			Expect(ifaceReconcile(ctx, *peerIface)).To(Succeed())
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, false)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(peerNet), peerNet)).To(Succeed())
			Expect(peerNet.DeletionTimestamp.IsZero()).To(BeTrue())

			By("reconciling B without dropping the subscription needed by A")
			Expect(networkReconcile(ctx, *peerNet)).To(Succeed())
			// Check before reconciling A again, so A cannot repair an
			// erroneous unsubscription caused by B losing its interface.
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
			Expect(metalnetCache.IsVniPeered(peerVNI)).To(BeTrue())
			peers, _ = metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers.UnsortedList()).To(ConsistOf(peerVNI))
			Eventually(Object(localNet)).Should(HaveField("Spec.PeeredIDs", ConsistOf(int32(peerVNI))))

			By("releasing B's subscription after its last importer is removed")
			base := localNet.DeepCopy()
			localNet.Spec.PeeredIDs = nil
			Expect(k8sClient.Patch(ctx, localNet, client.MergeFrom(base))).To(Succeed())
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())
			Expect(metalnetCache.IsVniPeered(peerVNI)).To(BeFalse())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeFalse())
			peers, _ = metalnetCache.GetPeerVnis(uint32(localVNI))
			Expect(peers).To(BeEmpty())
			Eventually(Object(localNet)).Should(HaveField("Status.Peerings", BeEmpty()))
			expectVniInUse(uint32(localVNI), true)
			expectVniInUse(peerVNI, false)
		})

		It("should preserve mixed local and remote imports when an importer loses its interface", func() {
			const vniA int32 = 931
			const vniB int32 = 932
			const vniC int32 = 933
			prefixA := netip.MustParsePrefix("10.0.15.1/32")
			prefixB := netip.MustParsePrefix("10.99.15.1/32")
			prefixC := netip.MustParsePrefix("10.0.15.3/32")

			createLocalNetwork := func(name string, vni int32, ip netip.Addr, peeredIDs ...int32) (*metalnetv1alpha1.Network, *metalnetv1alpha1.NetworkInterface, netip.Addr) {
				GinkgoHelper()
				net := &metalnetv1alpha1.Network{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkSpec{
						ID:        vni,
						PeeredIDs: peeredIDs,
					},
				}
				Expect(k8sClient.Create(ctx, net)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) {
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, net))).To(Succeed())
					Expect(networkReconcile(ctx, *net)).To(Succeed())
				})
				iface := &metalnetv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name + "-iface",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkInterfaceSpec{
						NetworkRef: corev1.LocalObjectReference{Name: net.Name},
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
				Expect(networkReconcile(ctx, *net)).To(Succeed())
				dpdkIface, err := dpdkClient.GetInterface(ctx, string(iface.UID))
				Expect(err).NotTo(HaveOccurred())
				Expect(dpdkIface.Spec.UnderlayRoute).NotTo(BeNil())
				return net, iface, *dpdkIface.Spec.UnderlayRoute
			}
			expectVniInUse := func(vni int32, inUse bool) {
				GinkgoHelper()
				vniAvail, err := dpdkClient.GetVni(ctx, uint32(vni), uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred(), "getting VNI %d", vni)
				Expect(vniAvail.Spec.InUse).To(Equal(inUse), "availability of VNI %d", vni)
			}
			expectRoute := func(vni int32, prefix netip.Prefix, sourceVNI int32, nextHop netip.Addr) {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, uint32(vni))
				Expect(err).NotTo(HaveOccurred())
				Expect(routes.Items).To(ContainElement(SatisfyAll(
					HaveField("Spec.Prefix.String()", prefix.String()),
					HaveField("Spec.NextHop.VNI", uint32(sourceVNI)),
					HaveField("Spec.NextHop.IP.String()", nextHop.String()),
				)), "route in VNI %d", vni)
			}
			expectNoRoute := func(vni int32, prefix netip.Prefix) {
				GinkgoHelper()
				routes, err := dpdkClient.ListRoutes(ctx, uint32(vni))
				Expect(err).NotTo(HaveOccurred())
				Expect(routes.Items).NotTo(ContainElement(
					HaveField("Spec.Prefix.String()", prefix.String()),
				), "route in VNI %d", vni)
			}
			expectReadyPeerings := func(net *metalnetv1alpha1.Network, peerIDs ...int32) {
				GinkgoHelper()
				expectedPeers := make([]uint32, 0, len(peerIDs))
				expectedStatus := make([]metalnetv1alpha1.NetworkPeeringStatus, 0, len(peerIDs))
				for _, peerID := range peerIDs {
					expectedPeers = append(expectedPeers, uint32(peerID))
					expectedStatus = append(expectedStatus, metalnetv1alpha1.NetworkPeeringStatus{
						ID: peerID, State: metalnetv1alpha1.NetworkPeeringStateReady,
					})
				}
				peers, _ := metalnetCache.GetPeerVnis(uint32(net.Spec.ID))
				Expect(peers.UnsortedList()).To(ConsistOf(expectedPeers))
				Expect(metalnetCache.GetPendingPeeredVNIs(uint32(net.Spec.ID))).To(BeEmpty())
				Eventually(Object(net)).Should(HaveField("Status.Peerings", ConsistOf(expectedStatus)))
			}
			expectSubscriptions := func() {
				GinkgoHelper()
				for _, vni := range []int32{vniA, vniB, vniC} {
					Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(vni))).To(BeTrue(), "subscription to VNI %d", vni)
				}
			}

			By("establishing A to B with only A locally available")
			netA, ifaceA, hopA := createLocalNetwork("peering-mixed-a", vniA, prefixA.Addr(), vniB)
			expectVniInUse(vniA, true)
			expectVniInUse(vniB, false)
			expectVniInUse(vniC, false)
			expectReadyPeerings(netA, vniB)
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(vniB))).To(BeTrue())

			By("importing B's existing VM route into A")
			// B has no local interface. As in the first-interface replay test,
			// use a synthetic announcement-store fixture for remote route data,
			// not a real local B VM or a second publisher over the wire.
			destB := metalbond.Destination{Prefix: prefixB}
			hopB := metalbond.NextHop{
				TargetAddress: netip.MustParseAddr("::1"),
				TargetVNI:     mb.VNI(vniB),
				TargetHopType: mbproto.NextHopType_STANDARD,
			}
			DeferCleanup(func(ctx SpecContext) {
				if metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(vniB), destB, hopB) {
					Expect(metalbondRouteUtil.WithdrawRoute(ctx, mb.VNI(vniB), destB, hopB)).To(Succeed())
				}
			})
			Expect(metalbondRouteUtil.AnnounceRoute(ctx, mb.VNI(vniB), destB, hopB)).To(Succeed())
			expectRoute(vniA, prefixB, vniB, hopB.TargetAddress)
			expectVniInUse(vniB, false)

			By("adding local C with explicit imports from both A and B")
			// Peerings are directional, not transitive: C must declare B too.
			netC, ifaceC, hopC := createLocalNetwork("peering-mixed-c", vniC, prefixC.Addr(), vniA, vniB)
			expectRoute(vniC, prefixA, vniA, hopA)
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)
			expectNoRoute(vniA, prefixC)

			By("extending A's peers to B and C without re-announcing B's route")
			base := netA.DeepCopy()
			netA.Spec.PeeredIDs = []int32{vniB, vniC}
			Expect(k8sClient.Patch(ctx, netA, client.MergeFrom(base))).To(Succeed())
			Expect(networkReconcile(ctx, *netA)).To(Succeed())
			expectRoute(vniA, prefixB, vniB, hopB.TargetAddress)
			expectRoute(vniA, prefixC, vniC, hopC)
			expectRoute(vniC, prefixA, vniA, hopA)
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)
			expectReadyPeerings(netA, vniB, vniC)
			expectReadyPeerings(netC, vniA, vniB)
			Expect(metalnetCache.GetPeeringVnis(uint32(vniB)).UnsortedList()).To(ConsistOf(uint32(vniA), uint32(vniC)))
			expectSubscriptions()
			expectVniInUse(vniA, true)
			expectVniInUse(vniB, false)
			expectVniInUse(vniC, true)

			By("deleting A's last interface while keeping the peering specifications")
			Expect(k8sClient.Delete(ctx, ifaceA)).To(Succeed())
			Expect(ifaceReconcile(ctx, *ifaceA)).To(Succeed())
			expectVniInUse(vniA, false)
			expectVniInUse(vniB, false)
			expectVniInUse(vniC, true)
			expectNoRoute(vniC, prefixA)
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)

			By("purging A's outgoing imports without disrupting C's imports or subscriptions")
			Expect(networkReconcile(ctx, *netA)).To(Succeed())
			peersA, _ := metalnetCache.GetPeerVnis(uint32(vniA))
			Expect(peersA).To(BeEmpty())
			Expect(metalnetCache.GetPendingPeeredVNIs(uint32(vniA)).UnsortedList()).To(ConsistOf(uint32(vniB), uint32(vniC)))
			// A must not retain Ready statuses for its purged peerings.
			Eventually(Object(netA)).Should(HaveField("Status.Peerings", BeEmpty()))
			Expect(metalnetCache.GetPeeringVnis(uint32(vniB)).UnsortedList()).To(ConsistOf(uint32(vniC)))
			// Check before reconciling C, so it cannot repair a lost subscription.
			expectSubscriptions()
			expectReadyPeerings(netC, vniA, vniB)
			expectNoRoute(vniC, prefixA)
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)

			By("preserving C's remaining remote import on subsequent reconciliation")
			Expect(networkReconcile(ctx, *netC)).To(Succeed())
			expectReadyPeerings(netC, vniA, vniB)
			expectNoRoute(vniC, prefixA)
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)
			expectSubscriptions()
			expectVniInUse(vniA, false)
			expectVniInUse(vniB, false)
			expectVniInUse(vniC, true)
			remainingIface, err := dpdkClient.GetInterface(ctx, string(ifaceC.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(remainingIface.Spec.VNI).To(Equal(uint32(vniC)))
			Expect(remainingIface.Spec.IPv4).NotTo(BeNil())
			Expect(*remainingIface.Spec.IPv4).To(Equal(prefixC.Addr()))

			By("removing A's remote peering while C still imports B")
			base = netA.DeepCopy()
			netA.Spec.PeeredIDs = []int32{vniC}
			Expect(k8sClient.Patch(ctx, netA, client.MergeFrom(base))).To(Succeed())
			Expect(networkReconcile(ctx, *netA)).To(Succeed())
			Expect(metalnetCache.GetPendingPeeredVNIs(uint32(vniA)).UnsortedList()).To(ConsistOf(uint32(vniC)))
			Expect(metalnetCache.IsVniPeered(uint32(vniB))).To(BeTrue())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(vniB))).To(BeTrue())
			expectRoute(vniC, prefixB, vniB, hopB.TargetAddress)
		})

		It("should preserve a remote subscription until its last local peering is removed", func() {
			const remoteVNI uint32 = 926

			createLocalPeering := func(name string, localVNI int32, ip netip.Addr) *metalnetv1alpha1.Network {
				GinkgoHelper()
				localNet := &metalnetv1alpha1.Network{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkSpec{
						ID:        localVNI,
						PeeredIDs: []int32{int32(remoteVNI)},
					},
				}
				Expect(k8sClient.Create(ctx, localNet)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) {
					Expect(k8sClient.Delete(ctx, localNet)).To(Succeed())
					Expect(networkReconcile(ctx, *localNet)).To(Succeed())
				})

				iface := &metalnetv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name + "-iface",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkInterfaceSpec{
						NetworkRef: corev1.LocalObjectReference{Name: localNet.Name},
						NodeName:   &testNode,
						IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
						IPs: []metalnetv1alpha1.IP{
							{Addr: ip},
						},
					},
				}
				Expect(k8sClient.Create(ctx, iface)).To(Succeed())
				Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) {
					Expect(k8sClient.Delete(ctx, iface)).To(Succeed())
					Expect(ifaceReconcile(ctx, *iface)).To(Succeed())
				})
				Expect(networkReconcile(ctx, *localNet)).To(Succeed())
				return localNet
			}

			By("establishing two local VNIs that import the same remote VNI")
			localA := createLocalPeering("peering-shared-a", 924, netip.MustParseAddr("10.0.11.1"))
			localC := createLocalPeering("peering-shared-c", 925, netip.MustParseAddr("10.0.12.1"))
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(remoteVNI))).To(BeTrue())

			removePeers := func(network *metalnetv1alpha1.Network) {
				GinkgoHelper()
				base := network.DeepCopy()
				network.Spec.PeeredIDs = nil
				Expect(k8sClient.Patch(ctx, network, client.MergeFrom(base))).To(Succeed())
				Expect(networkReconcile(ctx, *network)).To(Succeed())
			}

			By("keeping the remote subscription while the other local VNI still imports it")
			removePeers(localC)
			Expect(metalnetCache.IsVniPeered(remoteVNI)).To(BeTrue())
			peers, _ := metalnetCache.GetPeerVnis(uint32(localA.Spec.ID))
			Expect(peers.Has(remoteVNI)).To(BeTrue())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(remoteVNI))).To(BeTrue())

			By("unsubscribing when the last local importer is removed")
			removePeers(localA)
			Expect(metalnetCache.IsVniPeered(remoteVNI)).To(BeFalse())
			Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(remoteVNI))).To(BeFalse())
		})
	})

	Context("When deleting a Network", Ordered, func() {
		It("should delete successfully", func() {
			// Delete the Network object
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())

			// Ensure it's deleted
			deletedNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "test-network",
			}, deletedNetwork)).ToNot(Succeed())
		})

		It("should reconcile successfully after delete", func() {
			// Create and initialize network reconciler
			Expect(networkReconcile(ctx, *network)).To(Succeed())

			// Fetch the updated Network object from k8s
			fetchedNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Name:      network.Name,
				Namespace: network.Namespace,
			}, fetchedNetwork)).ToNot(Succeed())

			vniAvail, err := dpdkClient.GetVni(ctx, 111, uint8(dpdk.VniType_VNI_IPV4))
			Expect(err).NotTo(HaveOccurred())
			Expect(vniAvail.Spec.InUse).To(BeFalse())
		})
	})

})

var _ = Describe("Network Interface and LoadBalancer Controller", func() {
	var (
		loadBalancer     *metalnetv1alpha1.LoadBalancer
		networkInterface *metalnetv1alpha1.NetworkInterface
	)
	ctx := SetupContext()
	ns := SetupTest(ctx)

	// Creates the k8s network object and runs the reconcile loop before spec
	// OncePerOrdered decorator will run this only once per Ordered spec and not before every It spec
	BeforeEach(OncePerOrdered, func() {
		network = &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-network",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{
				ID:        123,
				PeeredIDs: []int32{2, 3},
				PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{
					{
						ID:       2,
						Prefixes: []metalnetv1alpha1.IPPrefix{}, // Add desired IPPrefixes here
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())

		Expect(networkReconcile(ctx, *network)).To(Succeed())

		// Deletes the k8s network object after spec is completed
		DeferCleanup(func(ctx SpecContext) {
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		})
	})

	Context("NetworkInterface", Label("interface"), Ordered, func() {
		When("creating a NetworkInterface", func() {
			It("should create successfully", func() {
				var totalRate uint64 = 1000
				var publicRate uint64 = 500
				// Define a new NetworkInterface object
				networkInterface = &metalnetv1alpha1.NetworkInterface{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-network-interface",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.NetworkInterfaceSpec{
						NetworkRef: corev1.LocalObjectReference{
							Name: "test-network",
						},
						NodeName:   &testNode,
						IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
						IPs: []metalnetv1alpha1.IP{
							{
								Addr: netip.MustParseAddr("10.0.0.1"),
							},
							{
								Addr: netip.MustParseAddr("fd00::1"),
							},
						},
						MeteringRate: &metalnetv1alpha1.MeteringParameters{
							TotalRate:  &totalRate,
							PublicRate: &publicRate,
						},
					},
				}

				// Create the NetworkInterface k8s object
				Expect(k8sClient.Create(ctx, networkInterface)).To(Succeed())

				// Ensure it's created
				createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      "test-network-interface",
				}, createdNetworkInterface)).To(Succeed())

				Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("test-network"))
				Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))
				Expect(createdNetworkInterface.Spec.IPs[1].Addr.String()).To(Equal("fd00::1"))
				Expect(*createdNetworkInterface.Spec.MeteringRate.TotalRate).To(Equal(totalRate)) //MeteringRarameters cannot take actual effect, but it should be in the spec
				Expect(*createdNetworkInterface.Spec.MeteringRate.PublicRate).To(Equal(publicRate))

				// It should not yet be created in dpservice
				iface, err := dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).To(HaveOccurred())
				Expect(iface.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))
			})

			It("should fail when already existing", func() {
				Expect(k8sClient.Create(ctx, networkInterface)).ToNot(Succeed())
			})

			It("should reconcile successfully", func() {
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// reconcile network again due to the existence of new interface
				Expect(networkReconcile(ctx, *network)).To(Succeed())
				// Fetch the updated Iface object from k8s
				fetchedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, fetchedIface)).To(Succeed())
				Expect(fetchedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				// Fetch the Iface object from dpservice
				iface, err := dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).ToNot(HaveOccurred())
				Expect(iface.Spec.IPv4.String()).To(Equal("10.0.0.1"))
				Expect(iface.Spec.IPv6.String()).To(Equal("fd00::1"))
				Expect(iface.InterfaceMeta.ID).To(Equal(string(fetchedIface.UID)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())

			})
		})

		When("updating a NetworkInterface", func() {
			It("IP should update successfully", func() {
				// Update the k8s NetworkInterface object IP
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.IPs = []metalnetv1alpha1.IP{
					{
						Addr: netip.MustParseAddr("10.0.0.2"),
					},
				}
				// Apply patch
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s NetworkInterface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.2"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("VIP should add/update/delete successfully", func() {
				By("adding the VIP")
				// Add VIP to k8s interface object
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.VirtualIP = &metalnetv1alpha1.IP{Addr: netip.MustParseAddr("10.10.10.10")}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.VirtualIP.Addr.String()).To(Equal("10.10.10.10"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				// Fetch the dpservice interface object
				iface, err := dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).ToNot(HaveOccurred())
				// TODO: dpservice object is not updated during reconciliation, it will be implemented later
				// Expect(iface.Spec.VIP.Spec.IP.String()).To(Equal("10.10.10.10"))
				Expect(iface.Spec.VIP).To(BeNil())

				By("updating the VIP")
				// Update the k8s interface object
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.VirtualIP = &metalnetv1alpha1.IP{Addr: netip.MustParseAddr("10.10.10.20")}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.VirtualIP.Addr.String()).To(Equal("10.10.10.20"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the VIP")
				// Delete VIP from k8s interface object
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.VirtualIP = nil

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.VirtualIP).To(BeNil())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				// Fetch the dpservice interface object
				iface, err = dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).ToNot(HaveOccurred())
				Expect(iface.Spec.VIP).To(BeNil())
			})

			It("NAT should add/update/delete successfully", func() {
				By("adding the NAT")
				// Add NAT to k8s interface object
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.NAT = &metalnetv1alpha1.NATDetails{
					IP:      &metalnetv1alpha1.IP{Addr: netip.MustParseAddr("20.20.20.20")},
					Port:    1000,
					EndPort: 2000,
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.NAT.IP.Addr.String()).To(Equal("20.20.20.20"))
				Expect(updatedIface.Spec.NAT.Port).To(Equal(int32(1000)))
				Expect(updatedIface.Spec.NAT.EndPort).To(Equal(int32(2000)))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("updating the NAT")
				// Update NAT of k8s interface object
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.NAT = &metalnetv1alpha1.NATDetails{
					IP:      &metalnetv1alpha1.IP{Addr: netip.MustParseAddr("30.30.30.30")},
					Port:    3000,
					EndPort: 4000,
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.NAT.IP.Addr.String()).To(Equal("30.30.30.30"))
				Expect(updatedIface.Spec.NAT.Port).To(Equal(int32(3000)))
				Expect(updatedIface.Spec.NAT.EndPort).To(Equal(int32(4000)))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the NAT")
				// Delete nat from k8s interface object
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.NAT = nil

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.NAT).To(BeNil())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("Prefixes should add/update/delete successfully", func() {
				By("adding the Prefix")
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.0.0.0/24"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).ToNot(BeEmpty())
				Expect(updatedIface.Spec.Prefixes[0].String()).To(Equal("10.0.0.0/24"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("updating the Prefix")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.1.1.0/24"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).ToNot(BeEmpty())
				Expect(updatedIface.Spec.Prefixes[0].String()).To(Equal("10.1.1.0/24"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the Prefix")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).To(BeEmpty())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("IPv6 Prefixes should add/update/delete successfully", func() {
				By("adding the IPv6 Prefix")
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("2001:db8::/64"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).ToNot(BeEmpty())
				Expect(updatedIface.Spec.Prefixes[0].String()).To(Equal("2001:db8::/64"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("updating the IPv6 Prefix")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("2001:db8:1::/64"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).ToNot(BeEmpty())
				Expect(updatedIface.Spec.Prefixes[0].String()).To(Equal("2001:db8:1::/64"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the IPv6 Prefix")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.Prefixes).To(BeEmpty())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})
			It("Prefixes should handle simultaneous additions and deletions", func() {
				By("setting up initial prefixes")
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.0.0.0/24"),
					metalnetv1alpha1.MustParseIPPrefix("10.1.0.0/24"),
				}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("removing one prefix and adding a new one simultaneously")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.Prefixes = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.1.0.0/24"), // keep
					metalnetv1alpha1.MustParseIPPrefix("10.2.0.0/24"), // add
					// 10.0.0.0/24 implicitly removed
				}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				// Verify DPDK state matches spec exactly — 10.0.0.0/24 gone, 10.2.0.0/24 present
				prefixList, err := dpdkClient.ListPrefixes(ctx, string(updatedIface.UID))
				Expect(err).NotTo(HaveOccurred())
				var activePrefixes []string
				for _, p := range prefixList.Items {
					activePrefixes = append(activePrefixes, p.Spec.Prefix.String())
				}
				Expect(activePrefixes).To(ConsistOf("10.1.0.0/24", "10.2.0.0/24"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("LoadBalancerTargets should add/update/delete successfully", func() {
				By("adding the LoadBalancerTarget")
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.0.0.0/24"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.LoadBalancerTargets).ToNot(BeEmpty())
				Expect(updatedIface.Spec.LoadBalancerTargets[0].String()).To(Equal("10.0.0.0/24"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("updating the LoadBalancerTarget")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.1.1.0/24"),
				}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.LoadBalancerTargets).ToNot(BeEmpty())
				Expect(updatedIface.Spec.LoadBalancerTargets[0].String()).To(Equal("10.1.1.0/24"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the LoadBalancerTarget")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.LoadBalancerTargets).To(BeEmpty())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("LoadBalancerTargets should handle simultaneous additions and deletions", func() {
				By("setting up initial LB targets")
				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.0.0.1/32"),
				}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("removing one LB target and adding a new one simultaneously")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{
					metalnetv1alpha1.MustParseIPPrefix("10.1.0.1/32"), // 10.1.0.0 replaces 10.0.0.1
				}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				lbPrefixList, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(updatedIface.UID))
				Expect(err).NotTo(HaveOccurred())
				var activePrefixes []string
				for _, p := range lbPrefixList.Items {
					activePrefixes = append(activePrefixes, p.Spec.Prefix.String())
				}
				Expect(activePrefixes).To(ConsistOf("10.1.0.1/32"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})

			It("FirewallRules should add/update/delete successfully", func() {
				By("adding the FirewallRule")
				var protocolType metalnetv1alpha1.ProtocolType = "TCP"
				var srcPort int32 = 80
				var dstPort int32 = -1
				fr1 := metalnetv1alpha1.FirewallRule{
					FirewallRuleID:    "fr1",
					Direction:         metalnetv1alpha1.FirewallRuleDirectionIngress,
					Action:            metalnetv1alpha1.FirewallRuleActionAccept,
					IpFamily:          "IPv4",
					SourcePrefix:      metalnetv1alpha1.MustParseNewIPPrefix("0.0.0.0/0"),
					DestinationPrefix: metalnetv1alpha1.MustParseNewIPPrefix("10.0.0.10/32"),
					ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{
						ProtocolType: &protocolType,
						PortRange: &metalnetv1alpha1.PortMatch{
							SrcPort:    &srcPort,
							EndSrcPort: 80,
							DstPort:    &dstPort,
						},
					},
				}

				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{fr1}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Fetch updated k8s interface object
				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.FirewallRules).ToNot(BeEmpty())
				Expect(updatedIface.Spec.FirewallRules[0].FirewallRuleID).To(Equal(types.UID("fr1")))
				Expect(updatedIface.Spec.FirewallRules[0].DestinationPrefix.String()).To(Equal("10.0.0.10/32"))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				fw1, err := dpdkClient.GetFirewallRule(ctx, string(updatedIface.UID), string(fr1.FirewallRuleID))
				Expect(err).NotTo(HaveOccurred())
				Expect(fw1.Spec.FirewallAction).To(Equal("Accept"))
				Expect(fw1.Spec.TrafficDirection).To(Equal("Ingress"))
				Expect(fw1.Spec.SourcePrefix.String()).To(Equal("0.0.0.0/0"))

				By("updating the FirewallRule")
				dstPort = 443
				fr1.SourcePrefix = metalnetv1alpha1.MustParseNewIPPrefix("1.1.1.1/32")
				fr1.ProtocolMatch.PortRange.DstPort = &dstPort

				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{fr1}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.FirewallRules).ToNot(BeEmpty())
				Expect(updatedIface.Spec.FirewallRules[0].SourcePrefix.String()).To(Equal("1.1.1.1/32"))
				Expect(*updatedIface.Spec.FirewallRules[0].ProtocolMatch.PortRange.DstPort).To(Equal(int32(443)))
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("deleting the FirewallRule")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{}

				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())

				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				// Fetch updated k8s interface object
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				Expect(updatedIface.Spec.FirewallRules).To(BeEmpty())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				fw1, err = dpdkClient.GetFirewallRule(ctx, string(updatedIface.UID), string(fr1.FirewallRuleID))
				Expect(err).To(HaveOccurred())
				Expect(fw1.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))
			})

			It("FirewallRules should handle simultaneous additions and deletions", func() {
				By("setting up initial firewall rules")
				var protocolType metalnetv1alpha1.ProtocolType = "TCP"
				var srcPort int32 = 80
				var dstPort int32 = -1
				fr1 := metalnetv1alpha1.FirewallRule{
					FirewallRuleID:    "fr1",
					Direction:         metalnetv1alpha1.FirewallRuleDirectionIngress,
					Action:            metalnetv1alpha1.FirewallRuleActionAccept,
					IpFamily:          "IPv4",
					SourcePrefix:      metalnetv1alpha1.MustParseNewIPPrefix("0.0.0.0/0"),
					DestinationPrefix: metalnetv1alpha1.MustParseNewIPPrefix("10.0.0.1/32"),
					ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{
						ProtocolType: &protocolType,
						PortRange: &metalnetv1alpha1.PortMatch{
							SrcPort:    &srcPort,
							EndSrcPort: 80,
							DstPort:    &dstPort,
						},
					},
				}
				fr2 := metalnetv1alpha1.FirewallRule{
					FirewallRuleID:    "fr2",
					Direction:         metalnetv1alpha1.FirewallRuleDirectionIngress,
					Action:            metalnetv1alpha1.FirewallRuleActionAccept,
					IpFamily:          "IPv4",
					SourcePrefix:      metalnetv1alpha1.MustParseNewIPPrefix("0.0.0.0/0"),
					DestinationPrefix: metalnetv1alpha1.MustParseNewIPPrefix("10.0.0.2/32"),
					ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{
						ProtocolType: &protocolType,
						PortRange: &metalnetv1alpha1.PortMatch{
							SrcPort:    &srcPort,
							EndSrcPort: 80,
							DstPort:    &dstPort,
						},
					},
				}
				fr3 := metalnetv1alpha1.FirewallRule{
					FirewallRuleID:    "fr3",
					Direction:         metalnetv1alpha1.FirewallRuleDirectionIngress,
					Action:            metalnetv1alpha1.FirewallRuleActionAccept,
					IpFamily:          "IPv4",
					SourcePrefix:      metalnetv1alpha1.MustParseNewIPPrefix("0.0.0.0/0"),
					DestinationPrefix: metalnetv1alpha1.MustParseNewIPPrefix("10.0.0.3/32"),
					ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{
						ProtocolType: &protocolType,
						PortRange: &metalnetv1alpha1.PortMatch{
							SrcPort:    &srcPort,
							EndSrcPort: 80,
							DstPort:    &dstPort,
						},
					},
				}

				patchIface := networkInterface.DeepCopy()
				patchIface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{fr1, fr2}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(networkInterface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				updatedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())
				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))

				By("removing one firewall rule and adding a new one simultaneously")
				patchIface = updatedIface.DeepCopy()
				patchIface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{
					fr2, // keep
					fr3, // add
					// fr1 implicitly removed
				}
				Expect(k8sClient.Patch(ctx, patchIface, client.MergeFrom(updatedIface))).To(Succeed())
				Expect(ifaceReconcile(ctx, *updatedIface)).To(Succeed())

				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, updatedIface)).To(Succeed())

				// fr1 must be gone, fr2 kept, fr3 added
				fw1, err := dpdkClient.GetFirewallRule(ctx, string(updatedIface.UID), string(fr1.FirewallRuleID))
				Expect(err).To(HaveOccurred())
				Expect(fw1.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))

				fw2, err := dpdkClient.GetFirewallRule(ctx, string(updatedIface.UID), string(fr2.FirewallRuleID))
				Expect(err).NotTo(HaveOccurred())
				Expect(fw2.Spec.DestinationPrefix.String()).To(Equal("10.0.0.2/32"))

				fw3, err := dpdkClient.GetFirewallRule(ctx, string(updatedIface.UID), string(fr3.FirewallRuleID))
				Expect(err).NotTo(HaveOccurred())
				Expect(fw3.Spec.DestinationPrefix.String()).To(Equal("10.0.0.3/32"))

				Expect(updatedIface.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateReady))
			})
		})

		When("deleting a NetworkInterface", func() {
			It("should delete successfully", func() {
				// Delete the NetworkInterface object from k8s
				Expect(k8sClient.Delete(ctx, networkInterface)).To(Succeed())

				// Ensure it's deleted
				deletedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      networkInterface.Name,
				}, deletedIface)).ToNot(Succeed())

				// NetworkInterface should still be in dpservice
				_, err := dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).ToNot(HaveOccurred())

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())
			})

			It("should reconcile successfully after delete", func() {
				// Create and initialize networkInterface reconciler
				Expect(ifaceReconcile(ctx, *networkInterface)).To(Succeed())

				// Try to fetch the deleted networkInterface object from k8s
				fetchedIface := &metalnetv1alpha1.NetworkInterface{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      networkInterface.Name,
					Namespace: networkInterface.Namespace,
				}, fetchedIface)).ToNot(Succeed())

				// Try to fetch the deleted networkInterface object from dpservice
				iface, err := dpdkClient.GetInterface(ctx, string(networkInterface.UID))
				Expect(err).To(HaveOccurred())
				Expect(iface.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeFalse())
			})
		})
	})

	Context("Loadbalancer", Label("lb", "loadbalancer"), Ordered, func() {
		When("creating a Loadbalancer", func() {
			It("should create successfully", func() {
				// Defining and Creating Network is done in BeforeEach()

				// Define a new Loadbalancer object
				loadBalancer = &metalnetv1alpha1.LoadBalancer{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-loadbalancer",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.LoadBalancerSpec{
						NetworkRef: corev1.LocalObjectReference{Name: "test-network"},
						LBtype:     "Public",
						IPFamily:   corev1.IPv4Protocol,
						IP: metalnetv1alpha1.IP{
							Addr: netip.MustParseAddr("11.5.5.1"),
						},
						Ports: []metalnetv1alpha1.LBPort{
							{Protocol: "TCP", Port: 80},
							{Protocol: "UDP", Port: 80},
						},
						NodeName: &testNode,
					},
				}

				// Create the LoadBalancer object in k8s
				Expect(k8sClient.Create(ctx, loadBalancer)).To(Succeed())

				// Ensure it's created
				createdLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      "test-loadbalancer",
				}, createdLB)).To(Succeed())

				// requested LB and created LB should match
				Expect(createdLB).To(Equal(loadBalancer))

				// Finalizers should not yet be created
				Expect(createdLB.GetFinalizers()).To(BeNil())

				// LB should not yet be created in dpservice
				_, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).To(HaveOccurred())
			})

			It("should fail when already existing", func() {
				Expect(k8sClient.Create(ctx, loadBalancer)).ToNot(Succeed())
			})

			It("should reconcile successfully", func() {
				// Create and initialize loadbalancer reconciler
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				// Fetch the updated LB object from k8s
				fetchedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      loadBalancer.Name,
					Namespace: loadBalancer.Namespace,
				}, fetchedLB)).To(Succeed())

				Expect(fetchedLB.GetFinalizers()).ToNot(BeZero())
				Expect(fetchedLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))

				// Fetch the LB object from dpservice
				dpdkLB, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).ToNot(HaveOccurred())

				// LB parameters in k8s and dpservice should match
				Expect(fetchedLB.Spec.IP.As4()).To(Equal(dpdkLB.Spec.LbVipIP.As4()))
				Expect(fetchedLB.Spec.Ports[0].Port).To(Equal(int32(dpdkLB.Spec.Lbports[0].Port)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())
				// Another reconcilition of network object is needed here. Because we dont have event watches in the test environment.
			})

			It("should replace the installed loadbalancer after a VIP update", func() {
				installed, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).NotTo(HaveOccurred())
				oldDestination := metalbond.Destination{Prefix: NetIPAddrPrefix(*installed.Spec.LbVipIP)}
				oldHop := metalbond.NextHop{TargetAddress: *installed.Spec.UnderlayRoute}
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), oldDestination, oldHop)).To(BeTrue())
				patchLB := loadBalancer.DeepCopy()
				patchLB.Spec.IP = metalnetv1alpha1.MustParseIP("11.5.5.2")
				Expect(k8sClient.Patch(ctx, patchLB, client.MergeFrom(loadBalancer))).To(Succeed())
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				updatedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loadBalancer), updatedLB)).To(Succeed())
				Expect(updatedLB.Spec.IP.Addr.String()).To(Equal("11.5.5.2"))
				Expect(updatedLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))
				Expect(updatedLB.Finalizers).To(ContainElement(loadBalancerFinalizer))
				installed, err = dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).NotTo(HaveOccurred())
				Expect(*installed.Spec.LbVipIP).To(Equal(netip.MustParseAddr("11.5.5.2")))
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), oldDestination, oldHop)).To(BeFalse())
				newDestination := metalbond.Destination{Prefix: NetIPAddrPrefix(*installed.Spec.LbVipIP)}
				newHop := metalbond.NextHop{TargetAddress: *installed.Spec.UnderlayRoute}
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), newDestination, newHop)).To(BeTrue())
			})
		})

		When("deleting a Loadbalancer", Label("lb"), Ordered, func() {
			It("should delete successfully", func() {
				// Delete the Loadbalancer object from k8s
				Expect(k8sClient.Delete(ctx, loadBalancer)).To(Succeed())

				// Ensure it's deleted
				deletedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      loadBalancer.Name,
				}, deletedLB)).ToNot(Succeed())

				// LB should still be in dpservice
				_, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).ToNot(HaveOccurred())

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())
			})

			It("should reconcile successfully after delete", func() {
				// Create and initialize loadbalancer reconciler
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				// Fetch the deleted LB object from k8s
				fetchedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      loadBalancer.Name,
					Namespace: loadBalancer.Namespace,
				}, fetchedLB)).ToNot(Succeed())

				// Fetch the deleted LB object from dpservice
				lb, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).To(HaveOccurred())
				Expect(lb.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeFalse())
			})
		})
	})

	Context("Loadbalancer", Label("lb", "loadbalancer"), Ordered, func() {
		When("creating an ipv6 Loadbalancer", func() {
			It("should create successfully", func() {
				// Defining and Creating Network is done in BeforeEach()

				// Define a new Loadbalancer object
				loadBalancer = &metalnetv1alpha1.LoadBalancer{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-ipv6-loadbalancer",
						Namespace: ns.Name,
					},
					Spec: metalnetv1alpha1.LoadBalancerSpec{
						NetworkRef: corev1.LocalObjectReference{Name: "test-network"},
						LBtype:     "Public",
						IPFamily:   corev1.IPv6Protocol,
						IP: metalnetv1alpha1.IP{
							Addr: netip.MustParseAddr("dede::01"),
						},
						Ports: []metalnetv1alpha1.LBPort{
							{Protocol: "TCP", Port: 80},
							{Protocol: "UDP", Port: 80},
						},
						NodeName: &testNode,
					},
				}

				// Create the LoadBalancer object in k8s
				Expect(k8sClient.Create(ctx, loadBalancer)).To(Succeed())

				// Ensure it's created
				createdLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      "test-ipv6-loadbalancer",
				}, createdLB)).To(Succeed())

				// requested LB and created LB should match
				Expect(createdLB).To(Equal(loadBalancer))

				// Finalizers should not yet be created
				Expect(createdLB.GetFinalizers()).To(BeNil())

				// LB should not yet be created in dpservice
				_, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).To(HaveOccurred())
			})

			It("should fail when already existing", func() {
				Expect(k8sClient.Create(ctx, loadBalancer)).ToNot(Succeed())
			})

			It("should reconcile successfully", func() {
				// Create and initialize loadbalancer reconciler
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				// Fetch the updated LB object from k8s
				fetchedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      loadBalancer.Name,
					Namespace: loadBalancer.Namespace,
				}, fetchedLB)).To(Succeed())

				Expect(fetchedLB.GetFinalizers()).ToNot(BeZero())
				Expect(fetchedLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))

				// Fetch the LB object from dpservice
				dpdkLB, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).ToNot(HaveOccurred())

				// LB parameters in k8s and dpservice should match
				Expect(fetchedLB.Spec.IP.As16()).To(Equal(dpdkLB.Spec.LbVipIP.As16()))
				Expect(fetchedLB.Spec.Ports[0].Port).To(Equal(int32(dpdkLB.Spec.Lbports[0].Port)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV6))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())
				// Another reconcilition of network object is needed here. Because we dont have event watches in the test environment.
			})

			It("should replace the installed loadbalancer after a VIP update", func() {
				installed, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).NotTo(HaveOccurred())
				oldDestination := metalbond.Destination{Prefix: NetIPAddrPrefix(*installed.Spec.LbVipIP)}
				oldHop := metalbond.NextHop{TargetAddress: *installed.Spec.UnderlayRoute}
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), oldDestination, oldHop)).To(BeTrue())
				patchLB := loadBalancer.DeepCopy()
				patchLB.Spec.IP = metalnetv1alpha1.MustParseIP("dede::2")
				Expect(k8sClient.Patch(ctx, patchLB, client.MergeFrom(loadBalancer))).To(Succeed())
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				updatedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(loadBalancer), updatedLB)).To(Succeed())
				Expect(updatedLB.Spec.IP.Addr.String()).To(Equal("dede::2"))
				Expect(updatedLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))
				Expect(updatedLB.Finalizers).To(ContainElement(loadBalancerFinalizer))
				installed, err = dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).NotTo(HaveOccurred())
				Expect(*installed.Spec.LbVipIP).To(Equal(netip.MustParseAddr("dede::2")))
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), oldDestination, oldHop)).To(BeFalse())
				newDestination := metalbond.Destination{Prefix: NetIPAddrPrefix(*installed.Spec.LbVipIP)}
				newHop := metalbond.NextHop{TargetAddress: *installed.Spec.UnderlayRoute}
				Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, metalbond.VNI(defaultRouterAddr.PublicVNI), newDestination, newHop)).To(BeTrue())
			})
		})

		When("deleting a Loadbalancer", Label("lb"), Ordered, func() {
			It("should delete successfully", func() {
				// Delete the Loadbalancer object from k8s
				Expect(k8sClient.Delete(ctx, loadBalancer)).To(Succeed())

				// Ensure it's deleted
				deletedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: ns.Name,
					Name:      loadBalancer.Name,
				}, deletedLB)).ToNot(Succeed())

				// LB should still be in dpservice
				_, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).ToNot(HaveOccurred())

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeTrue())
			})

			It("should reconcile successfully after delete", func() {
				// Create and initialize loadbalancer reconciler
				Expect(lbReconcile(ctx, *loadBalancer)).To(Succeed())

				// Fetch the deleted LB object from k8s
				fetchedLB := &metalnetv1alpha1.LoadBalancer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      loadBalancer.Name,
					Namespace: loadBalancer.Namespace,
				}, fetchedLB)).ToNot(Succeed())

				// Fetch the deleted LB object from dpservice
				lb, err := dpdkClient.GetLoadBalancer(ctx, string(loadBalancer.UID))
				Expect(err).To(HaveOccurred())
				Expect(lb.Status.Code).To(Equal(uint32(dpdkerrors.NOT_FOUND)))

				// Fetch the VNI object from dpservice
				vniAvail, err := dpdkClient.GetVni(ctx, 123, uint8(dpdk.VniType_VNI_IPV4))
				Expect(err).NotTo(HaveOccurred())
				Expect(vniAvail.Spec.InUse).To(BeFalse())
			})
		})
	})

	// Regression for the "update" (default) branch of reconcileLBTargets: if a
	// prior reconcile created the dpservice lbprefix but left the local
	// LoadBalancerTarget missing (e.g. CreateLoadBalancerPrefix succeeded,
	// CreateLoadBalancerTarget then failed), the next reconcile finds the
	// prefix in both dpdkPrefixes and specPrefixes and lands in the default
	// branch. That branch must idempotently install the missing target, not
	// just ensure the metalbond route.
	Context("LoadBalancer target recovery", Label("lb", "lbtarget", "recovery"), func() {
		targetIPs := func(lbUID string) []string {
			GinkgoHelper()
			tl, err := dpdkClient.ListLoadBalancerTargets(ctx, lbUID)
			Expect(err).NotTo(HaveOccurred())
			ips := []string{}
			for _, t := range tl.Items {
				ips = append(ips, t.Spec.TargetIP.String())
			}
			return ips
		}

		lbPrefixUnderlay := func(nicUID, vipPrefix string) netip.Addr {
			GinkgoHelper()
			pl, err := dpdkClient.ListLoadBalancerPrefixes(ctx, nicUID)
			Expect(err).NotTo(HaveOccurred())
			for _, p := range pl.Items {
				if p.Spec.Prefix.String() == vipPrefix {
					return *p.Spec.UnderlayRoute
				}
			}
			Fail("no lb prefix " + vipPrefix + " found on interface " + nicUID)
			return netip.Addr{}
		}

		It("installs a missing local target on the next reconcile when the lbprefix is already present", func() {
			const vip = "11.8.8.1"

			By("creating an LB and reconciling it")
			lb := &metalnetv1alpha1.LoadBalancer{
				ObjectMeta: metav1.ObjectMeta{Name: "rec-lb", Namespace: ns.Name},
				Spec: metalnetv1alpha1.LoadBalancerSpec{
					NetworkRef: corev1.LocalObjectReference{Name: "test-network"},
					LBtype:     "Public",
					IPFamily:   corev1.IPv4Protocol,
					IP:         metalnetv1alpha1.IP{Addr: netip.MustParseAddr(vip)},
					Ports:      []metalnetv1alpha1.LBPort{{Protocol: "TCP", Port: 80}},
					NodeName:   &testNode,
				},
			}
			Expect(k8sClient.Create(ctx, lb)).To(Succeed())
			Expect(lbReconcile(ctx, *lb)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "rec-lb"}, lb)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, lb)).To(Succeed())
				Expect(lbReconcile(ctx, *lb)).To(Succeed())
			})

			By("creating a backend NIC that is already an LB target (first reconcile creates prefix + target)")
			nic := &metalnetv1alpha1.NetworkInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "rec-nic", Namespace: ns.Name},
				Spec: metalnetv1alpha1.NetworkInterfaceSpec{
					NetworkRef:          corev1.LocalObjectReference{Name: "test-network"},
					NodeName:            &testNode,
					IPFamilies:          []corev1.IPFamily{corev1.IPv4Protocol},
					IPs:                 []metalnetv1alpha1.IP{{Addr: netip.MustParseAddr("10.0.0.31")}},
					LoadBalancerTargets: []metalnetv1alpha1.IPPrefix{metalnetv1alpha1.MustParseIPPrefix(vip + "/32")},
				},
			}
			Expect(k8sClient.Create(ctx, nic)).To(Succeed())
			Expect(ifaceReconcile(ctx, *nic)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "rec-nic"}, nic)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Delete(ctx, nic)).To(Succeed())
				Expect(ifaceReconcile(ctx, *nic)).To(Succeed())
			})

			underlay := lbPrefixUnderlay(string(nic.UID), vip+"/32")
			Expect(targetIPs(string(lb.UID))).To(ContainElement(underlay.String()))

			By("simulating the failure mode: lbprefix present, local lb target missing")
			// Delete only the local target, leaving the lbprefix in place. This
			// mirrors what the state would be if a prior reconcile created the
			// prefix and then CreateLoadBalancerTarget had failed before retry.
			_, err := dpdkClient.DeleteLoadBalancerTarget(ctx, string(lb.UID), &underlay)
			Expect(err).NotTo(HaveOccurred())
			Expect(targetIPs(string(lb.UID))).NotTo(ContainElement(underlay.String()))

			By("reconciling again — the default branch must reinstall the local target")
			Expect(ifaceReconcile(ctx, *nic)).To(Succeed())

			By("verifying the local target was restored")
			Expect(targetIPs(string(lb.UID))).To(ContainElement(underlay.String()))
		})
	})

})

var _ = Describe("Negative cases", Label("negative"), func() {
	var wrongNetworkInterface *metalnetv1alpha1.NetworkInterface
	var wrongLoadBalancer *metalnetv1alpha1.LoadBalancer
	var wfr1 metalnetv1alpha1.FirewallRule

	ctx := SetupContext()
	ns := SetupTest(ctx)

	// Creates the k8s network object and runs the reconcile loop before spec
	BeforeEach(func() {
		network = &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "negative-test-network",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{
				ID:        200 + int32(GinkgoParallelProcess()),
				PeeredIDs: []int32{2, 3},
				PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{
					{
						ID:       2,
						Prefixes: []metalnetv1alpha1.IPPrefix{}, // Add desired IPPrefixes here
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())

		Expect(networkReconcile(ctx, *network)).To(Succeed())

		var protocolType metalnetv1alpha1.ProtocolType = "TCP"
		var srcPort int32 = 80
		var dstPort int32 = 443
		wfr1 = metalnetv1alpha1.FirewallRule{

			FirewallRuleID:    "wfr1",
			Direction:         "Egress",
			Action:            "ACCEPT",
			IpFamily:          "IPv4",
			SourcePrefix:      metalnetv1alpha1.MustParseNewIPPrefix("1.1.1.0/24"),
			DestinationPrefix: metalnetv1alpha1.MustParseNewIPPrefix("10.0.0.10/32"),
			ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{
				ProtocolType: &protocolType,
				PortRange: &metalnetv1alpha1.PortMatch{
					SrcPort:    &srcPort,
					EndSrcPort: 80,
					DstPort:    &dstPort,
					EndDstPort: 443,
				},
			},
		}

		// Define a new NetworkInterface object
		wrongNetworkInterface = &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wrong-network-interface",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{
					Name: "negative-test-network",
				},
				NodeName:   &testNode,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs: []metalnetv1alpha1.IP{
					{
						Addr: netip.MustParseAddr("10.0.0.1"),
					},
				},
				Prefixes:            []metalnetv1alpha1.IPPrefix{metalnetv1alpha1.MustParseIPPrefix("5.5.5.5/32")},
				LoadBalancerTargets: []metalnetv1alpha1.IPPrefix{metalnetv1alpha1.MustParseIPPrefix("5.5.5.5/32")},
				//NAT:                 &nat,
				VirtualIP:     metalnetv1alpha1.MustParseNewIP("5.5.5.5"),
				FirewallRules: []metalnetv1alpha1.FirewallRule{},
			},
		}

		wrongLoadBalancer = &metalnetv1alpha1.LoadBalancer{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wrong-test-loadbalancer",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.LoadBalancerSpec{
				NetworkRef: corev1.LocalObjectReference{Name: "negative-test-network"},
				LBtype:     "Public",
				IPFamily:   corev1.IPv4Protocol,
				IP: metalnetv1alpha1.IP{
					Addr: netip.MustParseAddr("11.5.5.1"),
				},
				Ports: []metalnetv1alpha1.LBPort{
					{Protocol: "TCP", Port: 80},
					{Protocol: "UDP", Port: 80},
				},
				NodeName: &testNode,
			},
		}

		// Deletes the k8s network object after spec is completed
		DeferCleanup(func(ctx SpecContext) {
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("unsupported direction string")
			wfr1.Direction = "XXX"
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))

			// Reconcile loop should fail, because of unsupported direction string
			// Error: traffic direction can be only: Ingress = 0/Egress = 1
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).ToNot(Succeed())

			// Interface should be now created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).ToNot(HaveOccurred())

			// dpservice FWRule object is not created during reconciliation, because of unsupported direction string
			_, err = dpdkClient.GetFirewallRule(ctx, "wfr1", string(wrongNetworkInterface.UID))
			Expect(err).To(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong metering rate parameters", func() {
		It("should fail", func() {
			By("total rate is smaller than the public traffic rate")
			var totalRate uint64 = 500
			var publicRate uint64 = 1000
			wrongNetworkInterface.Spec.MeteringRate = &metalnetv1alpha1.MeteringParameters{
				TotalRate:  &totalRate,
				PublicRate: &publicRate,
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))

			// Reconcile loop should fail, because of total rate is smaller than the public traffic rate
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).ToNot(Succeed())

			// Interface should Not be created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).To(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())

			wrongNetworkInterface.Spec.MeteringRate = nil
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("unsupported action string")
			wfr1.Action = "XXX"
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))

			// Reconcile loop should fail, because of unsupported action string
			// Error: action can be only: Allow = 0/Drop = 1
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).ToNot(Succeed())

			// Interface should be now created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).ToNot(HaveOccurred())

			// dpservice FWRule object is not created during reconciliation, because of unsupported direction string
			_, err = dpdkClient.GetFirewallRule(ctx, "wfr1", string(wrongNetworkInterface.UID))
			Expect(err).To(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())

		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("fw rule src port out of range")
			wfr1.ProtocolMatch.PortRange.EndSrcPort = 75000
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("fw rule src port is lower than -1")
			srcPort := int32(-10)
			wfr1.ProtocolMatch.PortRange.SrcPort = &srcPort
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("fw rule DstPortEnd lower than DstPort ")
			// wfr1.ProtocolMatch.PortRange.DstPort is 443
			wfr1.ProtocolMatch.PortRange.EndDstPort = 80
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))

			// Reconcile loop should fail, because of end port is lower than start
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).ToNot(Succeed())

			// Interface should be now created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).ToNot(HaveOccurred())

			// dpservice FWRule object is not created during reconciliation, because of port issue
			_, err = dpdkClient.GetFirewallRule(ctx, "wfr1", string(wrongNetworkInterface.UID))
			Expect(err).To(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())

		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("negative icmp type")
			var protocolType = metalnetv1alpha1.FirewallRuleProtocolTypeICMP
			var icmpType = int32(-5)
			var icmpCode = int32(0)
			wfr1.ProtocolMatch = &metalnetv1alpha1.ProtocolMatch{
				ProtocolType: &protocolType,
				ICMP: &metalnetv1alpha1.ICMPMatch{
					IcmpType: &icmpType,
					IcmpCode: &icmpCode,
				},
			}

			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{wfr1}

			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("EndPort lower than StartPort in NAT config")
			nat := metalnetv1alpha1.NATDetails{
				IP:      metalnetv1alpha1.MustParseNewIP("7.7.7.7"),
				Port:    100,
				EndPort: 10,
			}
			wrongNetworkInterface.Spec.NAT = &nat
			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("10.0.0.1"))

			// Reconcile loop should fail, because of wrong nat port
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).ToNot(Succeed())

			// Interface should be now created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).ToNot(HaveOccurred())

			// dpservice FWRule object is not created during reconciliation, because of wrong nat port
			_, err = dpdkClient.GetFirewallRule(ctx, "wfr1", string(wrongNetworkInterface.UID))
			Expect(err).To(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("StartPort in NAT config is negative")
			nat := metalnetv1alpha1.NATDetails{
				IP:      metalnetv1alpha1.MustParseNewIP("7.7.7.7"),
				Port:    -1,
				EndPort: 80,
			}
			wrongNetworkInterface.Spec.NAT = &nat
			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("EndPort in NAT config is out of range")
			nat := metalnetv1alpha1.NATDetails{
				IP:      metalnetv1alpha1.MustParseNewIP("7.7.7.7"),
				Port:    80,
				EndPort: 65536,
			}
			wrongNetworkInterface.Spec.NAT = &nat
			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with wrong data", func() {
		It("should fail", func() {
			By("empty IP slice")
			wrongNetworkInterface.Spec.IPs = []metalnetv1alpha1.IP{}
			// Try to create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).ToNot(Succeed())

			// Ensure it's not created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).ToNot(Succeed())
		})
	})

	When("creating a NetworkInterface with two ipv4 addresses", func() {
		It("should fail", func() {
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{}
			wrongNetworkInterface.Spec.NAT = nil
			wrongNetworkInterface.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
			wrongNetworkInterface.Spec.IPs = []metalnetv1alpha1.IP{
				{
					Addr: netip.MustParseAddr("1.1.1.1"),
				},
				{
					Addr: netip.MustParseAddr("2.3.4.5"),
				},
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("1.1.1.1"))
			Expect(createdNetworkInterface.Spec.IPs[1].Addr.String()).To(Equal("2.3.4.5"))

			// Reconcile loop should fail
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).NotTo(Succeed())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())

		})
	})

	When("creating a NetworkInterface with two ipv6 addresses", func() {
		It("should fail", func() {
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{}
			wrongNetworkInterface.Spec.NAT = nil
			wrongNetworkInterface.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
			wrongNetworkInterface.Spec.IPs = []metalnetv1alpha1.IP{
				{
					Addr: netip.MustParseAddr("dede::1"),
				},
				{
					Addr: netip.MustParseAddr("efef::1"),
				},
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("dede::1"))
			Expect(createdNetworkInterface.Spec.IPs[1].Addr.String()).To(Equal("efef::1"))

			// Reconcile loop should fail
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).NotTo(Succeed())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())

		})
	})

	When("creating a NetworkInterface with only ipv6 address", func() {
		It("should succeed", func() {
			wrongNetworkInterface.Spec.FirewallRules = []metalnetv1alpha1.FirewallRule{}
			wrongNetworkInterface.Spec.NAT = nil
			wrongNetworkInterface.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}
			wrongNetworkInterface.Spec.IPs = []metalnetv1alpha1.IP{
				{
					Addr: netip.MustParseAddr("0.0.0.0"),
				},
				{
					Addr: netip.MustParseAddr("caca::1"),
				},
			}

			// Create the NetworkInterface k8s object
			Expect(k8sClient.Create(ctx, wrongNetworkInterface)).To(Succeed())

			// Ensure it's created
			createdNetworkInterface := &metalnetv1alpha1.NetworkInterface{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-network-interface",
			}, createdNetworkInterface)).To(Succeed())

			Expect(createdNetworkInterface.Spec.NetworkRef.Name).To(Equal("negative-test-network"))
			Expect(createdNetworkInterface.Spec.IPs[0].Addr.String()).To(Equal("0.0.0.0"))
			Expect(createdNetworkInterface.Spec.IPs[1].Addr.String()).To(Equal("caca::1"))

			// Reconcile loop should succeed
			Expect(ifaceReconcile(ctx, *createdNetworkInterface)).To(Succeed())

			// Interface should be now created in dpservice
			_, err := dpdkClient.GetInterface(ctx, string(wrongNetworkInterface.UID))
			Expect(err).ToNot(HaveOccurred())

			// Delete the NetworkInterface object from k8s
			Expect(k8sClient.Delete(ctx, wrongNetworkInterface)).To(Succeed())
			// and reconcile
			Expect(ifaceReconcile(ctx, *wrongNetworkInterface)).To(Succeed())

		})
	})

	When("creating a Loadbalancer with wrong data", Label("lb"), func() {
		It("should fail", func() {
			By("TCP port is negative")
			// Set port to be negative
			wrongLoadBalancer.Spec.Ports[0].Port = -1

			// Try to create the LoadBalancer object in k8s
			Expect(k8sClient.Create(ctx, wrongLoadBalancer)).ToNot(Succeed())

			// Ensure it's not created
			createdLB := &metalnetv1alpha1.LoadBalancer{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).ToNot(Succeed())
		})
	})

	When("creating a Loadbalancer with wrong data", Label("lb"), func() {
		It("should fail", func() {
			By("UDP port out of range")
			// Set port to be put of range
			wrongLoadBalancer.Spec.Ports[1].Port = 75000

			// Try to create the LoadBalancer object in k8s
			Expect(k8sClient.Create(ctx, wrongLoadBalancer)).ToNot(Succeed())

			// Ensure it's not created
			createdLB := &metalnetv1alpha1.LoadBalancer{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).ToNot(Succeed())
		})
	})

	When("creating a Loadbalancer with wrong data", Label("lb"), func() {
		It("should fail", func() {
			By("wrong protocol type")
			// Set protocol to wrong value
			wrongLoadBalancer.Spec.Ports[0].Protocol = "XXX"

			// Create the LoadBalancer object in k8s
			Expect(k8sClient.Create(ctx, wrongLoadBalancer)).To(Succeed())

			// Ensure it's created
			createdLB := &metalnetv1alpha1.LoadBalancer{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).To(Succeed())

			Expect(lbReconcile(ctx, *wrongLoadBalancer)).ToNot(Succeed())

			Expect(k8sClient.Delete(ctx, wrongLoadBalancer)).To(Succeed())

			Expect(lbReconcile(ctx, *wrongLoadBalancer)).To(Succeed())
		})
	})

	When("creating a Loadbalancer with wrong data", Label("lb"), func() {
		It("should fail", func() {
			By("no LB ports specified")
			// empty LB ports
			wrongLoadBalancer.Spec.Ports = []metalnetv1alpha1.LBPort{}

			// Try to create the LoadBalancer object in k8s
			Expect(k8sClient.Create(ctx, wrongLoadBalancer)).ToNot(Succeed())

			// Ensure it's not created
			createdLB := &metalnetv1alpha1.LoadBalancer{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).ToNot(Succeed())
		})
	})

	When("creating a Loadbalancer with wrong data", func() {
		It("should fail", func() {
			By("wrong network reference")
			// change the network reference to non existent network
			wrongLoadBalancer.Spec.NetworkRef = corev1.LocalObjectReference{Name: "non-existent-test-network"}

			// Create the LoadBalancer object in k8s
			Expect(k8sClient.Create(ctx, wrongLoadBalancer)).To(Succeed())

			// Ensure it's created
			createdLB := &metalnetv1alpha1.LoadBalancer{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).To(Succeed())

			// TODO: When creating LB object via yaml file, it crashes the metalnet
			// but it works in automated tests
			Expect(lbReconcile(ctx, *wrongLoadBalancer)).To(Succeed())

			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).To(Succeed())
			Expect(createdLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStatePending))

			/* nonexistentNetwork := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-existent-test-network",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        456,
					PeeredIDs: []int32{10},
					PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{
						{
							ID:       10,
							Prefixes: []metalnetv1alpha1.IPPrefix{}, // Add desired IPPrefixes here
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nonexistentNetwork)).To(Succeed())

			Expect(networkReconcile(ctx, *nonexistentNetwork)).To(Succeed())

			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-loadbalancer",
			}, createdLB)).To(Succeed())
			Expect(createdLB.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))
			*/

			Expect(k8sClient.Delete(ctx, wrongLoadBalancer)).To(Succeed())

			Expect(lbReconcile(ctx, *wrongLoadBalancer)).To(Succeed())
		})
	})

	// TODO: fix the conversion of PeeredIDs to uint32 and remove Pending
	When("creating a Network with wrong data", Pending, func() {
		It("should fail", func() {
			By("negative peered ID")
			// Define a new Network object
			wrongNetwork := &metalnetv1alpha1.Network{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "wrong-test-network",
					Namespace: ns.Name,
				},
				Spec: metalnetv1alpha1.NetworkSpec{
					ID:        123,
					PeeredIDs: []int32{-5, 10},
					PeeredPrefixes: []metalnetv1alpha1.PeeredPrefix{
						{
							ID:       -2,
							Prefixes: []metalnetv1alpha1.IPPrefix{}, // Add desired IPPrefixes here
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, wrongNetwork)).To(Succeed())

			Expect(networkReconcile(ctx, *wrongNetwork)).ToNot(Succeed())

			// Ensure it's created
			createdNetwork := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name,
				Name:      "wrong-test-network",
			}, createdNetwork)).To(Succeed())

			Expect(k8sClient.Delete(ctx, wrongNetwork)).To(Succeed())

			Expect(networkReconcile(ctx, *wrongNetwork)).To(Succeed())
		})
	})
})

type lbListTrackingClient struct {
	dpdkclient.Client
	listCalls int
	listErr   error
}

func (c *lbListTrackingClient) ListLoadBalancers(ctx context.Context, ignoredErrors ...[]uint32) (*dpdkapi.LoadBalancerList, error) {
	c.listCalls++
	if c.listErr != nil {
		return nil, c.listErr
	}
	return c.Client.ListLoadBalancers(ctx, ignoredErrors...)
}

func networkReconcile(ctx context.Context, network metalnetv1alpha1.Network) error {
	// error location will always be in the spec that called the helper, and not the helper itself
	GinkgoHelper()
	return networkReconcileWithRouteUtil(ctx, network, metalbondRouteUtil)
}

type replayTrackingRouteUtil struct {
	metalbond.RouteUtil
	replayedVnis []mb.VNI
}

func (r *replayTrackingRouteUtil) GetRoutesForVni(ctx context.Context, vni mb.VNI) error {
	r.replayedVnis = append(r.replayedVnis, vni)
	return r.RouteUtil.GetRoutesForVni(ctx, vni)
}

func networkReconcileWithRouteUtil(ctx context.Context, network metalnetv1alpha1.Network, routeUtil metalbond.RouteUtil) error {
	GinkgoHelper()
	return networkReconcileWithClients(ctx, network, routeUtil, metalnetMBClient)
}

func networkReconcileWithClients(
	ctx context.Context,
	network metalnetv1alpha1.Network,
	routeUtil metalbond.RouteUtil,
	metalnetMBClient *metalbond.MetalnetClient,
) error {
	GinkgoHelper()

	reconciler := &NetworkReconciler{
		Client:            k8sClient,
		DPDK:              dpdkClient,
		RouteUtil:         routeUtil,
		MetalnetCache:     metalnetCache,
		MetalnetMBClient:  metalnetMBClient,
		DefaultRouterAddr: &defaultRouterAddr,
		NodeName:          testNode,
		EnableIPv6Support: enableIPv6Support,
	}

	// Loop the reconciler until Requeue is false or error occurs
	for {
		res, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{
				Name:      network.Name,
				Namespace: network.Namespace,
			},
		})
		if err != nil {
			fmt.Println(err)
			return err
		}

		if res.RequeueAfter == 0 {
			break
		}
	}
	return nil
}

func ifaceReconcile(ctx context.Context, networkInterface metalnetv1alpha1.NetworkInterface) error {
	// error location will always be in the spec that called the helper, and not the helper itself
	GinkgoHelper()

	// Create and initialize Network Interface reconciler
	reconciler := &NetworkInterfaceReconciler{
		Client:            k8sClient,
		EventRecorder:     events.NewFakeRecorder(10),
		DPDK:              dpdkClient,
		RouteUtil:         metalbondRouteUtil,
		MetalnetCache:     metalnetCache,
		NodeName:          testNode,
		NetFnsManager:     netFnsManager,
		PublicVNI:         int(defaultRouterAddr.PublicVNI),
		EnableIPv6Support: enableIPv6Support,
	}

	// Loop the reconciler until Requeue is false or error occurs
	for {
		res, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{
				Name:      networkInterface.Name,
				Namespace: networkInterface.Namespace,
			},
		})
		if err != nil {
			fmt.Println(err)
			return err
		}

		if res.RequeueAfter == 0 {
			break
		}
	}
	return nil
}

func lbReconcile(ctx context.Context, loadBalancer metalnetv1alpha1.LoadBalancer) error {
	// error location will always be in the spec that called the helper, and not the helper itself
	GinkgoHelper()

	reconciler := &LoadBalancerReconciler{
		Client:            k8sClient,
		EventRecorder:     events.NewFakeRecorder(10),
		DPDK:              dpdkClient,
		RouteUtil:         metalbondRouteUtil,
		MetalnetCache:     metalnetCache,
		NodeName:          testNode,
		PublicVNI:         int(defaultRouterAddr.PublicVNI),
		EnableIPv6Support: enableIPv6Support,
	}

	// Loop the reconciler until Requeue is false or error occurs
	for {
		res, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{
				Name:      loadBalancer.Name,
				Namespace: loadBalancer.Namespace,
			},
		})
		if err != nil {
			fmt.Println(err)
			return err
		}

		if res.RequeueAfter == 0 {
			break
		}
	}
	return nil
}

type testAPIReaderProvider struct {
	client.Reader
}

func (p testAPIReaderProvider) GetAPIReader() client.Reader {
	return p.Reader
}

// Prime installed LBs assigned to this node and replace outdated identities.
// Kubernetes-only objects must not claim a cache identity.
var _ = Describe("LoadBalancer cache prime", Label("lb", "lbtarget", "prime"), func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)

	BeforeEach(func() {
		network = &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{Name: "test-network", Namespace: ns.Name},
			Spec:       metalnetv1alpha1.NetworkSpec{ID: 123},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())
		Expect(networkReconcile(ctx, *network)).To(Succeed())

		DeferCleanup(func(ctx SpecContext) {
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		})
	})

	newLB := func(name, vip string) *metalnetv1alpha1.LoadBalancer {
		return &metalnetv1alpha1.LoadBalancer{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: metalnetv1alpha1.LoadBalancerSpec{
				NetworkRef: corev1.LocalObjectReference{Name: "test-network"},
				LBtype:     "Public",
				IPFamily:   corev1.IPv4Protocol,
				IP:         metalnetv1alpha1.IP{Addr: netip.MustParseAddr(vip)},
				Ports:      []metalnetv1alpha1.LBPort{{Protocol: "TCP", Port: 80}},
				NodeName:   &testNode,
			},
		}
	}

	freshCache := func() *internal.MetalnetCache {
		l := ctrl.Log.WithName("prime-test")
		return internal.NewMetalnetCache(&l)
	}

	primer := func(c *internal.MetalnetCache) *LoadBalancerReconciler {
		return &LoadBalancerReconciler{
			Client:        k8sClient,
			DPDK:          dpdkClient,
			RouteUtil:     metalbondRouteUtil,
			MetalnetCache: c,
			NodeName:      testNode,
			PublicVNI:     int(defaultRouterAddr.PublicVNI),
		}
	}

	It("skips unrealized local LoadBalancers even when their Network exists", func() {
		lb := newLB("prime-lb-local", "11.7.7.1")
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, lb)).To(Succeed()) })
		_, err := dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND)).To(BeTrue())

		c := freshCache()
		Expect(primer(c).PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())
		_, ok := c.GetLoadBalancerServer(123, "11.7.7.1")
		Expect(ok).To(BeFalse(), "an unrealized LB must not claim an installed identity")
	})

	It("ignores LoadBalancers assigned to other nodes", func() {
		otherNode := "some-other-host"
		lb := newLB("prime-lb-remote", "11.7.7.2")
		lb.Spec.NodeName = &otherNode
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, lb))).To(Succeed())
			_, err := dpdkClient.DeleteLoadBalancer(ctx, string(lb.UID), dpdkerrors.Ignore(dpdkerrors.NOT_FOUND))
			Expect(err).NotTo(HaveOccurred())
		})
		// Seed installed state so this assertion depends on node filtering,
		// rather than merely on skipping an unrealized Kubernetes object.
		_, err := dpdkClient.CreateLoadBalancer(ctx, &dpdkapi.LoadBalancer{
			LoadBalancerMeta: dpdkapi.LoadBalancerMeta{ID: string(lb.UID)},
			Spec: dpdkapi.LoadBalancerSpec{
				VNI: 123, LbVipIP: &lb.Spec.IP.Addr,
				Lbports: []dpdkapi.LBPort{{Protocol: uint32(dpdk.Protocol_value["TCP"]), Port: 80}},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		c := freshCache()
		Expect(primer(c).PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())

		_, ok := c.GetLoadBalancerServer(123, "11.7.7.2")
		Expect(ok).To(BeFalse(), "LB on another node must not populate this node's cache")
	})

	It("replaces a retained LB after its VIP changes without touching another VNI", func() {
		const oldVIP = "11.7.7.5"
		const newVIP = "11.7.7.6"
		lb := newLB("prime-lb-updated", oldVIP)
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, lb))).To(Succeed())
			Expect(lbReconcile(ctx, *lb)).To(Succeed())
		})
		Expect(lbReconcile(ctx, *lb)).To(Succeed())
		oldInstalled, err := dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(err).NotTo(HaveOccurred())
		networkRoute := metalbond.VNI(defaultRouterAddr.PublicVNI)
		oldDestination := metalbond.Destination{Prefix: netip.MustParsePrefix(oldVIP + "/32")}
		oldHop := metalbond.NextHop{TargetAddress: *oldInstalled.Spec.UnderlayRoute}
		Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, networkRoute, oldDestination, oldHop)).To(BeTrue())
		// Synthetic retained targets exercise complete installed-LB removal;
		// no remote VM creation or Metalbond wire delivery is tested here.
		for _, suffix := range []string{"1", "2"} {
			target := netip.MustParseAddr("2001:db8:525::" + suffix)
			_, err := dpdkClient.CreateLoadBalancerTarget(ctx, &dpdkapi.LoadBalancerTarget{
				LoadBalancerTargetMeta: dpdkapi.LoadBalancerTargetMeta{LoadbalancerID: string(lb.UID)},
				Spec:                   dpdkapi.LoadBalancerTargetSpec{TargetIP: &target},
			})
			Expect(err).NotTo(HaveOccurred())
		}

		otherNetwork := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{Name: "prime-other-network", Namespace: ns.Name},
			Spec:       metalnetv1alpha1.NetworkSpec{ID: 456},
		}
		Expect(k8sClient.Create(ctx, otherNetwork)).To(Succeed())
		other := newLB("prime-other-lb", oldVIP)
		other.Spec.NetworkRef = corev1.LocalObjectReference{Name: otherNetwork.Name}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		otherInstalled, err := dpdkClient.CreateLoadBalancer(ctx, &dpdkapi.LoadBalancer{
			LoadBalancerMeta: dpdkapi.LoadBalancerMeta{ID: string(other.UID)},
			Spec: dpdkapi.LoadBalancerSpec{
				VNI: 456, LbVipIP: &other.Spec.IP.Addr,
				Lbports: []dpdkapi.LBPort{{Protocol: uint32(dpdk.Protocol_value["TCP"]), Port: 80}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		otherHop := metalbond.NextHop{TargetAddress: *otherInstalled.Spec.UnderlayRoute}
		Expect(metalbondRouteUtil.AnnounceRoute(ctx, networkRoute, oldDestination, otherHop)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, other))).To(Succeed())
			_, err := dpdkClient.DeleteLoadBalancer(ctx, string(other.UID), dpdkerrors.Ignore(dpdkerrors.NOT_FOUND))
			Expect(err).NotTo(HaveOccurred())
			err = metalbondRouteUtil.WithdrawRoute(ctx, networkRoute, oldDestination, otherHop)
			Expect(metalbond.IgnoreNextHopNotFoundError(err)).NotTo(HaveOccurred())
		})

		base := lb.DeepCopy()
		lb.Spec.IP = metalnetv1alpha1.MustParseIP(newVIP)
		Expect(k8sClient.Patch(ctx, lb, client.MergeFrom(base))).To(Succeed())
		c := freshCache()
		r := primer(c)
		Expect(r.PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())
		_, err = dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND)).To(BeTrue())
		Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, networkRoute, oldDestination, oldHop)).To(BeFalse())
		Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, networkRoute, oldDestination, otherHop)).To(BeTrue())
		_, err = dpdkClient.GetLoadBalancer(ctx, string(other.UID))
		Expect(err).NotTo(HaveOccurred())
		uid, ok := c.GetLoadBalancerServer(456, oldVIP)
		Expect(ok).To(BeTrue())
		Expect(uid).To(Equal(other.UID))
		_, ok = c.GetLoadBalancerServer(123, oldVIP)
		Expect(ok).To(BeFalse())
		_, ok = c.GetLoadBalancerServer(123, newVIP)
		Expect(ok).To(BeFalse(), "reconciliation, not priming, installs the desired LB")

		Expect(lbReconcile(ctx, *lb)).To(Succeed())
		desired, err := dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Spec.VNI).To(Equal(uint32(123)))
		Expect(*desired.Spec.LbVipIP).To(Equal(netip.MustParseAddr(newVIP)))
		newDestination := metalbond.Destination{Prefix: netip.MustParsePrefix(newVIP + "/32")}
		newHop := metalbond.NextHop{TargetAddress: *desired.Spec.UnderlayRoute}
		Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, networkRoute, newDestination, newHop)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lb), lb)).To(Succeed())
		Expect(lb.Status.State).To(Equal(metalnetv1alpha1.LoadBalancerStateReady))
		Expect(lb.Finalizers).To(ContainElement(loadBalancerFinalizer))
	})

	It("reconstructs the installed identity when the parent Network is missing", func() {
		const vip = "11.7.7.4"
		lb := newLB("prime-lb-no-network", vip)
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, lb))).To(Succeed())
			Expect(lbReconcile(ctx, *lb)).To(Succeed())
		})
		Expect(lbReconcile(ctx, *lb)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: lb.Name}, lb)).To(Succeed())

		// Simulate "parent Network gone, dpservice state retained": repoint
		// the k8s LB at a nonexistent Network. dpservice still holds the LB
		// under the original VNI (123, from `test-network`).
		patch := lb.DeepCopy()
		patch.Spec.NetworkRef = corev1.LocalObjectReference{Name: "does-not-exist"}
		Expect(k8sClient.Patch(ctx, patch, client.MergeFrom(lb))).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: lb.Name}, lb)).To(Succeed())

		c := freshCache()
		Expect(primer(c).PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())

		uid, ok := c.GetLoadBalancerServer(123, vip)
		Expect(ok).To(BeTrue(), "the installed identity must not depend on the parent Network")
		Expect(uid).To(Equal(lb.UID))
	})

	It("skips LoadBalancers whose parent Network and dpservice record are both missing", func() {
		// Nothing in dpservice, nothing in k8s under the referenced Network name.
		// No orphan target can exist, so skipping is safe and must not error.
		lb := newLB("prime-lb-nonet", "11.7.7.3")
		lb.Spec.NetworkRef = corev1.LocalObjectReference{Name: "does-not-exist"}
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, lb)).To(Succeed()) })

		c := freshCache()
		Expect(primer(c).PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())

		_, ok := c.GetLoadBalancerServer(123, "11.7.7.3")
		Expect(ok).To(BeFalse())
	})

})

var _ = Describe("LoadBalancer retained identity", Label("lb", "lbtarget", "retained-identity"), func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)
	const localVNI = 951
	const otherVNI = 952
	const vip = "11.9.10.1"
	const otherVIP = "11.9.10.2"
	var (
		localNetwork     *metalnetv1alpha1.Network
		localCache       *internal.MetalnetCache
		localMBClient    *metalbond.MetalnetClient
		localRoutes      *metalbond.MBRouteUtil
		lbReconciler     *LoadBalancerReconciler
		nicReconciler    *NetworkInterfaceReconciler
		preferredNetwork *net.IPNet
	)

	reconcileObject := func(ctx context.Context, r reconcile.Reconciler, obj client.Object) error {
		GinkgoHelper()
		for range 10 {
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			if err != nil || res.RequeueAfter == 0 {
				return err
			}
		}
		return fmt.Errorf("reconciliation of %s did not settle", obj.GetName())
	}

	// Isolate announcements and callbacks from the suite's connected Metalbond
	// client. Replacing this runtime simulates empty in-memory state after a
	// restart, while retaining real Kubernetes and dpservice objects. No peers
	// are attached: these tests do not exercise Metalbond wire delivery.
	resetRuntime := func() {
		log := ctrl.Log.WithName("lb-retained-identity-test")
		localCache = internal.NewMetalnetCache(&log)
		localMBClient = metalbond.NewMetalnetClient(&log, dpdkClient, localCache, &defaultRouterAddr, metalbond.ClientOptions{
			PreferredNetwork: preferredNetwork,
		})
		instance := mb.NewMetalBond(mb.Config{KeepaliveInterval: 3}, localMBClient)
		localMBClient.SetMetalBond(instance)
		localRoutes = metalbond.NewMBRouteUtil(instance)
		lbReconciler.MetalnetCache, nicReconciler.MetalnetCache = localCache, localCache
		lbReconciler.RouteUtil, nicReconciler.RouteUtil = localRoutes, localRoutes
		nicReconciler.PreferredNetwork = preferredNetwork
	}

	makeNetwork := func(name string, vni int32) *metalnetv1alpha1.Network {
		GinkgoHelper()
		net := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec:       metalnetv1alpha1.NetworkSpec{ID: vni},
		}
		Expect(k8sClient.Create(ctx, net)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, net))).To(Succeed())
		})
		return net
	}

	makeLB := func(name, ip string, net *metalnetv1alpha1.Network) *metalnetv1alpha1.LoadBalancer {
		GinkgoHelper()
		lb := &metalnetv1alpha1.LoadBalancer{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: metalnetv1alpha1.LoadBalancerSpec{
				NetworkRef: corev1.LocalObjectReference{Name: net.Name}, NodeName: &testNode,
				LBtype: metalnetv1alpha1.LoadBalancerTypePublic, IPFamily: corev1.IPv4Protocol,
				IP:    metalnetv1alpha1.MustParseIP(ip),
				Ports: []metalnetv1alpha1.LBPort{{Protocol: "TCP", Port: 80}},
			},
		}
		Expect(k8sClient.Create(ctx, lb)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, lb))).To(Succeed())
			Expect(reconcileObject(ctx, lbReconciler, lb)).To(Succeed())
		})
		Expect(reconcileObject(ctx, lbReconciler, lb)).To(Succeed())
		return lb
	}

	addTarget := func(lb *metalnetv1alpha1.LoadBalancer, underlay netip.Addr) {
		GinkgoHelper()
		_, err := dpdkClient.CreateLoadBalancerTarget(ctx, &dpdkapi.LoadBalancerTarget{
			LoadBalancerTargetMeta: dpdkapi.LoadBalancerTargetMeta{LoadbalancerID: string(lb.UID)},
			Spec:                   dpdkapi.LoadBalancerTargetSpec{TargetIP: &underlay},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	assertTargets := func(lb *metalnetv1alpha1.LoadBalancer, expected ...netip.Addr) {
		GinkgoHelper()
		targets, err := dpdkClient.ListLoadBalancerTargets(ctx, string(lb.UID))
		Expect(err).NotTo(HaveOccurred())
		ips := make([]netip.Addr, 0, len(targets.Items))
		for _, target := range targets.Items {
			ips = append(ips, *target.Spec.TargetIP)
		}
		Expect(ips).To(ConsistOf(expected))
	}

	BeforeEach(func() {
		lbReconciler = &LoadBalancerReconciler{
			Client: k8sClient, EventRecorder: events.NewFakeRecorder(10), DPDK: dpdkClient,
			NodeName: testNode, PublicVNI: int(defaultRouterAddr.PublicVNI), EnableIPv6Support: true,
		}
		nicReconciler = &NetworkInterfaceReconciler{
			Client: k8sClient, EventRecorder: events.NewFakeRecorder(10), DPDK: dpdkClient,
			NodeName: testNode, PublicVNI: int(defaultRouterAddr.PublicVNI), EnableIPv6Support: true,
			NetFnsManager: netFnsManager,
		}
		preferredNetwork = nil
		resetRuntime()
		localNetwork = makeNetwork("retained-network", localVNI)
	})

	// Simulate retained DPDK targets and an empty post-restart cache. Priming must
	// enable a direct withdrawal callback to remove only the selected target,
	// before LB reconciliation. Targets are synthetic; no wire delivery is tested.
	It("withdraws a retained target after priming before the first LB reconciliation", func() {
		lb := makeLB("retained-lb", vip, localNetwork)
		withdrawn := netip.MustParseAddr("2001:db8:525::1")
		remaining := netip.MustParseAddr("2001:db8:525::2")
		By("seeding synthetic pre-existing remote target data, not remote VM interfaces")
		addTarget(lb, withdrawn)
		addTarget(lb, remaining)
		assertTargets(lb, withdrawn, remaining)

		By("restarting only the in-memory runtime and priming without reconciling the LB")
		resetRuntime()
		_, ok := localCache.GetLoadBalancerServer(localVNI, vip)
		Expect(ok).To(BeFalse())
		Expect(lbReconciler.PrimeLoadBalancerCache(ctx, testAPIReaderProvider{Reader: k8sClient})).To(Succeed())
		uid, ok := localCache.GetLoadBalancerServer(localVNI, vip)
		Expect(ok).To(BeTrue())
		Expect(uid).To(Equal(lb.UID))
		assertTargets(lb, withdrawn, remaining)

		By("delivering the withdrawal directly to the new Metalbond client callback")
		Expect(localMBClient.RemoveRoute(localVNI, mb.Destination{
			IPVersion: mb.IPV4, Prefix: netip.MustParsePrefix(vip + "/32"),
		}, mb.NextHop{
			Type: mbproto.NextHopType_LOADBALANCER_TARGET, TargetAddress: withdrawn,
		})).To(Succeed())
		assertTargets(lb, remaining)
		installed, err := dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(installed.ID).To(Equal(string(lb.UID)))
		Expect(installed.Spec.VNI).To(Equal(uint32(localVNI)))
		Expect(*installed.Spec.LbVipIP).To(Equal(netip.MustParseAddr(vip)))
	})

	// Both creation branches must filter backend underlays, not IPv4 VIPs, while
	// retaining prefixes and announcements. Configure the callback identically
	// so replay cannot mask a direct-installation policy bypass.
	DescribeTable("filters local LB target installation", func(existingPrefix bool, cidr string, allowed bool) {
		if cidr != "" {
			var err error
			_, preferredNetwork, err = net.ParseCIDR(cidr)
			Expect(err).NotTo(HaveOccurred())
		}
		resetRuntime()
		lb := makeLB("filtered-lb", vip, localNetwork)
		prefix := netip.MustParsePrefix(vip + "/32")
		nic := &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{Name: "filtered-nic", Namespace: ns.Name},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: localNetwork.Name}, NodeName: &testNode,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs:        []metalnetv1alpha1.IP{metalnetv1alpha1.MustParseIP("10.0.20.2")},
			},
		}
		Expect(k8sClient.Create(ctx, nic)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nic))).To(Succeed())
			Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		})
		Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		if existingPrefix {
			// Reproduce a retained prefix with its local target still missing.
			_, err := dpdkClient.CreateLoadBalancerPrefix(ctx, &dpdkapi.LoadBalancerPrefix{
				LoadBalancerPrefixMeta: dpdkapi.LoadBalancerPrefixMeta{InterfaceID: string(nic.UID)},
				Spec:                   dpdkapi.LoadBalancerPrefixSpec{Prefix: prefix},
			})
			Expect(err).NotTo(HaveOccurred())
		}
		assertTargets(lb)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
		base := nic.DeepCopy()
		nic.Spec.LoadBalancerTargets = []metalnetv1alpha1.IPPrefix{{Prefix: prefix}}
		Expect(k8sClient.Patch(ctx, nic, client.MergeFrom(base))).To(Succeed())
		Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		prefixes, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(nic.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(prefixes.Items).To(HaveLen(1))
		Expect(prefixes.Items[0].Spec.Prefix).To(Equal(prefix))
		underlay := *prefixes.Items[0].Spec.UnderlayRoute
		Expect(underlay.Is6()).To(BeTrue())
		assertInstalled := func() {
			GinkgoHelper()
			if allowed {
				assertTargets(lb, underlay)
			} else {
				assertTargets(lb)
			}
		}
		assertInstalled()
		Expect(localRoutes.IsRouteAnnounced(ctx, localVNI, metalbond.Destination{Prefix: prefix}, metalbond.NextHop{
			TargetAddress: underlay, TargetHopType: mbproto.NextHopType_LOADBALANCER_TARGET,
		})).To(BeTrue())
		Expect(localMBClient.AddRoute(localVNI, mb.Destination{IPVersion: mb.IPV4, Prefix: prefix}, mb.NextHop{
			Type: mbproto.NextHopType_LOADBALANCER_TARGET, TargetAddress: underlay,
		})).To(Succeed())
		assertInstalled()
		Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		assertInstalled()
	},
		Entry("new prefix without a filter", false, "", true),
		Entry("new prefix with a matching filter", false, "::/0", true),
		Entry("new prefix with an excluding filter", false, "0.0.0.0/0", false),
		Entry("existing prefix without a filter", true, "", true),
		Entry("existing prefix with a matching filter", true, "::/0", true),
		Entry("existing prefix with an excluding filter", true, "0.0.0.0/0", false),
	)

	// Clean two prefixes with valid, empty and wrong-UID caches, preserving other
	// LBs. NIC deletion must share one LB listing; lookup errors remain retryable,
	// and a filter excluding retained targets must never prevent their deletion.
	DescribeTable("cleans up local LB targets", func(deleteNIC bool, cacheState string, failLookup, excludeTargets, changedNetworkRef bool) {
		GinkgoHelper()
		if excludeTargets {
			var err error
			_, preferredNetwork, err = net.ParseCIDR("0.0.0.0/0")
			Expect(err).NotTo(HaveOccurred())
			resetRuntime()
		}
		lb := makeLB("cleanup-lb", vip, localNetwork)
		secondLB := makeLB("cleanup-second-lb", "11.9.10.3", localNetwork)
		differentVIP := makeLB("cleanup-other-vip", otherVIP, localNetwork)
		anotherNetwork := makeNetwork("cleanup-other-network", otherVNI)
		differentVNI := makeLB("cleanup-other-vni", vip, anotherNetwork)
		prefix := netip.MustParsePrefix(vip + "/32")
		secondPrefix := netip.MustParsePrefix("11.9.10.3/32")
		targetPrefixes := []metalnetv1alpha1.IPPrefix{{Prefix: prefix}, {Prefix: secondPrefix}}
		nic := &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{Name: "cleanup-nic", Namespace: ns.Name},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: localNetwork.Name}, NodeName: &testNode,
				IPFamilies:          []corev1.IPFamily{corev1.IPv4Protocol},
				IPs:                 []metalnetv1alpha1.IP{metalnetv1alpha1.MustParseIP("10.0.20.1")},
				LoadBalancerTargets: targetPrefixes,
			},
		}
		if !deleteNIC {
			nic.Spec.LoadBalancerTargets = nil
		}
		Expect(k8sClient.Create(ctx, nic)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nic))).To(Succeed())
			Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		})
		Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		if !deleteNIC {
			By("attaching the target to an already-existing NIC")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
			base := nic.DeepCopy()
			nic.Spec.LoadBalancerTargets = targetPrefixes
			Expect(k8sClient.Patch(ctx, nic, client.MergeFrom(base))).To(Succeed())
			Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		}
		prefixes, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(nic.UID))
		Expect(err).NotTo(HaveOccurred())
		Expect(prefixes.Items).To(HaveLen(2))
		underlays := make(map[netip.Prefix]netip.Addr)
		for _, p := range prefixes.Items {
			underlays[p.Spec.Prefix] = *p.Spec.UnderlayRoute
		}
		Expect(underlays).To(HaveKey(prefix))
		Expect(underlays).To(HaveKey(secondPrefix))
		underlay := underlays[prefix]
		if excludeTargets {
			// Synthetic retained targets model installation under an earlier,
			// permissive policy; neither deletion path may filter them now.
			Expect(preferredNetwork.Contains(net.IP(underlay.AsSlice()))).To(BeFalse())
			Expect(preferredNetwork.Contains(net.IP(underlays[secondPrefix].AsSlice()))).To(BeFalse())
			assertTargets(lb)
			assertTargets(secondLB)
			addTarget(lb, underlay)
			addTarget(secondLB, underlays[secondPrefix])
		}
		assertTargets(lb, underlay)
		assertTargets(secondLB, underlays[secondPrefix])

		// Synthetic targets with the same underlay make an incorrectly selected
		// LB observable: cleanup must match both the VNI and the VIP.
		addTarget(differentVIP, underlay)
		addTarget(differentVNI, underlay)
		assertAnnouncements := func(expected bool) {
			GinkgoHelper()
			for p, ul := range underlays {
				Expect(localRoutes.IsRouteAnnounced(ctx, localVNI, metalbond.Destination{Prefix: p}, metalbond.NextHop{
					TargetAddress: ul, TargetHopType: mbproto.NextHopType_LOADBALANCER_TARGET,
				})).To(Equal(expected))
			}
		}
		assertAnnouncements(true)

		By("preparing NIC cleanup with a " + cacheState + " LB cache")
		if cacheState != "valid" {
			log := ctrl.Log.WithName("nic-cleanup-cache-test")
			nicReconciler.MetalnetCache = internal.NewMetalnetCache(&log)
			if cacheState == "wrong-UID" {
				Expect(nicReconciler.MetalnetCache.AddLoadBalancerServer(localVNI, vip, differentVIP.UID)).To(Succeed())
			}
		} else {
			uid, ok := nicReconciler.MetalnetCache.GetLoadBalancerServer(localVNI, vip)
			Expect(ok).To(BeTrue())
			Expect(uid).To(Equal(lb.UID))
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
		if deleteNIC {
			Expect(k8sClient.Delete(ctx, nic)).To(Succeed())
		} else {
			base := nic.DeepCopy()
			nic.Spec.LoadBalancerTargets = nil
			if changedNetworkRef {
				By("changing the desired Network to VNI 952 while dpservice retains 951")
				nic.Spec.NetworkRef = corev1.LocalObjectReference{Name: anotherNetwork.Name}
			}
			Expect(k8sClient.Patch(ctx, nic, client.MergeFrom(base))).To(Succeed())
		}
		tracker := &lbListTrackingClient{Client: dpdkClient}
		nicReconciler.DPDK = tracker
		DeferCleanup(func() { nicReconciler.DPDK = dpdkClient })
		if changedNetworkRef {
			By("rejecting the unsupported migration and retaining installed state")
			Expect(reconcileObject(ctx, nicReconciler, nic)).To(MatchError(And(
				ContainSubstring("VNI change from 951 to 952 is not supported"),
				ContainSubstring("delete and recreate"),
			)))
			assertTargets(lb, underlay)
			assertTargets(secondLB, underlays[secondPrefix])
			assertTargets(differentVIP, underlay)
			assertTargets(differentVNI, underlay)
			assertAnnouncements(true)
			retained, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(nic.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(retained.Items).To(HaveLen(2))
			installedNIC, err := dpdkClient.GetInterface(ctx, string(nic.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(installedNIC.Spec.VNI).To(Equal(uint32(localVNI)))
			Expect(localRoutes.IsRouteAnnounced(ctx, otherVNI, metalbond.Destination{
				Prefix: NetIPAddrPrefix(nic.Spec.IPs[0].Addr),
			}, metalbond.NextHop{
				TargetAddress: *installedNIC.Spec.UnderlayRoute, TargetHopType: mbproto.NextHopType_STANDARD,
			})).To(BeFalse(), "no routes may be added in the new VNI before rejecting migration")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
			Expect(nic.Status.State).To(Equal(metalnetv1alpha1.NetworkInterfaceStateError))
			Expect(nic.Finalizers).To(ContainElement(networkInterfaceFinalizer))
			return
		}
		if failLookup {
			By("failing the shared lookup before any LB cleanup")
			tracker.listErr = errors.New("injected LB lookup failure")
			Expect(reconcileObject(ctx, nicReconciler, nic)).To(MatchError(ContainSubstring(tracker.listErr.Error())))
			Expect(tracker.listCalls).To(Equal(1))
			retained, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(nic.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(retained.Items).To(HaveLen(2))
			for _, p := range retained.Items {
				Expect(*p.Spec.UnderlayRoute).To(Equal(underlays[p.Spec.Prefix]))
			}
			assertTargets(lb, underlay)
			assertTargets(secondLB, underlays[secondPrefix])
			assertAnnouncements(true)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
			Expect(nic.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(nic.Finalizers).To(ContainElement(networkInterfaceFinalizer))
			tracker.listErr = nil
			tracker.listCalls = 0
		}
		Expect(reconcileObject(ctx, nicReconciler, nic)).To(Succeed())
		if deleteNIC {
			Expect(tracker.listCalls).To(Equal(1), "all retained prefixes must share one LB listing")
		}

		By("checking that only the intended targets and announcements were removed")
		assertTargets(lb)
		assertTargets(secondLB)
		assertTargets(differentVIP, underlay)
		assertTargets(differentVNI, underlay)
		assertAnnouncements(false)
		if deleteNIC {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), &metalnetv1alpha1.NetworkInterface{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "NIC finalizer must be released")
			_, err = dpdkClient.GetInterface(ctx, string(nic.UID))
			Expect(dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND)).To(BeTrue())
		} else {
			prefixes, err := dpdkClient.ListLoadBalancerPrefixes(ctx, string(nic.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(prefixes.Items).To(BeEmpty())
			installedNIC, err := dpdkClient.GetInterface(ctx, string(nic.UID))
			Expect(err).NotTo(HaveOccurred(), "dropping a target must preserve the NIC")
			if changedNetworkRef {
				Expect(installedNIC.Spec.VNI).To(Equal(uint32(localVNI)))
			}
		}

		By("skipping LB lookup when the NIC has no prefixes or is already gone")
		tracker.listCalls = 0
		tracker.listErr = errors.New("LB listing must not be called")
		Expect(nicReconciler.deleteLBTargets(ctx, ctrl.Log, nic, localVNI)).To(Succeed())
		Expect(tracker.listCalls).To(BeZero())
	},
		Entry("target removed with a valid cache", false, "valid", false, false, false),
		Entry("target removed with an empty cache", false, "empty", false, false, false),
		Entry("target removed with a wrong-UID cache", false, "wrong-UID", false, false, false),
		Entry("NIC deleted with a valid cache", true, "valid", false, false, false),
		Entry("NIC deleted with an empty cache", true, "empty", false, false, false),
		Entry("NIC deleted with a wrong-UID cache", true, "wrong-UID", false, false, false),
		Entry("NIC deletion retries after an LB lookup failure", true, "empty", true, false, false),
		Entry("target removed despite an excluding filter", false, "valid", false, true, false),
		Entry("NIC deleted despite an excluding filter", true, "valid", false, true, false),
		Entry("retained target removed after NetworkRef changes", false, "valid", false, false, true),
	)

	// With desired VIP B but installed VIP A, deletion must withdraw A's hop,
	// remove the LB/cache entry and release its finalizer, preserving another
	// LB advertising A from a different VNI.
	It("deletes the installed LB frontend after its desired VIP changes", func() {
		lb := makeLB("delete-installed-lb", vip, localNetwork)
		anotherNetwork := makeNetwork("delete-other-network", otherVNI)
		otherLB := makeLB("delete-other-lb", vip, anotherNetwork)
		installed, err := dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(err).NotTo(HaveOccurred())
		otherInstalled, err := dpdkClient.GetLoadBalancer(ctx, string(otherLB.UID))
		Expect(err).NotTo(HaveOccurred())
		oldDest := metalbond.Destination{Prefix: netip.MustParsePrefix(vip + "/32")}
		newDest := metalbond.Destination{Prefix: netip.MustParsePrefix(otherVIP + "/32")}
		oldHop := metalbond.NextHop{TargetAddress: *installed.Spec.UnderlayRoute}
		otherHop := metalbond.NextHop{TargetAddress: *otherInstalled.Spec.UnderlayRoute}
		publicVNI := metalbond.VNI(defaultRouterAddr.PublicVNI)
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, oldDest, oldHop)).To(BeTrue())
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, oldDest, otherHop)).To(BeTrue())

		By("changing only the Kubernetes VIP, leaving the installed frontend unchanged")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lb), lb)).To(Succeed())
		base := lb.DeepCopy()
		lb.Spec.IP = metalnetv1alpha1.MustParseIP(otherVIP)
		Expect(k8sClient.Patch(ctx, lb, client.MergeFrom(base))).To(Succeed())
		uid, ok := localCache.GetLoadBalancerServer(localVNI, vip)
		Expect(ok).To(BeTrue())
		Expect(uid).To(Equal(lb.UID))
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, newDest, oldHop)).To(BeFalse())

		By("deleting the LB without reconciling the VIP change")
		Expect(k8sClient.Delete(ctx, lb)).To(Succeed())
		Expect(reconcileObject(ctx, lbReconciler, lb)).To(Succeed())
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, oldDest, oldHop)).To(BeFalse())
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, newDest, oldHop)).To(BeFalse())
		Expect(localRoutes.IsRouteAnnounced(ctx, publicVNI, oldDest, otherHop)).To(BeTrue())
		_, err = dpdkClient.GetLoadBalancer(ctx, string(lb.UID))
		Expect(dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND)).To(BeTrue())
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(lb), &metalnetv1alpha1.LoadBalancer{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "LB finalizer must be released")
		_, ok = localCache.GetLoadBalancerServer(localVNI, vip)
		Expect(ok).To(BeFalse())
		_, ok = localCache.GetLoadBalancerServer(localVNI, otherVIP)
		Expect(ok).To(BeFalse())
		uid, ok = localCache.GetLoadBalancerServer(otherVNI, vip)
		Expect(ok).To(BeTrue())
		Expect(uid).To(Equal(otherLB.UID))
		_, err = dpdkClient.GetLoadBalancer(ctx, string(otherLB.UID))
		Expect(err).NotTo(HaveOccurred(), "another LB with the same VIP must be preserved")
	})
})

// The shared alias/LB-prefix lookup must distinguish identical addresses with
// different lengths, regardless of list order. These are synthetic prefix lists.
var _ = Describe("Prefix underlay lookup", Label("prefix"), func() {
	DescribeTable("matches the complete prefix", func(broad, host, missing string) {
		broadPrefix := netip.MustParsePrefix(broad)
		hostPrefix := netip.MustParsePrefix(host)
		missingPrefix := netip.MustParsePrefix(missing)
		broadUnderlay := netip.MustParseAddr("2001:db8:1::1")
		hostUnderlay := netip.MustParseAddr("2001:db8:1::2")
		broadEntry := dpdkapi.Prefix{Spec: dpdkapi.PrefixSpec{Prefix: broadPrefix, UnderlayRoute: &broadUnderlay}}
		hostEntry := dpdkapi.Prefix{Spec: dpdkapi.PrefixSpec{Prefix: hostPrefix, UnderlayRoute: &hostUnderlay}}

		for _, list := range [][]dpdkapi.Prefix{{broadEntry, hostEntry}, {hostEntry, broadEntry}} {
			for _, entry := range list {
				underlay, err := getUnderlayRouteFromPrefixesList(list, entry.Spec.Prefix)
				Expect(err).NotTo(HaveOccurred())
				Expect(underlay).To(Equal(*entry.Spec.UnderlayRoute),
					"lookup of %s with %s listed first", entry.Spec.Prefix, list[0].Spec.Prefix)
			}
			underlay, err := getUnderlayRouteFromPrefixesList(list, missingPrefix)
			Expect(err).To(MatchError(ContainSubstring(missingPrefix.String())))
			Expect(underlay).To(Equal(netip.Addr{}))
		}

		underlay, err := getUnderlayRouteFromPrefixesList(nil, hostPrefix)
		Expect(err).To(MatchError(ContainSubstring(hostPrefix.String())))
		Expect(underlay).To(Equal(netip.Addr{}))
	},
		Entry("IPv4", "10.0.0.0/24", "10.0.0.0/32", "10.0.0.0/25"),
	)
})
