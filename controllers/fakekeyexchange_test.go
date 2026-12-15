// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"sync"

	"github.com/ironcore-dev/metalnet/keyexchange"
)

var _ keyexchange.Client = (*fakeKeyExchange)(nil)

// keyExchangeCall is one call metalnet made of a Key exchange.
type keyExchangeCall struct {
	Method string
	VNI    uint32
}

// fakeKeyExchange records what metalnet asks of it, and reports what a spec sets.
type fakeKeyExchange struct {
	changes chan uint32

	mtx    sync.Mutex
	calls  []keyExchangeCall
	status map[uint32]fakeKeyStatus
	// what Unsubscribe returns
	unsubscribeErr error
}

type fakeKeyStatus struct {
	ready   bool
	message string
}

func newFakeKeyExchange() *fakeKeyExchange {
	return &fakeKeyExchange{changes: make(chan uint32, 16), status: map[uint32]fakeKeyStatus{}}
}

func (f *fakeKeyExchange) record(method string, vni uint32) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.calls = append(f.calls, keyExchangeCall{Method: method, VNI: vni})
}

func (f *fakeKeyExchange) Init(_ context.Context, _, _ string) error {
	f.record("Init", 0)
	return nil
}

func (f *fakeKeyExchange) Subscribe(_ context.Context, vni uint32) error {
	f.record("Subscribe", vni)
	return nil
}

func (f *fakeKeyExchange) Unsubscribe(_ context.Context, vni uint32) error {
	f.record("Unsubscribe", vni)
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return f.unsubscribeErr
}

func (f *fakeKeyExchange) KeyStatus(_ context.Context, vni uint32) (bool, string, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	st := f.status[vni]
	return st.ready, st.message, nil
}

func (f *fakeKeyExchange) KeyStatusChanges() <-chan uint32 {
	return f.changes
}

// setKeyStatus changes what KeyStatus reports for vni, and names it on KeyStatusChanges.
func (f *fakeKeyExchange) setKeyStatus(vni uint32, ready bool, message string) {
	f.mtx.Lock()
	f.status[vni] = fakeKeyStatus{ready: ready, message: message}
	f.mtx.Unlock()
	f.changes <- vni
}

func (f *fakeKeyExchange) setUnsubscribeErr(err error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.unsubscribeErr = err
}

// recorded returns the calls made so far.
func (f *fakeKeyExchange) recorded() []keyExchangeCall {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return append([]keyExchangeCall{}, f.calls...)
}

// subscribed tells whether the last call about vni subscribed it.
func (f *fakeKeyExchange) subscribed(vni uint32) bool {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].VNI == vni {
			return f.calls[i].Method == "Subscribe"
		}
	}
	return false
}
