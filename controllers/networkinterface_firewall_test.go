// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"testing"

	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
)

type firewallErrorDPDKClient struct {
	dpdkclient.Client
	err error
}

func (c *firewallErrorDPDKClient) CreateFirewallRule(context.Context, *dpdk.FirewallRule, ...[]uint32) (*dpdk.FirewallRule, error) {
	return &dpdk.FirewallRule{Status: dpdk.Status{Code: 500}}, c.err
}

func TestCreateDPDKFwRulePropagatesDPDKErrors(t *testing.T) {
	wantErr := errors.New("firewall rule rejected")
	protocolType := metalnetv1alpha1.FirewallRuleProtocolTypeICMP
	reconciler := &NetworkInterfaceReconciler{
		DPDK: &firewallErrorDPDKClient{err: wantErr},
	}

	err := reconciler.createDPDKFwRule(context.Background(),
		&metalnetv1alpha1.NetworkInterface{},
		&metalnetv1alpha1.FirewallRule{
			ProtocolMatch: &metalnetv1alpha1.ProtocolMatch{ProtocolType: &protocolType},
		},
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("createDPDKFwRule() error = %v, want %v", err, wantErr)
	}
}
