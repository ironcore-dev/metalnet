// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package metalbond

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	dpdkerrors "github.com/ironcore-dev/dpservice/go/dpservice-go/errors"
	mb "github.com/ironcore-dev/metalbond"
	mbproto "github.com/ironcore-dev/metalbond/pb"
	"github.com/ironcore-dev/metalnet/internal"
)

type ClientOptions struct {
	PreferredNetwork    *net.IPNet
	RouteDriftDetection bool
}

// Object labels used in route-drift log entries.
const (
	driftObjectLBTarget    = "lb_target"
	driftObjectNeighborNat = "neighbor_nat"
)

// driftObjectName maps a metalbond next-hop type to the stable object label
// used in route-drift log entries.
func driftObjectName(t mbproto.NextHopType) string {
	switch t {
	case mbproto.NextHopType_LOADBALANCER_TARGET:
		return driftObjectLBTarget
	case mbproto.NextHopType_NAT:
		return driftObjectNeighborNat
	default:
		return t.String()
	}
}

type MetalnetClient struct {
	dpdk                 dpdkclient.Client
	config               ClientOptions
	metalnetCache        *internal.MetalnetCache
	mbInstance           *mb.MetalBond
	DefaultRouterAddress *DefaultRouterAddress

	// peeringMtx serializes peering-route install (HandlePeeringRoutes) against
	// peer-removal (CleanupPeeringPair) so a route announced mid-removal cannot
	// outlive the cache entry.
	peeringMtx sync.Mutex

	log *logr.Logger
}

func NewMetalnetClient(log *logr.Logger, dpdkClient dpdkclient.Client, metalnetCache *internal.MetalnetCache, routerAddr *DefaultRouterAddress, opts ClientOptions) *MetalnetClient {
	return &MetalnetClient{
		dpdk:                 dpdkClient,
		metalnetCache:        metalnetCache,
		DefaultRouterAddress: routerAddr,
		config:               opts,
		log:                  log,
	}
}

func (c *MetalnetClient) SetMetalBond(mb *mb.MetalBond) {
	c.mbInstance = mb
}

func (c *MetalnetClient) addLocalRoute(destVni mb.VNI, vni mb.VNI, dest mb.Destination, hop mb.NextHop) error {
	ctx := context.TODO()

	if hop.Type == mbproto.NextHopType_LOADBALANCER_TARGET {
		ip := dest.Prefix.Addr().String()
		uid, ok := c.metalnetCache.GetLoadBalancerServer(uint32(vni), ip)
		if !ok {
			c.log.Info(fmt.Sprintf("no registered LoadBalancer on this client for vni %d and ip %s", vni, ip))
			return nil
		}

		if c.config.PreferredNetwork != nil && !c.config.PreferredNetwork.Contains(net.IP(hop.TargetAddress.AsSlice())) {
			c.log.V(1).Info("Skipping LB target outside preferred network",
				"vni", vni, "vip", ip, "target", hop.TargetAddress, "preferredNetwork", c.config.PreferredNetwork)
			return nil
		}

		if _, err := c.dpdk.CreateLoadBalancerTarget(ctx, &dpdk.LoadBalancerTarget{
			LoadBalancerTargetMeta: dpdk.LoadBalancerTargetMeta{
				LoadbalancerID: string(uid),
			},
			Spec: dpdk.LoadBalancerTargetSpec{
				TargetIP: &hop.TargetAddress,
			},
		}, dpdkerrors.Ignore(dpdkerrors.ALREADY_EXISTS),
		); err != nil {
			return fmt.Errorf("error creating lb target: %w", err)
		}

		if c.config.RouteDriftDetection {
			if err := c.detectLBTargetRouteDrift(ctx, string(uid), vni, dest); err != nil {
				c.log.Error(err, "route drift detected",
					"object", driftObjectName(hop.Type),
					"vni", vni,
					"lb", uid,
					"dest", dest.String(),
				)
			}
		}
		return nil
	}

	if hop.Type == mbproto.NextHopType_NAT {
		natIP := dest.Prefix.Addr()
		if _, err := c.dpdk.CreateNeighborNat(ctx, &dpdk.NeighborNat{
			NeighborNatMeta: dpdk.NeighborNatMeta{
				NatIP: &natIP,
			},
			Spec: dpdk.NeighborNatSpec{
				Vni:           uint32(vni),
				MinPort:       uint32(hop.NATPortRangeFrom),
				MaxPort:       uint32(hop.NATPortRangeTo),
				UnderlayRoute: &hop.TargetAddress,
			},
		}, dpdkerrors.Ignore(dpdkerrors.ALREADY_EXISTS),
		); err != nil {
			return fmt.Errorf("error nat route: %w", err)
		}

		if c.config.RouteDriftDetection {
			if err := c.detectNeighbouringNATRouteDrift(ctx, natIP, vni, dest); err != nil {
				c.log.Error(err, "route drift detected",
					"object", driftObjectName(hop.Type),
					"vni", vni,
					"natIP", natIP.String(),
				)
			}
		}
		return nil
	}

	if _, err := c.dpdk.CreateRoute(ctx, &dpdk.Route{
		RouteMeta: dpdk.RouteMeta{
			VNI: uint32(vni),
		},
		Spec: dpdk.RouteSpec{
			Prefix: &dest.Prefix,
			NextHop: &dpdk.RouteNextHop{
				VNI: uint32(destVni),
				IP:  &hop.TargetAddress,
			},
		},
	}, dpdkerrors.Ignore(dpdkerrors.ROUTE_EXISTS),
	); err != nil {
		return fmt.Errorf("error creating route: %w", err)
	}
	return nil
}

func (c *MetalnetClient) removeLocalRoute(destVni mb.VNI, vni mb.VNI, dest mb.Destination, hop mb.NextHop) error {
	ctx := context.TODO()

	if hop.Type == mbproto.NextHopType_LOADBALANCER_TARGET {
		ip := dest.Prefix.Addr().String()
		uid, ok := c.metalnetCache.GetLoadBalancerServer(uint32(vni), ip)
		if !ok {
			c.log.Info(fmt.Sprintf("no registered LoadBalancer on this client for vni %d and ip %s", vni, ip))
			return nil
		}
		if _, err := c.dpdk.DeleteLoadBalancerTarget(
			ctx,
			string(uid),
			&hop.TargetAddress,
			dpdkerrors.Ignore(dpdkerrors.NOT_FOUND, dpdkerrors.NO_BACKIP, dpdkerrors.NO_LB),
		); err != nil {
			return fmt.Errorf("error deleting lb target: %w", err)
		}
		return nil
	}

	if hop.Type == mbproto.NextHopType_NAT {
		natIP := dest.Prefix.Addr()
		if _, err := c.dpdk.DeleteNeighborNat(ctx, &dpdk.NeighborNat{
			NeighborNatMeta: dpdk.NeighborNatMeta{
				NatIP: &natIP,
			},
			Spec: dpdk.NeighborNatSpec{
				Vni:           uint32(vni),
				MinPort:       uint32(hop.NATPortRangeFrom),
				MaxPort:       uint32(hop.NATPortRangeTo),
				UnderlayRoute: &hop.TargetAddress,
			},
		}, dpdkerrors.Ignore(dpdkerrors.NOT_FOUND),
		); err != nil {
			return fmt.Errorf("error deleting nat route: %w", err)
		}
		return nil
	}

	if _, err := c.dpdk.DeleteRoute(
		ctx,
		uint32(vni),
		&dest.Prefix,
		dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND, dpdkerrors.ROUTE_BAD_PORT),
	); err != nil {
		return fmt.Errorf("error deleting route: %w", err)
	}

	// some backend client (e.g., dpservice) does not install all received next hops for a destination.
	// if one hop for a destination is removed, other received available nexthops will not be installed
	// even though they exist in the received routing table.  e.g., private VIP frontends.
	// It is valid to do here, because intended deleted route is firstly removed from the routing table,
	// then this function is called.
	remainingHops := c.mbInstance.GetNextHopByVniAndDestination(destVni, dest)
	if len(remainingHops) > 0 {
		for _, h := range remainingHops {
			if h.Type != mbproto.NextHopType_STANDARD {
				continue
			}
			c.log.Info(fmt.Sprintf("Install the next available hop ul %s for ip %s, vni: %d", h, dest.String(), vni))
			if err := c.addLocalRoute(destVni, vni, dest, h); err != nil {
				return fmt.Errorf("error adding available next hop: %w", err)
			}
			break
		}
	}
	return nil
}

// isPrefixAllowedByPeeringPolicy reports whether any prefix in allowed contains
// the entire advertised prefix. An empty allowlist rejects every prefix.
func isPrefixAllowedByPeeringPolicy(prefix netip.Prefix, allowed []netip.Prefix) bool {
	advertised := prefix.Masked()
	for _, candidate := range allowed {
		if candidate.Contains(advertised.Addr()) && candidate.Bits() <= advertised.Bits() {
			return true
		}
	}
	return false
}

// isPeeringRouteAllowed reports whether prefix, announced by peeredVNI, may be
// imported into localVNI according to localVNI's prefix policy. Peering
// membership is established by the caller; a missing policy entry allows all
// prefixes.
func (c *MetalnetClient) isPeeringRouteAllowed(localVNI, peeredVNI uint32, prefix netip.Prefix) bool {
	peeredPrefixes, ok := c.metalnetCache.GetPeeredPrefixes(localVNI)
	if !ok {
		return true
	}
	allowed, configured := peeredPrefixes[peeredVNI]
	return !configured || isPrefixAllowedByPeeringPolicy(prefix, allowed)
}

// HandlePeeringRoutes applies an announcement (add=true) or withdrawal
// (add=false) received in source VNI sourceVNI to every local VNI peered with it.
//
// dest is the advertised prefix, and hop is its advertised next hop. Imported
// routes are installed in each available local VNI with sourceVNI as the next-hop
// VNI. Additions are filtered by each local VNI's prefix policy; withdrawals
// remove only an identical prefix previously imported from that same source VNI.
// Non-standard next hops are ignored.
func (c *MetalnetClient) HandlePeeringRoutes(sourceVNI mb.VNI, dest mb.Destination, hop mb.NextHop, add bool) error {
	var errStrs []string
	ctx := context.TODO()

	if hop.Type != mbproto.NextHopType_STANDARD {
		return nil
	}

	c.peeringMtx.Lock()
	defer c.peeringMtx.Unlock()

	// Find every local VNI that peers with `sourceVNI`. The incoming UPDATE was
	// announced on `sourceVNI`; we mirror its prefix into each peering local VNI's
	// table with `sourceVNI` as the next-hop (t_vni).
	peeringLocalVnis := c.metalnetCache.GetPeeringVnis(uint32(sourceVNI))

	for _, localVNI := range peeringLocalVnis.UnsortedList() {
		// The local VNI must have a dpdk route table (i.e., host an interface).
		vniAvail, err := c.dpdk.GetVni(ctx, localVNI, 0)
		if err != nil {
			errStrs = append(errStrs, fmt.Sprintf("error getting local vni %d from dpdk: %v", localVNI, err))
			continue
		}
		if !vniAvail.Spec.InUse {
			c.log.V(1).Info("Skipping peer route update for unavailable local VNI",
				"localVNI", localVNI, "sourceVNI", sourceVNI, "prefix", dest.Prefix, "add", add,
			)
			continue
		}

		if add {
			// Prefix policy applies to additions only, not withdrawals.
			if c.isPeeringRouteAllowed(localVNI, uint32(sourceVNI), dest.Prefix) {
				if err := c.addLocalRoute(sourceVNI, mb.VNI(localVNI), dest, hop); err != nil {
					errStrs = append(errStrs, err.Error())
				}
			}
		} else {
			routes, err := c.dpdk.ListRoutes(
				ctx,
				localVNI,
				dpdkerrors.Ignore(dpdkerrors.NO_VNI),
			)
			if err != nil {
				errStrs = append(errStrs, fmt.Sprintf(
					"error listing local vni %d routes; cannot remove peering route %s via remote vni %d, next hop %s: %v",
					localVNI, dest.Prefix, sourceVNI, hop.TargetAddress, err,
				))
				continue
			}

			importedFromPeer := false
			for _, route := range routes.Items {
				if route.Spec.Prefix != nil &&
					*route.Spec.Prefix == dest.Prefix &&
					route.Spec.NextHop != nil &&
					route.Spec.NextHop.VNI == uint32(sourceVNI) {
					importedFromPeer = true
					break
				}
			}

			if !importedFromPeer {
				// The prefix either is not installed or belongs to A or another
				// source. B's withdrawal does not own it and must not delete it.
				continue
			}

			if err := c.removeLocalRoute(sourceVNI, mb.VNI(localVNI), dest, hop); err != nil {
				errStrs = append(errStrs, err.Error())
			}
		}
	}

	if len(errStrs) > 0 {
		return errors.New(strings.Join(errStrs, "\n"))
	}
	return nil
}

func (c *MetalnetClient) AddRoute(vni mb.VNI, dest mb.Destination, hop mb.NextHop) error {
	c.log.V(1).Info("AddRoute", "VNI", vni, "dest", dest, "hop", hop)
	var errStrs []string

	isDefaultRoute, err := c.FilterDefaultRoute(AddDefaultRoute, vni, dest, hop)
	if err != nil {
		return fmt.Errorf("error handling default router change: %w", err)
	} else if isDefaultRoute {
		return nil
	}

	// skip non-default routes from the public VNI — the public VNI has no
	// corresponding VNI in dpservice, so these routes cannot be installed
	if uint32(vni) == c.DefaultRouterAddress.PublicVNI {
		return nil
	}

	// If any local vni declares a peering with `vni`, then we may be
	// subscribed to `vni` solely to mirror its routes into that local vni
	// via HandlePeeringRoutes — the own-vni table may legitimately not
	// exist on this hypervisor. In that case, NO_VNI from the own-vni
	// install is expected, not an error.
	hasPeeringTarget := c.metalnetCache.GetPeeringVnis(uint32(vni)).Len() > 0

	// Mirror into peering local vnis first (its success determines whether
	// the own-vni NO_VNI below is expected).
	if err := c.HandlePeeringRoutes(vni, dest, hop, true); err != nil {
		errStrs = append(errStrs, err.Error())
	}

	if err := c.addLocalRoute(vni, vni, dest, hop); err != nil {
		if !dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NO_VNI) || !hasPeeringTarget {
			errStrs = append(errStrs, err.Error())
		}
	}

	if len(errStrs) > 0 {
		return errors.New(strings.Join(errStrs, "\n"))
	}

	return nil
}

func (c *MetalnetClient) RemoveRoute(vni mb.VNI, dest mb.Destination, hop mb.NextHop) error {
	c.log.V(1).Info("RemoveRoute", "VNI", vni, "dest", dest, "hop", hop)
	var errStrs []string

	isDefaultRoute, err := c.FilterDefaultRoute(RemoveDefaultRoute, vni, dest, hop)
	if err != nil {
		return fmt.Errorf("error handling default router change: %w", err)
	} else if isDefaultRoute {
		return nil
	}

	// skip non-default routes from the public VNI — the public VNI has no
	// corresponding VNI in dpservice, so these routes cannot be installed
	if uint32(vni) == c.DefaultRouterAddress.PublicVNI {
		return nil
	}

	hasPeeringTarget := c.metalnetCache.GetPeeringVnis(uint32(vni)).Len() > 0

	if err := c.HandlePeeringRoutes(vni, dest, hop, false); err != nil {
		errStrs = append(errStrs, err.Error())
	}

	if err := c.removeLocalRoute(vni, vni, dest, hop); err != nil {
		if !dpdkerrors.IsStatusErrorCode(err, dpdkerrors.NO_VNI) || !hasPeeringTarget {
			errStrs = append(errStrs, err.Error())
		}
	}

	if len(errStrs) > 0 {
		return errors.New(strings.Join(errStrs, "\n"))
	}

	return nil
}

// CleanupNotAllowedPeeringRoutes removes routes imported into localVNI from
// source VNI peeredVNI that no longer match the current prefix policy. It
// preserves allowed routes and the peering cache. The caller must update the
// prefix policy before calling this method and replay peeredVNI afterward to
// import newly eligible routes.
func (c *MetalnetClient) CleanupNotAllowedPeeringRoutes(localVNI, peeredVNI uint32) error {
	c.peeringMtx.Lock()
	defer c.peeringMtx.Unlock()

	ctx := context.TODO()
	routes, err := c.dpdk.ListRoutes(ctx, localVNI, dpdkerrors.Ignore(dpdkerrors.NO_VNI))
	if err != nil {
		return fmt.Errorf("error listing dpdk routes for vni %d: %w", localVNI, err)
	}

	for _, route := range routes.Items {
		if route.Spec.Prefix == nil || route.Spec.NextHop == nil ||
			route.Spec.NextHop.VNI != peeredVNI ||
			c.isPeeringRouteAllowed(localVNI, peeredVNI, *route.Spec.Prefix) {
			continue
		}
		if _, err := c.dpdk.DeleteRoute(
			ctx,
			localVNI,
			route.Spec.Prefix,
			dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND, dpdkerrors.ROUTE_BAD_PORT),
		); err != nil {
			return fmt.Errorf("error deleting disallowed route %s in vni %d via %d: %w", route.Spec.Prefix, localVNI, peeredVNI, err)
		}
	}
	return nil
}

func (c *MetalnetClient) CleanupNotPeeredRoutes(vni uint32) error {
	ctx := context.TODO()
	routes, err := c.dpdk.ListRoutes(ctx, vni)
	if err != nil {
		return fmt.Errorf("error listing dpdk routes for vni %d: %w", vni, err)
	}

	set, ok := c.metalnetCache.GetPeerVnis(uint32(vni))

	// loop over all routes and delete the ones that are not peered
	for _, route := range routes.Items {
		// only delete route if it is not the local vni and not peered
		if route.Spec.NextHop.VNI != vni && (ok && !set.Has(route.Spec.NextHop.VNI)) {
			if _, err := c.dpdk.DeleteRoute(
				ctx,
				vni,
				route.Spec.Prefix,
				dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND, dpdkerrors.ROUTE_BAD_PORT),
			); err != nil {
				return fmt.Errorf("error deleting route: %w", err)
			}
		}
	}

	return nil
}

// CleanupPeeringPair takes the list-delete-remove sequence under the same
// lock HandlePeeringRoutes uses, so a route announced mid-removal cannot
// outlive the cache entry. Availability must be read under this lock: a newer
// local route table may already contain an imported route.
func (c *MetalnetClient) CleanupPeeringPair(vni, peeredVNI uint32) error {
	c.peeringMtx.Lock()
	defer c.peeringMtx.Unlock()

	// If the peered VNI is the same as the local one, do not remove any routes from `dpservice`.
	// This is a safety measure since the API should not allow self-peering.
	if vni != peeredVNI {
		localVni, err := c.dpdk.GetVni(context.TODO(), vni, 0)
		if err != nil {
			return fmt.Errorf("error getting local vni %d from dpdk: %w", vni, err)
		}
		if localVni.Spec.InUse {
			if err := c.cleanupPeeredRoutesViaLocked(vni, peeredVNI); err != nil {
				return err
			}
		}
	}
	return c.metalnetCache.RemoveVniFromPeerVnis(vni, peeredVNI)
}

// cleanupPeeredRoutesViaLocked deletes every route installed in `vni`'s dpdk
// route table whose next-hop vni equals `peeredVNI`. Caller must hold peeringMtx.
func (c *MetalnetClient) cleanupPeeredRoutesViaLocked(vni, peeredVNI uint32) error {
	ctx := context.TODO()
	routes, err := c.dpdk.ListRoutes(ctx, vni)
	if err != nil {
		return fmt.Errorf("error listing dpdk routes for vni %d: %w", vni, err)
	}

	for _, route := range routes.Items {
		if route.Spec.NextHop.VNI != peeredVNI {
			continue
		}
		if _, err := c.dpdk.DeleteRoute(
			ctx,
			vni,
			route.Spec.Prefix,
			dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND, dpdkerrors.ROUTE_BAD_PORT),
		); err != nil {
			return fmt.Errorf("error deleting peered route in vni %d via %d: %w", vni, peeredVNI, err)
		}
	}
	return nil
}

func (c *MetalnetClient) SetDefaultRouterAddress(address netip.Addr) {
	c.DefaultRouterAddress.RouterAddress = address
	c.DefaultRouterAddress.SetBySubsciption = true
}

func (c *MetalnetClient) handleDefaultRouterChange(operation DefaultRouteOperation, prefix netip.Prefix) error {

	defaultRoutePrefix := prefix
	ctx := context.TODO()

	existingVNIs := c.mbInstance.GetSubscribedVnis()

	for _, vni := range existingVNIs {
		if uint32(vni) == c.DefaultRouterAddress.PublicVNI {
			continue
		}

		if operation == RemoveDefaultRoute {
			if _, err := c.dpdk.DeleteRoute(
				ctx,
				uint32(vni),
				&defaultRoutePrefix,
				dpdkerrors.Ignore(dpdkerrors.NO_VNI, dpdkerrors.ROUTE_NOT_FOUND),
			); err != nil {
				return fmt.Errorf("error deleting default route: %w", err)
			}
		}

		if operation == AddDefaultRoute {
			if _, err := c.dpdk.CreateRoute(ctx, &dpdk.Route{
				RouteMeta: dpdk.RouteMeta{
					VNI: uint32(vni),
				},
				Spec: dpdk.RouteSpec{
					Prefix: &defaultRoutePrefix,
					NextHop: &dpdk.RouteNextHop{
						VNI: uint32(vni),
						IP:  &c.DefaultRouterAddress.RouterAddress,
					},
				},
			},
				dpdkerrors.Ignore(dpdkerrors.ROUTE_EXISTS),
			); err != nil {
				return fmt.Errorf("error creating default route: %w", err)
			}

		}

	}

	return nil
}

func (c *MetalnetClient) FilterDefaultRoute(operation DefaultRouteOperation, vni mb.VNI, dest mb.Destination, hop mb.NextHop) (bool, error) {
	if uint32(vni) != c.DefaultRouterAddress.PublicVNI {
		return false, nil
	}

	if dest.Prefix.Bits() == 0 {
		// handle default router change by setting the default router address and adding/removing default routes for all existing VNIs
		c.DefaultRouterAddress.RWMutex.Lock()
		defer c.DefaultRouterAddress.RWMutex.Unlock()

		if operation == AddDefaultRoute {
			c.SetDefaultRouterAddress(hop.TargetAddress)
		} else {
			c.SetDefaultRouterAddress(netip.Addr{})
		}

		if err := c.handleDefaultRouterChange(operation, dest.Prefix); err != nil {
			return true, fmt.Errorf("error handling default router change: %w, operation %d", err, operation)
		}

		return true, nil
	}

	return false, nil
}

// detectLBTargetRouteDrift reports (as an error) any divergence between
// dpservice LB targets under uid and metalbond's expected hops for (vni, dest).
// Read-only. Bidirectional:
//   - unexpected: dpservice has targets metalbond does not know
//   - missing:    metalbond has hops that dpservice is missing
//
// If metalbond has no hops for (vni, dest), the unexpected check is skipped
// (partial-replay grace); direction 2 is vacuous.
func (c *MetalnetClient) detectLBTargetRouteDrift(
	ctx context.Context, uid string, vni mb.VNI, dest mb.Destination,
) error {
	targets, err := c.dpdk.ListLoadBalancerTargets(ctx, uid,
		dpdkerrors.Ignore(dpdkerrors.NO_LB))
	if err != nil {
		return fmt.Errorf("list lb targets: %w", err)
	}
	hops := c.mbInstance.GetNextHopByVniAndDestination(vni, dest)

	// Direction 1: unexpected in dpservice
	var driftErrs []error
	if len(hops) == 0 {
		c.log.V(1).Info("skipping LB target 'unexpected' check: no hops known",
			"vni", vni, "dest", dest, "lb", uid)
	} else {
		for _, t := range targets.Items {
			match := false
			for _, h := range hops {
				if h.Type == mbproto.NextHopType_LOADBALANCER_TARGET &&
					t.Spec.TargetIP.String() == h.TargetAddress.String() {
					match = true
					break
				}
			}
			if !match {
				driftErrs = append(driftErrs, fmt.Errorf(
					"unexpected lb target in dpservice: lb=%s vni=%d dest=%s target=%s",
					uid, vni, dest, t.Spec.TargetIP))
			}
		}
	}

	// Direction 2: missing from dpservice
	for _, h := range hops {
		if h.Type != mbproto.NextHopType_LOADBALANCER_TARGET {
			continue
		}
		matched := false
		for _, t := range targets.Items {
			if t.Spec.TargetIP.String() == h.TargetAddress.String() {
				matched = true
				break
			}
		}
		if !matched {
			driftErrs = append(driftErrs, fmt.Errorf(
				"missing lb target in dpservice: lb=%s vni=%d dest=%s target=%s",
				uid, vni, dest, h.TargetAddress))
		}
	}

	return errors.Join(driftErrs...)
}

// detectNeighbouringNATRouteDrift reports (as an error) any divergence between
// dpservice neighbor NAT entries under natIP and metalbond's expected hops
// for (vni, dest). Read-only. Bidirectional (see detectLBTargetRouteDrift).
func (c *MetalnetClient) detectNeighbouringNATRouteDrift(
	ctx context.Context, natIP netip.Addr, vni mb.VNI, dest mb.Destination,
) error {
	nats, err := c.dpdk.ListNeighborNats(ctx, &natIP)
	if err != nil {
		return fmt.Errorf("list neighbor nats for %s: %w", natIP, err)
	}
	hops := c.mbInstance.GetNextHopByVniAndDestination(vni, dest)

	natMatch := func(n dpdk.Nat, h mb.NextHop) bool {
		return h.Type == mbproto.NextHopType_NAT &&
			n.Spec.MinPort == uint32(h.NATPortRangeFrom) &&
			n.Spec.MaxPort == uint32(h.NATPortRangeTo) &&
			n.Spec.UnderlayRoute.String() == h.TargetAddress.String()
	}

	// Direction 1: unexpected in dpservice
	var driftErrs []error
	if len(hops) == 0 {
		c.log.V(1).Info("skipping neighbor NAT 'unexpected' check: no hops known",
			"vni", vni, "natIP", natIP)
	} else {
		for _, n := range nats.Items {
			matched := false
			for _, h := range hops {
				if natMatch(n, h) {
					matched = true
					break
				}
			}
			if !matched {
				driftErrs = append(driftErrs, fmt.Errorf(
					"unexpected neighbor NAT in dpservice: natIP=%s vni=%d ports=%d-%d ul=%s",
					natIP, n.Spec.Vni, n.Spec.MinPort, n.Spec.MaxPort, n.Spec.UnderlayRoute))
			}
		}
	}

	// Direction 2: missing from dpservice
	for _, h := range hops {
		if h.Type != mbproto.NextHopType_NAT {
			continue
		}
		matched := false
		for _, n := range nats.Items {
			if natMatch(n, h) {
				matched = true
				break
			}
		}
		if !matched {
			driftErrs = append(driftErrs, fmt.Errorf(
				"missing neighbor NAT in dpservice: natIP=%s vni=%d ports=%d-%d ul=%s",
				natIP, vni, h.NATPortRangeFrom, h.NATPortRangeTo, h.TargetAddress))
		}
	}

	return errors.Join(driftErrs...)
}
