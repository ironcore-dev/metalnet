// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	metalnetapply "github.com/ironcore-dev/metalnet/api/v1alpha1/applyconfiguration/api/v1alpha1"
	metalnetclient "github.com/ironcore-dev/metalnet/client"
	"github.com/ironcore-dev/metalnet/keyexchange"
)

// These specs run the NetworkEncryptionReconciler in a manager of its own, against a fake Key exchange.
// They observe it through the Kubernetes API and the calls the Key exchange receives.

const (
	encNode       = "enc-node"
	otherNode     = "other-node"
	encTimeout    = 10 * time.Second
	encPolling    = 50 * time.Millisecond
	encConsistent = time.Second
)

var _ = Describe("Encryption of a Network", Label("encryption"), func() {
	ctx := context.Background()
	var (
		ns          *corev1.Namespace
		stopManager func()
	)

	BeforeEach(func() {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "enc-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		stopManager = func() {}
		DeferCleanup(func() {
			stopManager()
			// what a spec leaves, finalizers included
			networks := &metalnetv1alpha1.NetworkList{}
			Expect(k8sClient.List(ctx, networks, client.InNamespace(ns.Name))).To(Succeed())
			for i := range networks.Items {
				network := &networks.Items[i]
				base := network.DeepCopy()
				network.Finalizers = nil
				Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, network, client.MergeFrom(base)))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, network))).To(Succeed())
			}
			Expect(k8sClient.DeleteAllOf(ctx, &metalnetv1alpha1.NetworkInterface{}, client.InNamespace(ns.Name))).To(Succeed())
		})
	})

	// startManager runs the reconciler as metalnet does: with the reset first if there is a Key exchange.
	startManager := func(keyExchange keyexchange.Client) {
		GinkgoHelper()
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                 scheme.Scheme,
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(metalnetclient.SetupNetworkInterfaceNetworkRefNameFieldIndexer(ctx, mgr.GetFieldIndexer())).To(Succeed())
		r := &NetworkEncryptionReconciler{Client: mgr.GetClient(), KeyExchange: keyExchange, NodeName: encNode}
		if keyExchange != nil {
			Expect(r.ResetStatus(ctx, mgr.GetAPIReader())).To(Succeed())
		}
		Expect(r.SetupWithManager(mgr)).To(Succeed())

		mgrCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mgrCtx) }()
		stopManager = func() {
			cancel()
			Eventually(done, encTimeout).Should(Receive(BeNil()))
			stopManager = func() {}
		}
	}

	newNetwork := func(vni int32, encrypt bool) *metalnetv1alpha1.Network {
		GinkgoHelper()
		network := &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("net-%d", vni), Namespace: ns.Name},
			Spec:       metalnetv1alpha1.NetworkSpec{ID: vni, Encrypt: encrypt},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())
		return network
	}

	newInterface := func(network *metalnetv1alpha1.Network, name, node string, encrypt bool) *metalnetv1alpha1.NetworkInterface {
		GinkgoHelper()
		nic := &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: network.Name},
				NodeName:   &node,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs:        []metalnetv1alpha1.IP{{Addr: netip.MustParseAddr("10.33.0.1")}},
				Encrypt:    encrypt,
			},
		}
		Expect(k8sClient.Create(ctx, nic)).To(Succeed())
		return nic
	}

	setEncrypt := func(network *metalnetv1alpha1.Network, encrypt bool) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(network), network)).To(Succeed())
		base := network.DeepCopy()
		network.Spec.Encrypt = encrypt
		Expect(k8sClient.Patch(ctx, network, client.MergeFrom(base))).To(Succeed())
	}

	// entry is this node's entry in the Network's status, nil if there is none.
	entry := func(network *metalnetv1alpha1.Network) func() *metalnetv1alpha1.NetworkEncryptionStatus {
		return func() *metalnetv1alpha1.NetworkEncryptionStatus {
			current := &metalnetv1alpha1.Network{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(network), current)).To(Succeed())
			for i := range current.Status.Encryption {
				if current.Status.Encryption[i].NodeName == encNode {
					return &current.Status.Encryption[i]
				}
			}
			return nil
		}
	}
	state := func(s metalnetv1alpha1.EncryptionState, message string) *metalnetv1alpha1.NetworkEncryptionStatus {
		return &metalnetv1alpha1.NetworkEncryptionStatus{NodeName: encNode, State: s, Message: message}
	}

	finalizers := func(network *metalnetv1alpha1.Network) func() []string {
		return func() []string {
			current := &metalnetv1alpha1.Network{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(network), current); err != nil {
				return nil
			}
			return current.Finalizers
		}
	}
	finalizer := "networking.metalnet.ironcore.dev/encryption-" + encNode

	// writeOtherEntry writes the entry of another node, as its metalnet does.
	writeOtherEntry := func(network *metalnetv1alpha1.Network, s metalnetv1alpha1.EncryptionState) {
		GinkgoHelper()
		other := metalnetapply.Network(network.Name, network.Namespace).WithStatus(metalnetapply.NetworkStatus().WithEncryption(
			metalnetapply.NetworkEncryptionStatus().WithNodeName(otherNode).WithState(s)))
		Expect(k8sClient.Status().Apply(ctx, other, client.FieldOwner("metalnet-"+otherNode))).To(Succeed())
	}
	otherEntry := func(network *metalnetv1alpha1.Network) metalnetv1alpha1.NetworkEncryptionStatus {
		GinkgoHelper()
		current := &metalnetv1alpha1.Network{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(network), current)).To(Succeed())
		for _, e := range current.Status.Encryption {
			if e.NodeName == otherNode {
				return e
			}
		}
		return metalnetv1alpha1.NetworkEncryptionStatus{}
	}

	call := func(method string, vni int32) keyExchangeCall {
		return keyExchangeCall{Method: method, VNI: uint32(vni)}
	}

	Describe("with a Key exchange", func() {
		var keyExchange *fakeKeyExchange

		BeforeEach(func() {
			keyExchange = newFakeKeyExchange()
			startManager(keyExchange)
		})

		It("subscribes while an interface of this node is in an encrypting Network, and unsubscribes when the last one leaves", func() {
			network := newNetwork(3300, true)
			Consistently(keyExchange.recorded, encConsistent, encPolling).Should(BeEmpty())

			first := newInterface(network, "vm1", encNode, false)
			second := newInterface(network, "vm2", encNode, false)
			Eventually(keyExchange.recorded, encTimeout, encPolling).Should(ContainElement(call("Subscribe", 3300)))
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))
			Expect(finalizers(network)()).To(ContainElement(finalizer))

			Expect(k8sClient.Delete(ctx, first)).To(Succeed())
			Consistently(func() bool { return keyExchange.subscribed(3300) }, encConsistent, encPolling).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, second)).To(Succeed())
			Eventually(func() bool { return keyExchange.subscribed(3300) }, encTimeout, encPolling).Should(BeFalse())
			Eventually(entry(network), encTimeout, encPolling).Should(BeNil())
			Eventually(finalizers(network), encTimeout, encPolling).ShouldNot(ContainElement(finalizer))
		})

		It("follows Network.spec.encrypt", func() {
			network := newNetwork(3301, false)
			newInterface(network, "vm", encNode, false)

			setEncrypt(network, true)
			Eventually(func() bool { return keyExchange.subscribed(3301) }, encTimeout, encPolling).Should(BeTrue())
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))

			setEncrypt(network, false)
			Eventually(func() bool { return keyExchange.subscribed(3301) }, encTimeout, encPolling).Should(BeFalse())
			Eventually(entry(network), encTimeout, encPolling).Should(BeNil())
			Eventually(finalizers(network), encTimeout, encPolling).ShouldNot(ContainElement(finalizer))
		})

		It("makes no calls and writes nothing for a Network that does not encrypt, or whose interfaces are elsewhere", func() {
			plain := newNetwork(3302, false)
			newInterface(plain, "vm", encNode, true)
			elsewhere := newNetwork(3303, true)
			newInterface(elsewhere, "vm-elsewhere", otherNode, true)

			Consistently(keyExchange.recorded, encConsistent, encPolling).Should(BeEmpty())
			for _, network := range []*metalnetv1alpha1.Network{plain, elsewhere} {
				Expect(entry(network)()).To(BeNil())
				Expect(finalizers(network)()).NotTo(ContainElement(finalizer))
			}
		})

		It("writes the entry of exactly the VNI a key status change names, with its message", func() {
			network := newNetwork(3304, true)
			newInterface(network, "vm", encNode, false)
			bystander := newNetwork(3305, true)
			newInterface(bystander, "vm-bystander", encNode, false)
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))
			Eventually(entry(bystander), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))

			keyExchange.setKeyStatus(3304, false, "error installing for fc00:3::")
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "error installing for fc00:3::")))

			keyExchange.setKeyStatus(3304, true, "")
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStateReady, "")))
			Expect(entry(bystander)()).To(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))

			By("going back to Pending when the keys are gone")
			keyExchange.setKeyStatus(3304, false, "")
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))
		})

		It("unsubscribes a deleted Network before it is gone", func() {
			network := newNetwork(3306, true)
			newInterface(network, "vm", encNode, false)
			Eventually(finalizers(network), encTimeout, encPolling).Should(ContainElement(finalizer))

			keyExchange.setUnsubscribeErr(errors.New("not connected"))
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Eventually(keyExchange.recorded, encTimeout, encPolling).Should(ContainElement(call("Unsubscribe", 3306)))
			Consistently(finalizers(network), encConsistent, encPolling).Should(ContainElement(finalizer))

			keyExchange.setUnsubscribeErr(nil)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(network), &metalnetv1alpha1.Network{})
			}, 2*encTimeout, encPolling).Should(Satisfy(func(err error) bool { return client.IgnoreNotFound(err) == nil && err != nil }))
		})

		It("only touches its own entry, and a status write of another node calls nothing", func() {
			network := newNetwork(3307, true)
			newInterface(network, "vm", encNode, false)
			Eventually(entry(network), encTimeout, encPolling).ShouldNot(BeNil())
			Eventually(keyExchange.recorded, encTimeout, encPolling).ShouldNot(BeEmpty())
			time.Sleep(encConsistent)

			calls := len(keyExchange.recorded())
			writeOtherEntry(network, metalnetv1alpha1.EncryptionStateReady)
			Consistently(func() int { return len(keyExchange.recorded()) }, encConsistent, encPolling).Should(Equal(calls))

			setEncrypt(network, false)
			Eventually(entry(network), encTimeout, encPolling).Should(BeNil())
			Expect(otherEntry(network).State).To(Equal(metalnetv1alpha1.EncryptionStateReady))
		})

		It("unsubscribes after a restart a VNI its process never subscribed, from the finalizer alone", func() {
			network := newNetwork(3308, true)
			newInterface(network, "vm", encNode, false)
			Eventually(finalizers(network), encTimeout, encPolling).Should(ContainElement(finalizer))

			stopManager()
			setEncrypt(network, false)
			restarted := newFakeKeyExchange()
			startManager(restarted)
			Eventually(finalizers(network), encTimeout, encPolling).ShouldNot(ContainElement(finalizer))
			Expect(restarted.recorded()).To(And(ContainElement(call("Unsubscribe", 3308)), HaveEach(call("Unsubscribe", 3308))))
			Eventually(entry(network), encTimeout, encPolling).Should(BeNil())
		})

		It("does not trust a Ready from before a restart, and its own writes come after the reset", func() {
			network := newNetwork(3309, true)
			newInterface(network, "vm", encNode, false)
			Eventually(entry(network), encTimeout, encPolling).ShouldNot(BeNil())
			keyExchange.setKeyStatus(3309, true, "")
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStateReady, "")))
			writeOtherEntry(network, metalnetv1alpha1.EncryptionStateReady)

			By("restarting with keys not confirmed yet")
			stopManager()
			restarted := newFakeKeyExchange()
			startManager(restarted)
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStatePending, "")))
			Expect(otherEntry(network).State).To(Equal(metalnetv1alpha1.EncryptionStateReady))

			By("restarting with keys the Key exchange confirms at once")
			stopManager()
			confirmed := newFakeKeyExchange()
			confirmed.status[3309] = fakeKeyStatus{ready: true}
			startManager(confirmed)
			Eventually(entry(network), encTimeout, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStateReady, "")))
			Consistently(entry(network), encConsistent, encPolling).Should(Equal(state(metalnetv1alpha1.EncryptionStateReady, "")))
		})
	})

	Describe("without a Key exchange", func() {
		BeforeEach(func() {
			startManager(nil)
		})

		It("says Unsupported where encryption is asked of this node, and nothing once it is not", func() {
			network := newNetwork(3310, true)
			Consistently(entry(network), encConsistent, encPolling).Should(BeNil())

			newInterface(network, "vm", encNode, false)
			Eventually(entry(network), encTimeout, encPolling).Should(HaveField("State", metalnetv1alpha1.EncryptionStateUnsupported))
			Expect(finalizers(network)()).NotTo(ContainElement(finalizer))

			setEncrypt(network, false)
			Eventually(entry(network), encTimeout, encPolling).Should(BeNil())
		})

		It("writes nothing for a Network that does not encrypt", func() {
			network := newNetwork(3311, false)
			newInterface(network, "vm", encNode, true)
			Consistently(entry(network), encConsistent, encPolling).Should(BeNil())
		})
	})
})
