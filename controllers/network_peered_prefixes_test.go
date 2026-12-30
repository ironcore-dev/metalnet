// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"net/netip"

	dpdkapi "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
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
	. "sigs.k8s.io/controller-runtime/pkg/envtest/komega"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type failSecondDisallowedRouteDeleteClient struct {
	dpdkclient.Client
	localVNI           uint32
	disallowedPrefixes map[string]struct{}
	failureEnabled     bool
	deleteCalls        int
}

func (c *failSecondDisallowedRouteDeleteClient) DeleteRoute(
	ctx context.Context,
	vni uint32,
	prefix *netip.Prefix,
	ignoredErrors ...[]uint32,
) (*dpdkapi.Route, error) {
	if c.failureEnabled && vni == c.localVNI && prefix != nil {
		if _, disallowed := c.disallowedPrefixes[prefix.String()]; disallowed {
			c.deleteCalls++
			if c.deleteCalls == 2 {
				return nil, errors.New("injected disallowed-route deletion failure")
			}
		}
	}
	return c.Client.DeleteRoute(ctx, vni, prefix, ignoredErrors...)
}

var _ = Describe("Network peering prefix policies", Label("network"), func() {
	ctx := SetupContext()
	ns := SetupTest(ctx)

	var (
		localNet   *metalnetv1alpha1.Network
		localIface *metalnetv1alpha1.NetworkInterface
		localVNI   int32
		peerVNI    int32
		hop        metalbond.NextHop
	)

	BeforeEach(func() {
		localVNI = 17100
		peerVNI = 17101

		localNet = &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "peering-prefix-policy",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkSpec{
				ID:        localVNI,
				PeeredIDs: []int32{peerVNI},
			},
		}
		Expect(k8sClient.Create(ctx, localNet)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, localNet))).To(Succeed())
			Expect(networkReconcile(ctx, *localNet)).To(Succeed())
		})

		localIface = &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "peering-prefix-policy-interface",
				Namespace: ns.Name,
			},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: localNet.Name},
				NodeName:   &testNode,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs:        []metalnetv1alpha1.IP{{Addr: netip.MustParseAddr("10.171.0.1")}},
			},
		}
		Expect(k8sClient.Create(ctx, localIface)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, localIface))).To(Succeed())
			Expect(ifaceReconcile(ctx, *localIface)).To(Succeed())
		})
		Expect(ifaceReconcile(ctx, *localIface)).To(Succeed())

		hop = metalbond.NextHop{
			TargetAddress: netip.MustParseAddr("::1"),
			TargetVNI:     mb.VNI(peerVNI),
			TargetHopType: mbproto.NextHopType_STANDARD,
		}
	})

	setPolicy := func(prefixes ...string) {
		GinkgoHelper()
		allowed := make([]metalnetv1alpha1.IPPrefix, 0, len(prefixes))
		for _, prefix := range prefixes {
			allowed = append(allowed, metalnetv1alpha1.IPPrefix{Prefix: netip.MustParsePrefix(prefix)})
		}

		base := localNet.DeepCopy()
		localNet.Spec.PeeredPrefixes = []metalnetv1alpha1.PeeredPrefix{{
			ID:       peerVNI,
			Prefixes: allowed,
		}}
		Expect(k8sClient.Patch(ctx, localNet, client.MergeFrom(base))).To(Succeed())
		Expect(networkReconcile(ctx, *localNet)).To(Succeed())
	}

	announce := func(prefix string) metalbond.Destination {
		GinkgoHelper()
		destination := metalbond.Destination{Prefix: netip.MustParsePrefix(prefix)}
		Expect(metalbondRouteUtil.AnnounceRoute(ctx, mb.VNI(peerVNI), destination, hop)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			if metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(peerVNI), destination, hop) {
				Expect(metalbondRouteUtil.WithdrawRoute(ctx, mb.VNI(peerVNI), destination, hop)).To(Succeed())
			}
		})
		return destination
	}

	hasImportedRoute := func(prefix string) bool {
		GinkgoHelper()
		routes, err := dpdkClient.ListRoutes(ctx, uint32(localVNI))
		Expect(err).NotTo(HaveOccurred())
		for _, route := range routes.Items {
			if route.Spec.Prefix != nil && route.Spec.Prefix.String() == prefix &&
				route.Spec.NextHop != nil && route.Spec.NextHop.VNI == uint32(peerVNI) {
				return true
			}
		}
		return false
	}

	expectImport := func(prefix string, wanted bool) {
		GinkgoHelper()
		Eventually(func() bool {
			return hasImportedRoute(prefix)
		}).Should(Equal(wanted), "import of %s into VNI %d", prefix, localVNI)
	}

	It("revokes only newly disallowed routes when allowed prefixes are narrowed", func() {
		const (
			keptPrefix      = "10.90.0.10/32"
			revokedPrefix   = "10.90.0.200/32"
			unrelatedPrefix = "10.90.1.10/32"
		)

		By("allowing a /24 and importing only its matching routes")
		setPolicy("10.90.0.0/24")
		for _, prefix := range []string{keptPrefix, revokedPrefix, unrelatedPrefix} {
			announce(prefix)
		}
		expectImport(keptPrefix, true)
		expectImport(revokedPrefix, true)
		expectImport(unrelatedPrefix, false)

		By("preserving both allowed imports during an unchanged reconciliation")
		Expect(networkReconcile(ctx, *localNet)).To(Succeed())
		Expect(hasImportedRoute(keptPrefix)).To(BeTrue())
		Expect(hasImportedRoute(revokedPrefix)).To(BeTrue())

		By("narrowing the policy without changing the peer ID or withdrawing the routes")
		setPolicy("10.90.0.0/25")

		By("revoking only the address outside the new /25")
		expectImport(revokedPrefix, false)
		Expect(hasImportedRoute(keptPrefix)).To(BeTrue(), "the still-allowed route must not be removed")
		Expect(hasImportedRoute(unrelatedPrefix)).To(BeFalse())
		Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
			metalnetv1alpha1.NetworkPeeringStatus{ID: peerVNI, State: metalnetv1alpha1.NetworkPeeringStateReady},
		)))
		Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
	})

	It("imports newly eligible stored routes when allowed prefixes are widened", func() {
		const (
			initiallyAllowed = "10.91.0.10/32"
			newlyAllowed     = "10.91.0.200/32"
		)

		By("allowing only a /25 and storing routes both inside and outside it")
		setPolicy("10.91.0.0/25")
		announce(initiallyAllowed)
		storedAnnouncement := announce(newlyAllowed)
		expectImport(initiallyAllowed, true)
		expectImport(newlyAllowed, false)

		By("widening the policy without another announcement")
		Expect(metalbondRouteUtil.IsRouteAnnounced(ctx, mb.VNI(peerVNI), storedAnnouncement, hop)).To(BeTrue())
		setPolicy("10.91.0.0/24")

		By("replaying the stored route that now matches the /24")
		expectImport(newlyAllowed, true)
		Expect(hasImportedRoute(initiallyAllowed)).To(BeTrue())
		Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
	})

	It("finishes disallowed-route cleanup after a partial failure", func() {
		const (
			keptPrefix     = "10.92.0.10/32"
			revokedPrefixA = "10.92.0.200/32"
			revokedPrefixB = "10.92.0.201/32"
		)

		By("importing one allowed and two subsequently disallowed routes")
		setPolicy("10.92.0.0/24")
		for _, prefix := range []string{keptPrefix, revokedPrefixA, revokedPrefixB} {
			announce(prefix)
			expectImport(prefix, true)
		}

		faultClient := &failSecondDisallowedRouteDeleteClient{
			Client:   dpdkClient,
			localVNI: uint32(localVNI),
			disallowedPrefixes: map[string]struct{}{
				revokedPrefixA: {},
				revokedPrefixB: {},
			},
			failureEnabled: true,
		}
		logger := log.Log
		failingMBClient := metalbond.NewMetalnetClient(
			&logger,
			faultClient,
			metalnetCache,
			&defaultRouterAddr,
			metalbond.ClientOptions{RouteDriftDetection: true},
		)

		By("narrowing the policy and interrupting cleanup after one deletion")
		base := localNet.DeepCopy()
		localNet.Spec.PeeredPrefixes = []metalnetv1alpha1.PeeredPrefix{{
			ID: peerVNI,
			Prefixes: []metalnetv1alpha1.IPPrefix{
				{Prefix: netip.MustParsePrefix("10.92.0.0/25")},
			},
		}}
		Expect(k8sClient.Patch(ctx, localNet, client.MergeFrom(base))).To(Succeed())
		Expect(networkReconcileWithClients(ctx, *localNet, metalbondRouteUtil, failingMBClient)).To(
			MatchError(ContainSubstring("injected disallowed-route deletion failure")),
		)
		Expect(faultClient.deleteCalls).To(Equal(2))

		remainingRevokedRoutes := make([]string, 0, 2)
		for _, prefix := range []string{revokedPrefixA, revokedPrefixB} {
			if hasImportedRoute(prefix) {
				remainingRevokedRoutes = append(remainingRevokedRoutes, prefix)
			}
		}
		Expect(remainingRevokedRoutes).To(HaveLen(1), "cleanup must have partially succeeded")
		Expect(hasImportedRoute(keptPrefix)).To(BeTrue())
		Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
			metalnetv1alpha1.NetworkPeeringStatus{ID: peerVNI, State: metalnetv1alpha1.NetworkPeeringStateError},
		)))
		Expect(metalnetCache.GetPendingPeeredVNIs(uint32(localVNI)).UnsortedList()).To(ContainElement(uint32(peerVNI)))

		By("retrying the unchanged policy and completing the interrupted cleanup")
		faultClient.failureEnabled = false
		Expect(networkReconcileWithClients(ctx, *localNet, metalbondRouteUtil, failingMBClient)).To(Succeed())
		expectImport(revokedPrefixA, false)
		expectImport(revokedPrefixB, false)
		Expect(hasImportedRoute(keptPrefix)).To(BeTrue())
		Eventually(Object(localNet)).Should(HaveField("Status.Peerings", ConsistOf(
			metalnetv1alpha1.NetworkPeeringStatus{ID: peerVNI, State: metalnetv1alpha1.NetworkPeeringStateReady},
		)))
		Expect(metalbondRouteUtil.IsSubscribed(ctx, mb.VNI(peerVNI))).To(BeTrue())
	})
})
