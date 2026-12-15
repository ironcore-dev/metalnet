// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	metalnetapply "github.com/ironcore-dev/metalnet/api/v1alpha1/applyconfiguration/api/v1alpha1"
	metalnetclient "github.com/ironcore-dev/metalnet/client"
	"github.com/ironcore-dev/metalnet/keyexchange"
)

const encryptionFinalizerPrefix = "networking.metalnet.ironcore.dev/encryption-"

// NetworkEncryptionReconciler keeps this node's subscriptions at the Key exchange in line with the
// Networks that encrypt, and is the only writer of this node's entry in Network.status.encryption.
//
// It reads Networks and NetworkInterfaces from the cache and never calls dpservice, so that a change of
// keys costs no dpservice calls on any node. Its workqueue serializes it per Network.
type NetworkEncryptionReconciler struct {
	client.Client
	// KeyExchange is nil if metalnet has none. It then makes no calls for encryption, and writes
	// Unsupported where encryption is asked of this node.
	KeyExchange keyexchange.Client
	NodeName    string
}

//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networks,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networkinterfaces,verbs=get;list;watch

// entryName is what this node's entries in Network.status.encryption go by.
func (r *NetworkEncryptionReconciler) entryName() string {
	return r.NodeName
}

// fieldOwner is the field manager of this node's entries. Each node has one of its own: server-side apply
// keeps the entries of other managers, where a merge patch would replace the whole list.
func (r *NetworkEncryptionReconciler) fieldOwner() client.FieldOwner {
	return client.FieldOwner("metalnet-" + r.entryName())
}

// finalizer records on a Network that this node subscribed its VNI, so that a metalnet that restarted
// still unsubscribes it. A name too long for a finalizer is replaced by a hash of it.
func (r *NetworkEncryptionReconciler) finalizer() string {
	name := strings.ReplaceAll(r.entryName(), "/", ".")
	if len(validation.IsQualifiedName(encryptionFinalizerPrefix+name)) > 0 {
		sum := sha256.Sum256([]byte(r.entryName()))
		name = hex.EncodeToString(sum[:16])
	}
	return encryptionFinalizerPrefix + name
}

func (r *NetworkEncryptionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	network := &metalnetv1alpha1.Network{}
	if err := r.Get(ctx, req.NamespacedName, network); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	wanted, err := r.wanted(ctx, network)
	if err != nil {
		return ctrl.Result{}, err
	}
	vni := uint32(network.Spec.ID)

	if r.KeyExchange == nil {
		return ctrl.Result{}, r.reconcileUnsupported(ctx, log, network, wanted)
	}
	switch {
	case wanted:
		return ctrl.Result{}, r.subscribe(ctx, log, network, vni)
	case controllerutil.ContainsFinalizer(network, r.finalizer()):
		return ctrl.Result{}, r.unsubscribe(ctx, log, network, vni)
	default:
		// what a reset or a metalnet without a Key exchange may have left
		return ctrl.Result{}, r.writeEntry(ctx, network, nil)
	}
}

// wanted tells whether this node needs keys for the Network: it encrypts, it is not being deleted, and
// a NetworkInterface of this node is in it. An interface's own Encrypt does not count, and neither do
// LoadBalancers.
func (r *NetworkEncryptionReconciler) wanted(ctx context.Context, network *metalnetv1alpha1.Network) (bool, error) {
	if !network.Spec.Encrypt || !network.DeletionTimestamp.IsZero() {
		return false, nil
	}
	nics := &metalnetv1alpha1.NetworkInterfaceList{}
	if err := r.List(ctx, nics,
		client.InNamespace(network.Namespace),
		client.MatchingFields{metalnetclient.NetworkInterfaceNetworkRefNameField: network.Name},
	); err != nil {
		return false, fmt.Errorf("error listing network interfaces: %w", err)
	}
	return slices.ContainsFunc(nics.Items, func(nic metalnetv1alpha1.NetworkInterface) bool {
		return isNetworkInterfaceAssignedToNode(&nic, r.NodeName)
	}), nil
}

// subscribe adds the finalizer before it subscribes, and writes the entry from the Key exchange's status
// whether or not subscribing succeeded.
func (r *NetworkEncryptionReconciler) subscribe(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network, vni uint32) error {
	if !controllerutil.ContainsFinalizer(network, r.finalizer()) {
		base := network.DeepCopy()
		controllerutil.AddFinalizer(network, r.finalizer())
		if err := r.Patch(ctx, network, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("error adding the encryption finalizer: %w", err)
		}
		log.V(1).Info("Added the encryption finalizer")
	}

	subscribeErr := r.KeyExchange.Subscribe(ctx, vni)
	if subscribeErr != nil {
		subscribeErr = fmt.Errorf("error subscribing vni %d: %w", vni, subscribeErr)
	}
	ready, message, err := r.KeyExchange.KeyStatus(ctx, vni)
	if err != nil {
		return fmt.Errorf("error getting the key status of vni %d: %w", vni, err)
	}
	entry := metalnetv1alpha1.NetworkEncryptionStatus{
		NodeName: r.entryName(),
		State:    metalnetv1alpha1.EncryptionStatePending,
		Message:  message,
	}
	if ready {
		entry.State = metalnetv1alpha1.EncryptionStateReady
	}
	if entry.Message == "" && subscribeErr != nil {
		entry.Message = subscribeErr.Error()
	}
	if err := r.writeEntry(ctx, network, &entry); err != nil {
		return err
	}
	return subscribeErr
}

// unsubscribe removes the finalizer only once the Key exchange took the Unsubscribe.
func (r *NetworkEncryptionReconciler) unsubscribe(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network, vni uint32) error {
	if err := r.KeyExchange.Unsubscribe(ctx, vni); err != nil {
		return fmt.Errorf("error unsubscribing vni %d: %w", vni, err)
	}
	log.V(1).Info("Unsubscribed", "VNI", vni)
	if err := r.writeEntry(ctx, network, nil); err != nil {
		return err
	}
	base := network.DeepCopy()
	controllerutil.RemoveFinalizer(network, r.finalizer())
	if err := r.Patch(ctx, network, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return client.IgnoreNotFound(err)
	}
	log.V(1).Info("Removed the encryption finalizer")
	return nil
}

// reconcileUnsupported says Unsupported where encryption is asked of this node. A finalizer from a
// metalnet that had a Key exchange goes once the Network is not wanted, as nothing can unsubscribe now.
func (r *NetworkEncryptionReconciler) reconcileUnsupported(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network, wanted bool) error {
	if wanted {
		return r.writeEntry(ctx, network, &metalnetv1alpha1.NetworkEncryptionStatus{
			NodeName: r.entryName(),
			State:    metalnetv1alpha1.EncryptionStateUnsupported,
			Message:  "this node's metalnet has no Key exchange",
		})
	}
	if err := r.writeEntry(ctx, network, nil); err != nil {
		return err
	}
	if controllerutil.ContainsFinalizer(network, r.finalizer()) {
		base := network.DeepCopy()
		controllerutil.RemoveFinalizer(network, r.finalizer())
		if err := r.Patch(ctx, network, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return client.IgnoreNotFound(err)
		}
		log.V(1).Info("Removed the encryption finalizer of a metalnet that had a Key exchange")
	}
	return nil
}

func (r *NetworkEncryptionReconciler) currentEntry(network *metalnetv1alpha1.Network) *metalnetv1alpha1.NetworkEncryptionStatus {
	for i := range network.Status.Encryption {
		if network.Status.Encryption[i].NodeName == r.entryName() {
			return &network.Status.Encryption[i]
		}
	}
	return nil
}

// writeEntry applies this node's entry of the Network's status, or removes it if entry is nil. What the
// cache has already costs no write.
func (r *NetworkEncryptionReconciler) writeEntry(ctx context.Context, network *metalnetv1alpha1.Network, entry *metalnetv1alpha1.NetworkEncryptionStatus) error {
	current := r.currentEntry(network)
	if (current == nil && entry == nil) || (current != nil && entry != nil && *current == *entry) {
		return nil
	}
	if err := r.applyEntry(ctx, client.ObjectKeyFromObject(network), entry); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

func (r *NetworkEncryptionReconciler) applyEntry(ctx context.Context, key types.NamespacedName, entry *metalnetv1alpha1.NetworkEncryptionStatus) error {
	network := metalnetapply.Network(key.Name, key.Namespace)
	if entry != nil {
		applied := metalnetapply.NetworkEncryptionStatus().WithNodeName(entry.NodeName).WithState(entry.State)
		if entry.Message != "" {
			applied = applied.WithMessage(entry.Message)
		}
		network = network.WithStatus(metalnetapply.NetworkStatus().WithEncryption(applied))
	}
	if err := r.Status().Apply(ctx, network, r.fieldOwner(), client.ForceOwnership); err != nil {
		return fmt.Errorf("error writing the encryption status of network %s: %w", key, err)
	}
	return nil
}

// ResetStatus sets this node's entries to Pending, so that a Ready written before this process never
// outlives the keys it was about. It reads through reader, as it runs before the manager's cache has
// started, and has to finish before the reconciler starts, so that it never overwrites what the
// reconciler writes. Only a metalnet with a Key exchange calls it.
func (r *NetworkEncryptionReconciler) ResetStatus(ctx context.Context, reader client.Reader) error {
	networks := &metalnetv1alpha1.NetworkList{}
	if err := reader.List(ctx, networks); err != nil {
		return fmt.Errorf("error listing networks: %w", err)
	}
	for i := range networks.Items {
		network := &networks.Items[i]
		current := r.currentEntry(network)
		if current == nil || current.State == metalnetv1alpha1.EncryptionStatePending {
			continue
		}
		entry := metalnetv1alpha1.NetworkEncryptionStatus{NodeName: r.entryName(), State: metalnetv1alpha1.EncryptionStatePending}
		if err := r.applyEntry(ctx, client.ObjectKeyFromObject(network), &entry); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NetworkEncryptionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		Named("networkencryption").
		// Its own status writes reconcile nothing, nor do those of other nodes.
		For(&metalnetv1alpha1.Network{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&metalnetv1alpha1.NetworkInterface{},
			handler.EnqueueRequestsFromMapFunc(r.networkOfInterface),
		)
	if r.KeyExchange != nil {
		b = b.WatchesRawSource(source.Func(r.watchKeyStatusChanges))
	}
	return b.Complete(r)
}

// networkOfInterface maps an interface of this node to its Network.
func (r *NetworkEncryptionReconciler) networkOfInterface(_ context.Context, obj client.Object) []reconcile.Request {
	nic, ok := obj.(*metalnetv1alpha1.NetworkInterface)
	if !ok || !isNetworkInterfaceAssignedToNode(nic, r.NodeName) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: nic.Namespace, Name: nic.Spec.NetworkRef.Name}}}
}

// watchKeyStatusChanges reconciles the Networks of each VNI the Key exchange names, while the controller
// runs.
func (r *NetworkEncryptionReconciler) watchKeyStatusChanges(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	changes := r.KeyExchange.KeyStatusChanges()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case vni := <-changes:
				networks := &metalnetv1alpha1.NetworkList{}
				if err := r.List(ctx, networks); err != nil {
					ctrl.LoggerFrom(ctx).Error(err, "Error listing networks for a key status change", "VNI", vni)
					continue
				}
				for i := range networks.Items {
					if uint32(networks.Items[i].Spec.ID) == vni {
						queue.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&networks.Items[i])})
					}
				}
			}
		}
	}()
	return nil
}
