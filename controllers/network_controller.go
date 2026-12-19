// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"github.com/ironcore-dev/controller-utils/clientutils"
	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	dpdkerrors "github.com/ironcore-dev/dpservice/go/dpservice-go/errors"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	"github.com/ironcore-dev/metalnet/internal"
	"github.com/ironcore-dev/metalnet/metalbond"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	networkFinalizer = "networking.metalnet.ironcore.dev/network"
)

// NetworkReconciler reconciles metalnetv1alpha1.Network.
type NetworkReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	DPDK dpdkclient.Client

	RouteUtil        metalbond.RouteUtil
	MetalnetCache    *internal.MetalnetCache
	MetalnetMBClient *metalbond.MetalnetClient

	DefaultRouterAddr *metalbond.DefaultRouterAddress
	NodeName          string
	EnableIPv6Support bool
}

//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networks/finalizers,verbs=update;patch
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=networkinterfaces,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *NetworkReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	network := &metalnetv1alpha1.Network{}
	if err := r.Get(ctx, req.NamespacedName, network); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	return r.reconcileExists(ctx, log, network)
}

func (r *NetworkReconciler) reconcileExists(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network) (ctrl.Result, error) {
	log = log.WithValues("vni", network.Spec.ID)
	if !network.DeletionTimestamp.IsZero() {
		return r.delete(ctx, log, network)
	}
	return r.reconcile(ctx, log, network)
}

func (r *NetworkReconciler) delete(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network) (ctrl.Result, error) {
	log.V(1).Info("Delete")

	if !controllerutil.ContainsFinalizer(network, r.networkFinalizer()) {
		log.V(1).Info("No finalizer present, nothing to do.")
		return ctrl.Result{}, nil
	}

	log.V(1).Info("Finalizer present, doing cleanup")

	vni := uint32(network.Spec.ID)

	log.V(1).Info("Deleting default route if exists")
	if err := r.deleteDefaultRouteIfExists(ctx, vni); err != nil {
		return ctrl.Result{}, err
	}
	log.V(1).Info("Deleted default route if existed")

	// Other local VNIs on this node may import routes from `vni` (the
	// peering is per local VNI, but the metalbond subscription is per
	// (client, vni) and therefore shared). Clean up each importer's
	// imported routes BEFORE unsubscribing: once we unsubscribe, we can
	// no longer see withdrawals from `vni`, and any leftover routes in
	// the importer's dpdk table would be unreachable stale state.
	peeringLocalVnis := r.MetalnetCache.GetPeeringVnis(vni)
	for _, localVNI := range peeringLocalVnis.UnsortedList() {
		if err := r.MetalnetMBClient.CleanupPeeringPair(localVNI, vni); err != nil {
			return ctrl.Result{}, fmt.Errorf("error cleaning peering pair %d -> %d: %w", localVNI, vni, err)
		}
		// Reflect the import loss in the importer's status. The importer's
		// spec may still list `vni` as a peer, so the peering is not gone —
		// it is unapplied until `vni` is recreated and the importer
		// reconciles. Pending is the matching lifecycle state.
		networkList := &metalnetv1alpha1.NetworkList{}
		if err := r.List(ctx, networkList); err != nil {
			return ctrl.Result{}, fmt.Errorf("error listing networks for status update of %d: %w", localVNI, err)
		}
		for i := range networkList.Items {
			importer := &networkList.Items[i]
			if uint32(importer.Spec.ID) != localVNI {
				continue
			}
			if err := r.patchStatus(ctx, importer, func() {
				for j := range importer.Status.Peerings {
					if uint32(importer.Status.Peerings[j].ID) == vni &&
						importer.Status.Peerings[j].State == metalnetv1alpha1.NetworkPeeringStateReady {
						importer.Status.Peerings[j].State = metalnetv1alpha1.NetworkPeeringStatePending
					}
				}
			}); err != nil {
				return ctrl.Result{}, fmt.Errorf("error patching importer %d status for lost peer %d: %w", localVNI, vni, err)
			}
		}
	}

	log.V(1).Info("Cleaning up peered VNIs")
	if err := r.deletePeeredVNIs(ctx, log, vni); err != nil {
		return ctrl.Result{}, err
	}

	log.V(1).Info("Ensuring that we are unsubscribed from metalbond")
	if err := r.unsubscribeIfSubscribed(ctx, vni); err != nil {
		return ctrl.Result{}, err
	}

	log.V(1).Info("Cleanup done, removing finalizer")
	if err := clientutils.PatchRemoveFinalizer(ctx, r.Client, network, r.networkFinalizer()); err != nil {
		return ctrl.Result{}, fmt.Errorf("error removing finalizer: %w", err)
	}

	log.V(1).Info("Removed finalizer")
	return ctrl.Result{}, nil
}

func (r *NetworkReconciler) reconcile(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network) (ctrl.Result, error) {
	log.V(1).Info("Reconcile")

	log.V(1).Info("Ensuring finalizer")
	modified, err := clientutils.PatchEnsureFinalizer(ctx, r.Client, network, r.networkFinalizer())
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error ensuring finalizer: %w", err)
	}
	if modified {
		log.V(1).Info("Added finalizer, requeueing")
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}
	log.V(1).Info("Ensured finalizer")

	vni := uint32(network.Spec.ID)

	log.V(1).Info("Checking existence of the VNI")
	vniAvail, err := r.DPDK.GetVni(ctx, vni, 0)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !vniAvail.Spec.InUse {
		if !r.MetalnetCache.IsVniPeered(vni) {
			log.V(1).Info("Ensuring unused VNI is unsubscribed from metalbond")
			if err := r.unsubscribeIfSubscribed(ctx, vni); err != nil {
				return ctrl.Result{}, err
			}
		}

		if err := r.reconcilePeeredVNIs(ctx, log, network, vni, vniAvail.Spec.InUse); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	log.V(1).Info("Checked existence of the VNI")

	log.V(1).Info("Creating dpdk default route if not exists")
	if err := r.createDefaultRoutesIfNotExist(ctx, vni); err != nil {
		return ctrl.Result{}, err
	}
	log.V(1).Info("Created dpdk default route if not existed")

	if err := r.reconcilePeeredVNIs(ctx, log, network, vni, vniAvail.Spec.InUse); err != nil {
		return ctrl.Result{}, err
	}

	log.V(1).Info("Ensuring metalbond subscription")
	if err := r.subscribeIfNotSubscribed(ctx, vni); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *NetworkReconciler) createDefaultRoutesIfNotExist(ctx context.Context, vni uint32) error {
	defaultRoutePrefix := netip.MustParsePrefix("0.0.0.0/0")
	defaultIPv6RoutePrefix := netip.MustParsePrefix("::/0")
	r.DefaultRouterAddr.RWMutex.RLock()
	defer r.DefaultRouterAddr.RWMutex.RUnlock()

	if !r.DefaultRouterAddr.RouterAddress.IsValid() {
		return fmt.Errorf("default router address is invalid")
	}

	if _, err := r.DPDK.CreateRoute(ctx, &dpdk.Route{
		RouteMeta: dpdk.RouteMeta{
			VNI: vni,
		},
		Spec: dpdk.RouteSpec{
			Prefix: &defaultRoutePrefix,
			NextHop: &dpdk.RouteNextHop{
				VNI: vni,
				IP:  &r.DefaultRouterAddr.RouterAddress,
			},
		},
	},
		dpdkerrors.Ignore(dpdkerrors.ROUTE_EXISTS),
	); err != nil {
		return fmt.Errorf("error creating ipv4 route: %w", err)
	}

	if r.EnableIPv6Support {
		if _, err := r.DPDK.CreateRoute(ctx, &dpdk.Route{
			RouteMeta: dpdk.RouteMeta{
				VNI: vni,
			},
			Spec: dpdk.RouteSpec{
				Prefix: &defaultIPv6RoutePrefix,
				NextHop: &dpdk.RouteNextHop{
					VNI: vni,
					IP:  &r.DefaultRouterAddr.RouterAddress,
				},
			},
		},
			dpdkerrors.Ignore(dpdkerrors.ROUTE_EXISTS),
		); err != nil {
			return fmt.Errorf("error creating ipv6 route: %w", err)
		}
	}
	return nil
}

func (r *NetworkReconciler) deleteDefaultRouteIfExists(ctx context.Context, vni uint32) error {
	defaultRoutePrefix := netip.MustParsePrefix("0.0.0.0/0")
	defaultIPv6RoutePrefix := netip.MustParsePrefix("::/0")
	if _, err := r.DPDK.DeleteRoute(
		ctx,
		vni,
		&defaultRoutePrefix,
		dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND),
	); err != nil {
		return fmt.Errorf("error deleting ipv4 route: %w", err)
	}
	if r.EnableIPv6Support {
		if _, err := r.DPDK.DeleteRoute(
			ctx,
			vni,
			&defaultIPv6RoutePrefix,
			dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND),
		); err != nil {
			return fmt.Errorf("error deleting ipv6 route: %w", err)
		}
	}
	return nil
}

func (r *NetworkReconciler) subscribeIfNotSubscribed(ctx context.Context, vni uint32) error {
	if err := r.RouteUtil.Subscribe(ctx, metalbond.VNI(vni)); metalbond.IgnoreAlreadySubscribedToVNIError(err) != nil {
		return fmt.Errorf("error subscribing to vni: %w", err)
	}
	return nil
}

func (r *NetworkReconciler) setDifference(s1, s2 sets.Set[uint32]) sets.Set[uint32] {
	diff := sets.New[uint32]()
	for k := range s1 {
		if _, ok := s2[k]; !ok {
			diff.Insert(k)
		}
	}
	return diff
}

// peeringsToRetry returns peers that need re-adding: their status is Error
// (last attempt failed), spec still asks for them, and they are not already
// in `removedPeeringVNIs` (where the removal path handles them instead).
func peeringsToRetry(
	desiredPeeringVNIs, removedPeeringVNIs sets.Set[uint32],
	networkPeeringState map[uint32]metalnetv1alpha1.NetworkPeeringState,
) sets.Set[uint32] {
	retryPeeringVNIs := sets.New[uint32]()
	for peeredVNI, state := range networkPeeringState {
		if state != metalnetv1alpha1.NetworkPeeringStateError ||
			!desiredPeeringVNIs.Has(peeredVNI) ||
			removedPeeringVNIs.Has(peeredVNI) {
			continue
		}
		retryPeeringVNIs.Insert(peeredVNI)
	}
	return retryPeeringVNIs
}

func (r *NetworkReconciler) reconcilePeeredVNIs(ctx context.Context, log logr.Logger, network *metalnetv1alpha1.Network, vni uint32, ownVniAvail bool) error {
	log.V(1).Info("Reconciling peered VNIs", "ownVniAvailable", ownVniAvail)

	// the ok flag is ignored because the existence of the VNI is already checked before this function is called
	cachedPeeringVNIs, _ := r.MetalnetCache.GetPeerVnis(vni)

	// prepare peered prefixes
	previousPeeredPrefixes, _ := r.MetalnetCache.GetPeeredPrefixes(vni)
	peeredPrefixes := map[uint32][]netip.Prefix{}
	if len(network.Spec.PeeredPrefixes) > 0 {
		for _, prefixes := range network.Spec.PeeredPrefixes {
			peeredVni := uint32(prefixes.ID)

			peeredPrefixes[peeredVni] = []netip.Prefix{}
			for _, prefix := range prefixes.Prefixes {
				peeredPrefixes[peeredVni] = append(peeredPrefixes[peeredVni], prefix.Prefix)
			}
		}
	}
	r.MetalnetCache.SetPeeredPrefixes(vni, peeredPrefixes)

	desiredPeeringVNIs := sets.New[uint32]()
	if network.Spec.PeeredIDs != nil {
		for _, v := range network.Spec.PeeredIDs {
			desiredPeeringVNIs.Insert(uint32(v))
		}
	}
	removedPeeringVNIs := r.setDifference(cachedPeeringVNIs, desiredPeeringVNIs)
	addedPeeringVNIs := r.setDifference(desiredPeeringVNIs, cachedPeeringVNIs)

	networkPeeringState := map[uint32]metalnetv1alpha1.NetworkPeeringState{}
	for _, v := range network.Status.Peerings {
		networkPeeringState[uint32(v.ID)] = v.State
	}

	// A failed replay or its cleanup can leave a desired peering present in
	// both spec and cache. A failed status patch cannot be the only record
	// of this pending work, so the reconciler also retains it in memory.
	retryPeeringVNIs := peeringsToRetry(desiredPeeringVNIs, removedPeeringVNIs, networkPeeringState)
	peeringPrefixesChanged := sets.New[uint32]()
	for peeredVNI := range cachedPeeringVNIs.Intersection(desiredPeeringVNIs) {
		previous, previouslyConfigured := previousPeeredPrefixes[peeredVNI]
		current, currentlyConfigured := peeredPrefixes[peeredVNI]
		if previouslyConfigured != currentlyConfigured || !slices.Equal(previous, current) {
			peeringPrefixesChanged.Insert(peeredVNI)
			retryPeeringVNIs.Insert(peeredVNI)
		}
	}
	revokedPeeringVNIs := sets.New[uint32]()
	for peeredVNI := range r.MetalnetCache.GetPendingPeeredVNIs(vni) {
		if !desiredPeeringVNIs.Has(peeredVNI) {
			// A peer with a cache entry is already in the removal set. Insert it even
			// if an earlier attempt removed that entry before cleanup completed, so
			// the pending record keeps the removal retryable.
			removedPeeringVNIs.Insert(peeredVNI)
			continue
		}
		if networkPeeringState[peeredVNI] == metalnetv1alpha1.NetworkPeeringStatePending {
			// A peer explicitly withdrew its reciprocal peering. Keep the desired API entry, but
			// neither reinstall nor replay it until that peer explicitly establishes the peering
			// again.
			//
			// Example: A and B initially import routes from each other. A withdraws its peering
			// with B, and B is reconciled here. B still lists A in its spec, but B's routes imported
			// via A must be removed and not replayed.
			revokedPeeringVNIs.Insert(peeredVNI)
			// Once the cache entry is gone, spec/cache membership alone makes this look like a
			// newly added peering. Exclude it from the addition path.
			addedPeeringVNIs.Delete(peeredVNI)
			continue
		}
		retryPeeringVNIs.Insert(peeredVNI)
	}
	for peeredVNI := range revokedPeeringVNIs {
		// Do not let the retry path re-add and replay a revoked peering either.
		retryPeeringVNIs.Delete(peeredVNI)
	}

	var errs []error
	statusChanged := false

	// Usually the withdrawing peer removes the reciprocal routes itself. If that cleanup was
	// interrupted, the Pending status and replay marker let the importer finish it without
	// reactivating the peering.
	for _, peeredVNI := range revokedPeeringVNIs.UnsortedList() {
		if !cachedPeeringVNIs.Has(peeredVNI) {
			continue
		}
		if err := r.MetalnetMBClient.CleanupPeeringPair(vni, peeredVNI); err != nil {
			errs = append(errs, fmt.Errorf("failed to clean revoked peering pair vni %d via %d: %w", vni, peeredVNI, err))
		}
	}

	// When the local VNI has no interface on this node, the cache cannot
	// stay valid: its route table may be gone and anything we imported is
	// already lost. Purge every cached peering here, regardless of which
	// branch below runs. Each purge is marked replay-pending so the next
	// reconcile that sees the VNI available re-installs the peerings.
	if !ownVniAvail {
		for _, peeredVNI := range cachedPeeringVNIs.UnsortedList() {
			r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, true)
			if err := r.MetalnetMBClient.CleanupPeeringPair(vni, peeredVNI); err != nil {
				errs = append(errs, fmt.Errorf("failed to clean peering pair vni %d via %d: %w", vni, peeredVNI, err))
				continue
			}
			if _, ok := networkPeeringState[peeredVNI]; ok {
				delete(networkPeeringState, peeredVNI)
				statusChanged = true
			}
		}
	}

	if removedPeeringVNIs.Len() == 0 && addedPeeringVNIs.Len() == 0 && retryPeeringVNIs.Len() == 0 {
		if cachedPeeringVNIs.Len() == 0 && !statusChanged {
			if err := errors.Join(errs...); err != nil {
				return fmt.Errorf("error removing vnis from peer vnis: %w", err)
			}
			return nil
		}

		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("error removing vnis from peer vnis: %w", err)
		}
	}

	if removedPeeringVNIs.Len() != 0 || addedPeeringVNIs.Len() != 0 || retryPeeringVNIs.Len() != 0 {
		for _, peeredVNI := range removedPeeringVNIs.UnsortedList() {
			log.V(1).Info("Cleaning up removed peering", "peeredVNI", peeredVNI)
			// Keep the removal retryable even after its cache entry is gone.
			r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, true)
			peeredVniAvail, err := r.DPDK.GetVni(ctx, peeredVNI, 0)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			// Explicitly clean imported routes from vni's table that point
			// at peeredVNI (NextHop.VNI == peeredVNI). This is required for
			// the remote-only peering case: when peeredVNI has no local
			// interface, HandlePeeringRoutes would never see a later
			// withdrawal (the reverse lookup no longer includes vni after
			// we clear the cache entry below), so routes we mirrored into
			// vni would leak.
			if err := r.MetalnetMBClient.CleanupPeeringPair(vni, peeredVNI); err != nil {
				errs = append(errs, fmt.Errorf("failed to clean peering pair vni %d via %d: %w", vni, peeredVNI, err))
				continue
			}

			// Withdrawing vni -> peeredVNI also revokes an established import in the opposite
			// direction. Otherwise peeredVNI would retain and replay routes via vni even though vni
			// no longer peers with it.
			reciprocalPeers, _ := r.MetalnetCache.GetPeerVnis(peeredVNI)
			reciprocalPending := r.MetalnetCache.GetPendingPeeredVNIs(peeredVNI).Has(vni)
			if reciprocalPeers.Has(vni) || reciprocalPending {
				r.MetalnetCache.SetVniPeeringReplayPending(peeredVNI, vni, true)
				if err := r.setNetworkPeeringState(ctx, peeredVNI, vni, metalnetv1alpha1.NetworkPeeringStatePending); err != nil {
					errs = append(errs, fmt.Errorf("failed to mark reciprocal peering %d via %d pending: %w", peeredVNI, vni, err))
					continue
				}
				if err := r.MetalnetMBClient.CleanupPeeringPair(peeredVNI, vni); err != nil {
					errs = append(errs, fmt.Errorf("failed to clean reciprocal peering pair vni %d via %d: %w", peeredVNI, vni, err))
					continue
				}
			}

			// A remote VNI can be imported by more than one local VNI. Keep
			// its subscription while any other local peering still needs it.
			if !peeredVniAvail.Spec.InUse && !r.MetalnetCache.IsVniPeered(peeredVNI) {
				if err := r.unsubscribeIfSubscribed(ctx, peeredVNI); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			if ownVniAvail {
				if err := r.MetalnetMBClient.CleanupNotPeeredRoutes(vni); err != nil {
					errs = append(errs, err)
					continue
				}
				if peeredVniAvail.Spec.InUse {
					if err := r.MetalnetMBClient.CleanupNotPeeredRoutes(peeredVNI); err != nil {
						errs = append(errs, err)
						continue
					}
				}
			}

			delete(networkPeeringState, peeredVNI)
			// Subscription and route cleanup must succeed before the cleanup
			// record is forgotten, so any failure remains retryable.
			r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, false)
		}

		// Union, rather than reactivating retries as new peers, keeps this
		// processing idempotent and prevents duplicate subscription/replay.
		for _, peeredVNI := range addedPeeringVNIs.Union(retryPeeringVNIs).UnsortedList() {
			if !ownVniAvail {
				break
			}
			r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, true)
			networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStatePending
			log.V(1).Info("Ensuring peered VNI", "peeredVNI", peeredVNI)
			peeredVniAvail, err := r.DPDK.GetVni(ctx, peeredVNI, 0)
			if err != nil {
				networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
				errs = append(errs, err)
				continue
			}
			if err := r.MetalnetCache.AddVniToPeerVnis(vni, peeredVNI); err != nil {
				networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
				errs = append(errs, err)
				continue
			}
			if peeringPrefixesChanged.Has(peeredVNI) {
				if err := r.MetalnetMBClient.CleanupNotAllowedPeeringRoutes(vni, peeredVNI); err != nil {
					networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
					errs = append(errs, fmt.Errorf("failed to remove newly disallowed routes for vni %d via %d: %w", vni, peeredVNI, err))
					continue
				}
			}
			// Everything from here on must roll back the cache entry on failure so
			// the next reconcile re-evaluates this peering as newly added. If cleanup
			// also fails, the entry is retained and peeringsToRetry retries it
			// because its desired peering remains in the Error state.
			peeringFailed := false
			if ownVniAvail && !peeredVniAvail.Spec.InUse {
				if err := r.subscribeIfNotSubscribed(ctx, peeredVNI); err != nil {
					networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
					errs = append(errs, err)
					peeringFailed = true
				}
			}
			if !peeringFailed && ownVniAvail {
				if err := r.replayVNIRoutes(ctx, vni); err != nil {
					networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
					errs = append(errs, err)
					peeringFailed = true
				} else if err := r.replayVNIRoutes(ctx, peeredVNI); err != nil {
					networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateError
					errs = append(errs, err)
					peeringFailed = true
				}
			}
			if peeringFailed {
				// Best-effort route cleanup BEFORE discarding the cache entry.
				// A partial replay may have installed some routes into vni's
				// table with next-hop vni = peeredVNI.
				if cuErr := r.MetalnetMBClient.CleanupPeeringPair(vni, peeredVNI); cuErr != nil {
					errs = append(errs, fmt.Errorf("failed to clean up partial peered routes for vni %d via %d: %w", vni, peeredVNI, cuErr))
					continue
				}
				continue
			}

			r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, false)
			// Successfully establishing vni -> peeredVNI explicitly permits a formerly revoked
			// reciprocal import to be reconciled again.
			r.MetalnetCache.SetVniPeeringReplayPending(peeredVNI, vni, false)
			networkPeeringState[peeredVNI] = metalnetv1alpha1.NetworkPeeringStateReady
		}
	}

	newStatusPeerings := make([]metalnetv1alpha1.NetworkPeeringStatus, 0, len(networkPeeringState))
	for peeredId, status := range networkPeeringState {
		newStatusPeerings = append(newStatusPeerings, metalnetv1alpha1.NetworkPeeringStatus{
			ID:    int32(peeredId),
			State: status,
		})

	}
	log.V(1).Info("Updating network peering statuses", "peerings", newStatusPeerings)
	if err := r.patchStatus(ctx, network, func() {
		network.Status.Peerings = newStatusPeerings
	}); err != nil {
		log.Error(err, "Failed to patch network peering statuses")
		errs = append(errs, fmt.Errorf("error patching network peerings status: %w", err))
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("error reconciling peered VNIs: %w", err)
	}
	return nil
}

func (r *NetworkReconciler) setNetworkPeeringState(
	ctx context.Context,
	vni, peeredVNI uint32,
	state metalnetv1alpha1.NetworkPeeringState,
) error {
	networkList := &metalnetv1alpha1.NetworkList{}
	if err := r.List(ctx, networkList); err != nil {
		return fmt.Errorf("error listing networks for peering status update: %w", err)
	}
	for i := range networkList.Items {
		network := &networkList.Items[i]
		if uint32(network.Spec.ID) != vni {
			continue
		}
		if err := r.patchStatus(ctx, network, func() {
			for j := range network.Status.Peerings {
				if uint32(network.Status.Peerings[j].ID) == peeredVNI {
					network.Status.Peerings[j].State = state
					return
				}
			}
			network.Status.Peerings = append(network.Status.Peerings, metalnetv1alpha1.NetworkPeeringStatus{
				ID:    int32(peeredVNI),
				State: state,
			})
		}); err != nil {
			return fmt.Errorf("error patching peering status for network %d: %w", vni, err)
		}
	}
	return nil
}

func (r *NetworkReconciler) patchStatus(ctx context.Context, network *metalnetv1alpha1.Network, mutate func()) error {
	base := network.DeepCopy()

	mutate()

	if err := r.Status().Patch(ctx, network, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("error updating network status peerings: %w", err)
	}
	return nil
}

func (r *NetworkReconciler) deletePeeredVNIs(ctx context.Context, log logr.Logger, vni uint32) error {
	// the ok flag is ignored because an empty set is returned if the VNI doesn't exist, and the loop below is skipped
	cachedPeeringVNIs, _ := r.MetalnetCache.GetPeerVnis(vni)

	// Pending records can outlive the cache (add rolled back after setup
	// failure). Include them so subscription/status cleanup still happens
	// for peers that are not in the cache anymore.
	peersToCleanup := sets.New[uint32]()
	for peeredVNI := range cachedPeeringVNIs {
		peersToCleanup.Insert(peeredVNI)
	}
	for peeredVNI := range r.MetalnetCache.GetPendingPeeredVNIs(vni) {
		peersToCleanup.Insert(peeredVNI)
	}

	var errs []error
	for _, peeredVNI := range peersToCleanup.UnsortedList() {
		// Flag the peer as pending BEFORE removing it from the cache, so a
		// failure of any later step still leaves a record for the next
		// reconcile to retry.
		r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, true)
		if err := r.MetalnetCache.RemoveVniFromPeerVnis(vni, peeredVNI); err != nil {
			errs = append(errs, err)
			continue
		}
		log.V(1).Info("Checking peered VNI availability during network deletion", "peeredVNI", peeredVNI)
		vniAvail, err := r.DPDK.GetVni(ctx, peeredVNI, 0)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !vniAvail.Spec.InUse {
			// A remote VNI can be imported by more than one local VNI. Keep
			// its subscription while any other local peering still needs it.
			if !r.MetalnetCache.IsVniPeered(peeredVNI) {
				if err := r.unsubscribeIfSubscribed(ctx, peeredVNI); err != nil {
					errs = append(errs, err)
					continue
				}
			}
		} else {
			if err := r.MetalnetMBClient.CleanupNotPeeredRoutes(peeredVNI); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		// Clear the pending record only after all removal operations have
		// succeeded, so a failure keeps the next reconcile retrying.
		r.MetalnetCache.SetVniPeeringReplayPending(vni, peeredVNI, false)
	}
	return errors.Join(errs...)
}

// replayVNIRoutes reapplies the routes Metalbond currently knows for vni.
func (r *NetworkReconciler) replayVNIRoutes(ctx context.Context, vni uint32) error {
	if err := r.RouteUtil.GetRoutesForVni(ctx, metalbond.VNI(vni)); err != nil {
		return fmt.Errorf("error getting routes for vni: %w", err)
	}
	return nil
}

func (r *NetworkReconciler) unsubscribeIfSubscribed(ctx context.Context, vni uint32) error {
	if err := r.RouteUtil.Unsubscribe(ctx, metalbond.VNI(vni)); metalbond.IgnoreAlreadyUnsubscribedToVNIError(err) != nil {
		return fmt.Errorf("error unsubscribing to vni: %w", err)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NetworkReconciler) SetupWithManager(mgr ctrl.Manager, metalnetCache cache.Cache) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&metalnetv1alpha1.Network{}).
		Watches(
			&metalnetv1alpha1.NetworkInterface{},
			handler.EnqueueRequestsFromMapFunc(r.findObjectsForNetworkInterface),
		).
		Watches(
			&metalnetv1alpha1.LoadBalancer{},
			handler.EnqueueRequestsFromMapFunc(r.findObjectsForLoadBalancer),
		).
		Complete(r)
}

func (r *NetworkReconciler) findObjectsForNetworkInterface(ctx context.Context, obj client.Object) []reconcile.Request {
	networkInterface, ok := obj.(*metalnetv1alpha1.NetworkInterface)
	if !ok {
		return []reconcile.Request{}
	}

	if !isNetworkInterfaceAssignedToNode(networkInterface, r.NodeName) {
		return []reconcile.Request{}
	}

	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Name:      networkInterface.Spec.NetworkRef.Name,
			Namespace: networkInterface.GetNamespace(),
		},
	}}
}

func (r *NetworkReconciler) networkFinalizer() string {
	return fmt.Sprintf("%s-%s", networkFinalizer, r.NodeName)
}

func (r *NetworkReconciler) findObjectsForLoadBalancer(ctx context.Context, obj client.Object) []reconcile.Request {
	loadBalancer, ok := obj.(*metalnetv1alpha1.LoadBalancer)
	if !ok {
		return []reconcile.Request{}
	}

	if !isLoadBalancerAssignedToNode(loadBalancer, r.NodeName) {
		return []reconcile.Request{}
	}

	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Name:      loadBalancer.Spec.NetworkRef.Name,
			Namespace: loadBalancer.GetNamespace(),
		},
	}}
}
