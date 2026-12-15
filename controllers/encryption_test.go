// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"net/netip"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	"github.com/ironcore-dev/metalnet/keyexchange"
)

var _ = Describe("Encryption of a NetworkInterface", Label("encryption"), func() {
	ctx := context.Background()
	ns := SetupTest(ctx)
	var network *metalnetv1alpha1.Network

	BeforeEach(func() {
		network = &metalnetv1alpha1.Network{
			ObjectMeta: metav1.ObjectMeta{Name: "enc-network", Namespace: ns.Name},
			Spec:       metalnetv1alpha1.NetworkSpec{ID: 3200},
		}
		Expect(k8sClient.Create(ctx, network)).To(Succeed())
		Expect(networkReconcile(ctx, *network)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, network)).To(Succeed())
			Expect(networkReconcile(ctx, *network)).To(Succeed())
		})
	})

	newInterface := func(encrypt bool, keyExchange keyexchange.Client) *metalnetv1alpha1.NetworkInterface {
		GinkgoHelper()
		nic := &metalnetv1alpha1.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{Name: "enc-vm", Namespace: ns.Name},
			Spec: metalnetv1alpha1.NetworkInterfaceSpec{
				NetworkRef: corev1.LocalObjectReference{Name: network.Name},
				NodeName:   &testNode,
				IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
				IPs:        []metalnetv1alpha1.IP{{Addr: netip.MustParseAddr("10.32.0.1")}},
				Encrypt:    encrypt,
			},
		}
		Expect(k8sClient.Create(ctx, nic)).To(Succeed())
		Expect(ifaceReconcileWith(ctx, *nic, keyExchange)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, nic)).To(Succeed())
			Expect(ifaceReconcileWith(ctx, *nic, keyExchange)).To(Succeed())
		})
		return nic
	}

	setEncrypt := func(nic *metalnetv1alpha1.NetworkInterface, encrypt bool, keyExchange keyexchange.Client) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
		base := nic.DeepCopy()
		nic.Spec.Encrypt = encrypt
		Expect(k8sClient.Patch(ctx, nic, client.MergeFrom(base))).To(Succeed())
		Expect(ifaceReconcileWith(ctx, *nic, keyExchange)).To(Succeed())
	}

	// observed is what the interface's status and dpservice say.
	type observed struct {
		state      metalnetv1alpha1.NetworkInterfaceState
		encryption metalnetv1alpha1.EncryptionState
		flag       bool
	}
	observe := func(nic *metalnetv1alpha1.NetworkInterface) observed {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nic), nic)).To(Succeed())
		iface, err := dpdkClient.GetInterface(ctx, string(nic.UID))
		Expect(err).NotTo(HaveOccurred())
		return observed{state: nic.Status.State, encryption: nic.Status.Encryption, flag: iface.Spec.Encrypt}
	}
	ready := metalnetv1alpha1.NetworkInterfaceStateReady

	It("creates the interface with its flag, and switches it live, with the status following dpservice", func() {
		keyExchange := newFakeKeyExchange()
		nic := newInterface(true, keyExchange)
		Expect(observe(nic)).To(Equal(observed{state: ready, encryption: metalnetv1alpha1.EncryptionStateReady, flag: true}))

		setEncrypt(nic, false, keyExchange)
		Expect(observe(nic)).To(Equal(observed{state: ready}))

		setEncrypt(nic, true, keyExchange)
		Expect(observe(nic)).To(Equal(observed{state: ready, encryption: metalnetv1alpha1.EncryptionStateReady, flag: true}))
		Expect(keyExchange.recorded()).To(BeEmpty(), "an interface asks nothing of the Key exchange")
	})

	It("is Unsupported without a Key exchange, and keeps its traffic as its flag in dpservice is never switched", func() {
		nic := newInterface(true, nil)
		Expect(observe(nic)).To(Equal(observed{state: ready, encryption: metalnetv1alpha1.EncryptionStateUnsupported}))

		setEncrypt(nic, false, nil)
		Expect(observe(nic)).To(Equal(observed{state: ready}))

		setEncrypt(nic, true, nil)
		Expect(observe(nic)).To(Equal(observed{state: ready, encryption: metalnetv1alpha1.EncryptionStateUnsupported}))
	})

	It("is Unsupported without a Key exchange while dpservice keeps a flag an earlier metalnet switched on", func() {
		nic := newInterface(true, newFakeKeyExchange())
		Expect(observe(nic).flag).To(BeTrue())

		setEncrypt(nic, false, nil)
		Expect(observe(nic)).To(Equal(observed{state: ready, encryption: metalnetv1alpha1.EncryptionStateUnsupported, flag: true}))
	})

	It("does not change an interface that does not ask to encrypt", func() {
		nic := newInterface(false, nil)
		Expect(observe(nic)).To(Equal(observed{state: ready}))
	})
})
