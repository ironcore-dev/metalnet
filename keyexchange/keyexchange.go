// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

// Package keyexchange is what metalnet knows of a Key exchange: the component that gets the keys of
// encrypted Networks into dpservice. metalnet decides which VNIs this node needs keys for, and reports
// whether they are there. Agreeing on keys with the other nodes and installing them in dpservice is
// up to the Key exchange, which metalnet knows nothing else of.
//
// metalnet runs without one, and then encrypts nothing. A build that has one passes it to the
// reconcilers, adds it to the manager if it has background work, and calls Init once before the
// manager starts.
package keyexchange

import "context"

// Client is a Key exchange. Every type in it is built in, so that an implementation meets it without
// importing metalnet.
//
// metalnet relies on this contract:
//
//   - Every method is safe for concurrent use. metalnet holds no lock around its calls, so the only
//     locking is the Key exchange's own.
//   - Init, Subscribe and Unsubscribe are idempotent.
//   - KeyStatus reports ready only for keys this process has confirmed with its key exchange. Keys
//     merely found in dpservice at startup are not ready.
//   - KeyStatusChanges never holds up the Key exchange's own work and is never sent to under its lock.
//     Changes coalesce per VNI, and the last one for each VNI is always delivered.
//   - Unsubscribe works for a VNI this process never subscribed, as after a restart of metalnet.
type Client interface {
	// Init names this node and its host prefix, the /64 its underlay addresses come from. metalnet
	// calls it once at startup, before anything else.
	Init(ctx context.Context, clientName, clientPrefix string) error
	// Subscribe makes this node a member of the VNI's group, so that keys are installed for it.
	// metalnet calls it again whenever it reconciles a Network that encrypts and has an interface on
	// this node.
	Subscribe(ctx context.Context, vni uint32) error
	// Unsubscribe leaves the VNI's group, which removes its keys. metalnet records a subscription in a
	// finalizer on the Network, and removes that only once Unsubscribe returned nil.
	Unsubscribe(ctx context.Context, vni uint32) error
	// KeyStatus tells whether keys are installed in the VNI for egress and ingress with at least one
	// peer. message says what stands in the way, such as an install that keeps failing for one peer,
	// even while another keeps the VNI ready. It goes into the Network's status as it is.
	KeyStatus(ctx context.Context, vni uint32) (ready bool, message string, err error)
	// KeyStatusChanges names the VNIs whose KeyStatus may have changed. metalnet asks KeyStatus again
	// for each.
	KeyStatusChanges() <-chan uint32
}
