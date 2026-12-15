// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/go-logr/logr"
	"github.com/ironcore-dev/controller-utils/clientutils"
	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	dpdkerrors "github.com/ironcore-dev/dpservice/go/dpservice-go/errors"
	dpdkproto "github.com/ironcore-dev/dpservice/go/dpservice-go/proto"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	metalnetclient "github.com/ironcore-dev/metalnet/client"
	"github.com/ironcore-dev/metalnet/internal"
	"github.com/ironcore-dev/metalnet/metalbond"
)

const (
	loadBalancerFinalizer = "networking.metalnet.ironcore.dev/loadBalancer"
)

// LoadBalancerReconciler reconciles a LoadBalancer object
type LoadBalancerReconciler struct {
	client.Client
	events.EventRecorder
	Scheme *runtime.Scheme

	DPDK          dpdkclient.Client
	MetalnetCache *internal.MetalnetCache
	RouteUtil     metalbond.RouteUtil

	NodeName          string
	PublicVNI         int
	EnableIPv6Support bool
}

//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=loadbalancers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=loadbalancers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=networking.metalnet.ironcore.dev,resources=loadbalancers/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// PrimeLoadBalancerCache rebuilds the installed (VNI, VIP) -> LB UID lookup
// before the manager starts. Use an uncached reader, such as mgr.GetAPIReader().
//
// After a restart, dpservice can retain LBs and targets while the cache is empty.
// Priming lets Metalbond target-add/remove callbacks resolve these LBs without
// waiting for the LB controller's first reconciliation. Those callbacks skip
// target operations on cache misses; skipped withdrawals can leave stale targets.
//
// Kubernetes selects the LBs assigned to this node; dpservice provides their
// installed VNI/VIP. Matching VIPs are cached. An outdated VIP is withdrawn and
// deleted so the controller can recreate it after startup. LBs not yet
// installed are skipped; other lookup errors are returned. Priming does not
// remove unowned or orphaned dpservice LBs.
func (r *LoadBalancerReconciler) PrimeLoadBalancerCache(ctx context.Context, mgr apiReaderProvider) error {
	log := ctrl.LoggerFrom(ctx).WithName("prime-lb-cache")

	lbs := &metalnetv1alpha1.LoadBalancerList{}
	if err := mgr.GetAPIReader().List(ctx, lbs); err != nil {
		return fmt.Errorf("list load balancers: %w", err)
	}

	primed := 0
	for i := range lbs.Items {
		lb := &lbs.Items[i]
		if !isLoadBalancerAssignedToNode(lb, r.NodeName) {
			continue
		}
		lbLog := log.WithValues("namespace", lb.Namespace, "loadbalancer", lb.Name, "uid", lb.UID)
		dpLB, err := r.DPDK.GetLoadBalancer(ctx, string(lb.UID))
		if err != nil {
			if dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND) {
				continue
			}
			return fmt.Errorf("get dpdk loadbalancer %s during cache priming: %w", lb.UID, err)
		}
		if dpLB.Spec.LbVipIP == nil {
			return fmt.Errorf("dpdk loadbalancer %s has no VIP", lb.UID)
		}

		// The installed VNI is expected to match the parent Network.Spec.ID;
		// priming need not fetch the Network to reconstruct this identity, but deletes load-balancer with outdated VIP.
		if *dpLB.Spec.LbVipIP != lb.Spec.IP.Addr {
			lbLog.Info("Replacing installed load-balancer with outdated VIP during cache priming",
				"installedVNI", dpLB.Spec.VNI, "installedVIP", dpLB.Spec.LbVipIP, "desiredVIP", lb.Spec.IP.Addr)
			if err := r.deleteLoadBalancer(ctx, lbLog, lb, dpLB.Spec.VNI, *dpLB.Spec.LbVipIP, *dpLB.Spec.UnderlayRoute); err != nil {
				return fmt.Errorf("replace outdated dpdk loadbalancer %s/%s uid=%s during cache priming: %w",
					lb.Namespace, lb.Name, lb.UID, err)
			}
			continue
		}
		if err := r.cacheLoadBalancer(dpLB); err != nil {
			return err
		}
		primed++
	}
	log.Info("Primed LB cache from installed loadbalancers", "entries", primed)
	return nil
}

// cacheLoadBalancer inserts load-balancer's UID and VIP mapping into the MetalnetCache.
func (r *LoadBalancerReconciler) cacheLoadBalancer(lb *dpdk.LoadBalancer) error {
	if lb.Spec.LbVipIP == nil {
		return fmt.Errorf("dpdk loadbalancer %s has no VIP", lb.ID)
	}
	return r.MetalnetCache.AddLoadBalancerServer(lb.Spec.VNI, lb.Spec.LbVipIP.String(), types.UID(lb.ID))
}

func (r *LoadBalancerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	lb := &metalnetv1alpha1.LoadBalancer{}

	if err := r.Get(ctx, req.NamespacedName, lb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !isLoadBalancerAssignedToNode(lb, r.NodeName) {
		log.V(1).Info("LoadBalancer is not assigned to this node", "NodeName", lb.Spec.NodeName)
		return ctrl.Result{}, nil
	}

	return r.reconcileExists(ctx, log, lb)
}

func (r *LoadBalancerReconciler) reconcileExists(ctx context.Context, log logr.Logger, lb *metalnetv1alpha1.LoadBalancer) (ctrl.Result, error) {
	log = log.WithValues("namespace", lb.Namespace, "loadbalancer", lb.Name, "uid", lb.UID)
	if !lb.DeletionTimestamp.IsZero() {
		return r.delete(ctx, log, lb)
	}

	return r.reconcile(ctx, log, lb)
}

func (r *LoadBalancerReconciler) delete(ctx context.Context, log logr.Logger, lb *metalnetv1alpha1.LoadBalancer) (ctrl.Result, error) {
	log.V(1).Info("Deleting load-balancer")

	if !controllerutil.ContainsFinalizer(lb, loadBalancerFinalizer) {
		log.V(1).Info("No finalizer present, nothing to do")
		return ctrl.Result{}, nil
	}
	log.V(1).Info("Finalizer present, cleaning up")

	log.V(1).Info("Getting dpdk loadbalancer")
	dpdkLoadBalancer, err := r.DPDK.GetLoadBalancer(ctx, string(lb.UID))
	if err != nil {
		if !dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND) {
			return ctrl.Result{}, fmt.Errorf("error getting dpdk loadbalancer: %w", err)
		}
		log.V(1).Info("Removing loadbalancer from cache", "uid", lb.UID)
		if err := r.MetalnetCache.RemoveLoadBalancerServer(lb.UID); err != nil {
			return ctrl.Result{}, fmt.Errorf("error deleting dpdk loadbalancer from internal cache: %w", err)
		}
		log.V(1).Info("No dpdk loadbalancer, removing finalizer")
		if err := clientutils.PatchRemoveFinalizer(ctx, r.Client, lb, loadBalancerFinalizer); err != nil {
			return ctrl.Result{}, fmt.Errorf("error removing finalizer: %w", err)
		}
		log.V(1).Info("Removed finalizer")

		return ctrl.Result{}, nil
	}

	// idempotent check, which really should not happen
	if dpdkLoadBalancer.Spec.LbVipIP == nil {
		if _, err := r.DPDK.DeleteLoadBalancer(ctx, string(lb.UID), dpdkerrors.Ignore(dpdkerrors.NOT_FOUND)); err != nil {
			return ctrl.Result{}, fmt.Errorf("error deleting loadbalancer %s without VIP: %w", lb.UID, err)
		}
		return ctrl.Result{}, fmt.Errorf("dpdk loadbalancer %s has no VIP", lb.UID)
	}
	vni := dpdkLoadBalancer.Spec.VNI
	vip := *dpdkLoadBalancer.Spec.LbVipIP
	underlayRoute := dpdkLoadBalancer.Spec.UnderlayRoute
	log.V(1).Info("Fetched installed load-balancer", "vni", vni, "vip", vip, "underlayRoute", underlayRoute)

	// Withdraw the installed frontend, even if the desired VIP has changed.
	log.V(1).Info("Deleting LoadBalancer")
	if err := r.deleteLoadBalancer(ctx, log, lb, vni, vip, *underlayRoute); err != nil {
		return ctrl.Result{}, fmt.Errorf("error deleting underlay route: %w", err)
	}
	log.V(1).Info("Removing loadbalancer from cache", "uid", lb.UID)
	if err := r.MetalnetCache.RemoveLoadBalancerServer(lb.UID); err != nil {
		return ctrl.Result{}, fmt.Errorf("error deleting dpdk loadbalancer from internal cache: %w", err)
	}

	log.V(1).Info("Removing finalizer")
	if err := clientutils.PatchRemoveFinalizer(ctx, r.Client, lb, loadBalancerFinalizer); err != nil {
		return ctrl.Result{}, fmt.Errorf("error removing finalizer: %w", err)
	}
	log.V(1).Info("Removed finalizer")
	return ctrl.Result{}, nil
}

func (r *LoadBalancerReconciler) deleteLoadBalancer(
	ctx context.Context,
	log logr.Logger,
	lb *metalnetv1alpha1.LoadBalancer,
	vni uint32,
	vip, underlayRoute netip.Addr,
) error {
	log.V(1).Info("Withdrawing load-balancer frontend", "vni", vni, "vip", vip, "underlay", underlayRoute)
	if err := r.removeLoadBalancerRouteIfExists(ctx, lb, vip, underlayRoute, vni); err != nil {
		return fmt.Errorf("[Loadbalancer IP %s] %w", vip, err)
	}

	log.V(1).Info("Deleting dpservice load-balancer and its targets", "vni", vni, "vip", vip)
	if _, err := r.DPDK.DeleteLoadBalancer(
		ctx,
		string(lb.UID),
		dpdkerrors.Ignore(dpdkerrors.NOT_FOUND),
	); err != nil {
		return fmt.Errorf("error deleting loadbalancer: %w", err)
	}

	return nil
}

func (r *LoadBalancerReconciler) removeLoadBalancerRouteIfExists(ctx context.Context, lb *metalnetv1alpha1.LoadBalancer, vip, underlayRoute netip.Addr, vni uint32) error {
	var localVni uint32

	if lb.Spec.LBtype == metalnetv1alpha1.LoadBalancerTypeInternal {
		localVni = vni
	} else {
		localVni = uint32(r.PublicVNI)
	}
	if err := r.RouteUtil.WithdrawRoute(ctx, metalbond.VNI(localVni), metalbond.Destination{
		Prefix: NetIPAddrPrefix(vip),
	}, metalbond.NextHop{
		TargetVNI:     0,
		TargetAddress: underlayRoute,
	}); metalbond.IgnoreNextHopNotFoundError(err) != nil {
		return fmt.Errorf("error removing loadbalancer route: %w", err)
	}
	return nil
}

func (r *LoadBalancerReconciler) addLoadBalancerRouteIfNotExists(ctx context.Context, lb *metalnetv1alpha1.LoadBalancer, underlayRoute netip.Addr, vni uint32) error {
	var localVni uint32

	if lb.Spec.LBtype == metalnetv1alpha1.LoadBalancerTypeInternal {
		localVni = vni
	} else {
		localVni = uint32(r.PublicVNI)
	}
	if err := r.RouteUtil.AnnounceRoute(ctx, metalbond.VNI(localVni), metalbond.Destination{
		Prefix: NetIPAddrPrefix(lb.Spec.IP.Addr),
	}, metalbond.NextHop{
		TargetVNI:     0,
		TargetAddress: underlayRoute,
	}); metalbond.IgnoreNextHopAlreadyExistsError(err) != nil {
		return fmt.Errorf("error adding loadbalancer route: %w", err)
	}
	return nil
}

func (r *LoadBalancerReconciler) patchStatus(
	ctx context.Context,
	lb *metalnetv1alpha1.LoadBalancer,
	mutate func(),
) error {
	base := lb.DeepCopy()

	mutate()

	if err := r.Status().Patch(ctx, lb, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("error patching status: %w", err)
	}
	return nil
}

func (r *LoadBalancerReconciler) reconcile(ctx context.Context, log logr.Logger, lb *metalnetv1alpha1.LoadBalancer) (ctrl.Result, error) {
	log.V(1).Info("Reconcile")

	log.V(1).Info("Ensuring finalizer")
	modified, err := clientutils.PatchEnsureFinalizer(ctx, r.Client, lb, loadBalancerFinalizer)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error ensuring finalizer: %w", err)
	}
	if modified {
		log.V(1).Info("Added finalizer")
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}
	log.V(1).Info("Ensured finalizer")

	if !r.EnableIPv6Support && lb.Spec.IP.Is6() {
		if err := r.patchStatus(ctx, lb, func() {
			lb.Status = metalnetv1alpha1.LoadBalancerStatus{
				State: metalnetv1alpha1.LoadBalancerStateError,
			}
		}); err != nil {
			log.Error(err, "Error patching loadbalancer status")
		}
		return ctrl.Result{}, fmt.Errorf("ipv6 flag not enabled but ipv6 address set on loadbalancer")
	}

	network := &metalnetv1alpha1.Network{}
	networkKey := client.ObjectKey{Namespace: lb.Namespace, Name: lb.Spec.NetworkRef.Name}
	log.V(1).Info("Getting network", "NetworkKey", networkKey)
	if err := r.Get(ctx, networkKey, network); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("error getting network %s: %w", networkKey, err)
		}

		r.Eventf(lb, nil, corev1.EventTypeWarning, "NetworkNotFound", "Reconcile", "Network %s could not be found", networkKey.Name)
		if err := r.patchStatus(ctx, lb, func() {
			lb.Status = metalnetv1alpha1.LoadBalancerStatus{
				State: metalnetv1alpha1.LoadBalancerStatePending,
			}
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if !network.DeletionTimestamp.IsZero() {
		r.Eventf(lb, nil, corev1.EventTypeWarning, "NetworkTerminating",
			"Reconcile", "Parent Network %s is being deleted; skipping", networkKey.Name)
		if err := r.patchStatus(ctx, lb, func() {
			lb.Status = metalnetv1alpha1.LoadBalancerStatus{
				State: metalnetv1alpha1.LoadBalancerStatePending,
			}
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	vni := uint32(network.Spec.ID)
	log.V(1).Info("Got network", "NetworkKey", networkKey, "VNI", vni)

	log.V(1).Info("Applying loadbalancer")
	underlayRoute, replaced, err := r.applyLoadBalancer(ctx, log, lb, vni)
	if err != nil {
		if err := r.patchStatus(ctx, lb, func() {
			lb.Status = metalnetv1alpha1.LoadBalancerStatus{
				State: metalnetv1alpha1.LoadBalancerStateError,
			}
		}); err != nil {
			log.Error(err, "Error patching loadbalancer status")
		}
		return ctrl.Result{}, fmt.Errorf("error applying loadbalancer: %w", err)
	}
	if replaced {
		// A future reconciliation creates and announces the desired identity.
		// Keep the finalizer and leave status as an observation of the old result.
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}
	log.V(1).Info("Applied loadbalancer", "UnderlayRoute", underlayRoute)

	log.V(1).Info("Patching status")
	if err := r.patchStatus(ctx, lb, func() {
		lb.Status.State = metalnetv1alpha1.LoadBalancerStateReady
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("error patching status: %w", err)
	}

	return ctrl.Result{}, nil
}

// applyLoadBalancer creates or reconciles a load-balancer and its frontend
// announcement. It returns the frontend underlay address, whether an outdated
// VNI/VIP identity was removed, and any error. If the second result is true,
// a subsequent reconciliation must create and announce the desired identity.
func (r *LoadBalancerReconciler) applyLoadBalancer(
	ctx context.Context,
	log logr.Logger,
	lb *metalnetv1alpha1.LoadBalancer,
	vni uint32,
) (underlayRoute netip.Addr, replaced bool, err error) {
	log.V(1).Info("Getting dpdk loadbalancer")
	lbalancer, err := r.DPDK.GetLoadBalancer(ctx, string(lb.UID))
	if err != nil {
		if !dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NOT_FOUND) {
			return netip.Addr{}, false, fmt.Errorf("error getting dpdk loadbalancer: %w", err)
		}

		var ports []dpdk.LBPort
		for _, LBPort := range lb.Spec.Ports {
			port := dpdk.LBPort{
				Port:     uint32(LBPort.Port),
				Protocol: uint32(dpdkproto.Protocol_value[LBPort.Protocol]),
			}
			ports = append(ports, port)
		}

		log.V(1).Info("DPDK loadbalancer does not yet exist, creating it")

		lbalancer, err := r.DPDK.CreateLoadBalancer(ctx, &dpdk.LoadBalancer{
			LoadBalancerMeta: dpdk.LoadBalancerMeta{ID: string(lb.UID)},
			Spec: dpdk.LoadBalancerSpec{
				VNI:     vni,
				LbVipIP: &lb.Spec.IP.Addr,
				Lbports: ports,
			},
		})
		if err != nil {
			return netip.Addr{}, false, fmt.Errorf("error creating dpdk loadbalancer: %w", err)
		}
		log.V(1).Info("Caching installed load-balancer identity", "vni", lbalancer.Spec.VNI, "vip", lbalancer.Spec.LbVipIP)
		if err := r.cacheLoadBalancer(lbalancer); err != nil {
			return netip.Addr{}, false, fmt.Errorf("error adding dpdk loadbalancer to internal cache: %w", err)
		}
		if lbalancer.Spec.UnderlayRoute == nil {
			return netip.Addr{}, false, fmt.Errorf("created dpdk loadbalancer %s has no underlay route", lb.UID)
		}
		log.V(1).Info("Adding loadbalancer route if not exists")
		if err := r.addLoadBalancerRouteIfNotExists(ctx, lb, *lbalancer.Spec.UnderlayRoute, vni); err != nil {
			return netip.Addr{}, false, err
		}
		log.V(1).Info("Added loadbalancer route if not existed")
		// Targets may have been announced while the replacement LB was absent.
		// Replay known routes after caching it so eligible targets are installed.
		log.V(1).Info("Replaying known routes for the new load-balancer", "vni", vni, "vip", lb.Spec.IP.Addr)
		if err := r.RouteUtil.GetRoutesForVni(ctx, metalbond.VNI(vni)); err != nil {
			return netip.Addr{}, false, err
		}
		return *lbalancer.Spec.UnderlayRoute, false, nil
	}

	log.V(1).Info("DPDK loadbalancer exists")
	log.V(1).Info("Caching installed load-balancer identity", "vni", lbalancer.Spec.VNI, "vip", lbalancer.Spec.LbVipIP)
	if err := r.cacheLoadBalancer(lbalancer); err != nil {
		return netip.Addr{}, false, fmt.Errorf("error adding dpdk loadbalancer to internal cache: %w", err)
	}
	if lbalancer.Spec.LbVipIP == nil || lbalancer.Spec.UnderlayRoute == nil {
		return netip.Addr{}, false, fmt.Errorf("dpdk loadbalancer %s has incomplete identity or underlay", lb.UID)
	}
	if lbalancer.Spec.VNI != vni || *lbalancer.Spec.LbVipIP != lb.Spec.IP.Addr {
		log.Info("Replacing installed load-balancer with outdated identity",
			"installedVNI", lbalancer.Spec.VNI, "installedVIP", lbalancer.Spec.LbVipIP,
			"desiredVNI", vni, "desiredVIP", lb.Spec.IP.Addr)
		if err := r.deleteLoadBalancer(ctx, log, lb, lbalancer.Spec.VNI, *lbalancer.Spec.LbVipIP, *lbalancer.Spec.UnderlayRoute); err != nil {
			return netip.Addr{}, false, fmt.Errorf("replace outdated dpdk loadbalancer %s: %w", lb.UID, err)
		}
		if err := r.MetalnetCache.RemoveLoadBalancerServer(lb.UID); err != nil {
			return netip.Addr{}, false, fmt.Errorf("error deleting dpdk loadbalancer from internal cache: %w", err)
		}
		return netip.Addr{}, true, nil
	}
	log.V(1).Info("Adding loadbalancer route if not exists")
	if err := r.addLoadBalancerRouteIfNotExists(ctx, lb, *lbalancer.Spec.UnderlayRoute, vni); err != nil {
		return netip.Addr{}, false, err
	}
	log.V(1).Info("Added loadbalancer route if not existed")

	// Since it can not be ensured that we have not missed loadbalancer targets we ask for vni routes
	log.V(1).Info("Replaying known routes to restore missing load-balancer targets", "vni", vni)
	if err := r.RouteUtil.GetRoutesForVni(ctx, metalbond.VNI(vni)); err != nil {
		return netip.Addr{}, false, err
	}
	return *lbalancer.Spec.UnderlayRoute, false, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *LoadBalancerReconciler) SetupWithManager(mgr ctrl.Manager, metalnetCache cache.Cache) error {
	log := ctrl.Log.WithName("loadbalancer").WithName("setup")
	ctx := ctrl.LoggerInto(context.TODO(), log)

	return ctrl.NewControllerManagedBy(mgr).
		For(&metalnetv1alpha1.LoadBalancer{}, builder.WithPredicates(filterByNodePredicate(r.NodeName))).
		Watches(
			&metalnetv1alpha1.Network{},
			r.enqueueLoadBalancersReferencingNetwork(ctx, log),
		).
		Complete(r)
}

func (r *LoadBalancerReconciler) enqueueLoadBalancersReferencingNetwork(ctx context.Context, log logr.Logger) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
		network := obj.(*metalnetv1alpha1.Network)
		lbList := &metalnetv1alpha1.LoadBalancerList{}
		if err := r.List(ctx, lbList,
			client.InNamespace(network.Namespace),
			client.MatchingFields{metalnetclient.LoadBalancerNetworkRefNameField: network.Name},
		); err != nil {
			log.Error(err, "Error listing loadbalancers referencing network", "NetworkKey", client.ObjectKeyFromObject(network))
			return nil
		}

		reqs := make([]ctrl.Request, 0, len(lbList.Items))
		for _, lb := range lbList.Items {
			if isLoadBalancerAssignedToNode(&lb, r.NodeName) {
				reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&lb)})
			}
		}
		return reqs
	})
}
