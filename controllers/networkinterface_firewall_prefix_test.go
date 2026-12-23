// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"net/netip"
	"testing"

	dpdk "github.com/ironcore-dev/dpservice/go/dpservice-go/api"
	dpdkclient "github.com/ironcore-dev/dpservice/go/dpservice-go/client"
	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

type capturingFirewallDPDKClient struct {
	dpdkclient.Client
	rule *dpdk.FirewallRule
}

func (c *capturingFirewallDPDKClient) CreateFirewallRule(_ context.Context, rule *dpdk.FirewallRule, _ ...[]uint32) (*dpdk.FirewallRule, error) {
	c.rule = rule
	return &dpdk.FirewallRule{}, nil
}

func TestCreateDPDKFwRuleDefaultPrefixes(t *testing.T) {
	tests := []struct {
		name                  string
		ipFamily              corev1.IPFamily
		direction             metalnetv1alpha1.FirewallRuleDirection
		sourcePrefix          *metalnetv1alpha1.IPPrefix
		destinationPrefix     *metalnetv1alpha1.IPPrefix
		wantSourcePrefix      string
		wantDestinationPrefix string
	}{
		{
			name:      "IPv4 ingress",
			ipFamily:  corev1.IPv4Protocol,
			direction: metalnetv1alpha1.FirewallRuleDirectionIngress,
			destinationPrefix: &metalnetv1alpha1.IPPrefix{
				Prefix: netip.MustParsePrefix("192.0.2.0/24"),
			},
			wantSourcePrefix:      "0.0.0.0/0",
			wantDestinationPrefix: "192.0.2.0/24",
		},
		{
			name:      "IPv4 egress",
			ipFamily:  corev1.IPv4Protocol,
			direction: metalnetv1alpha1.FirewallRuleDirectionEgress,
			sourcePrefix: &metalnetv1alpha1.IPPrefix{
				Prefix: netip.MustParsePrefix("192.0.2.0/24"),
			},
			wantSourcePrefix:      "192.0.2.0/24",
			wantDestinationPrefix: "0.0.0.0/0",
		},
		{
			name:      "IPv6 ingress",
			ipFamily:  corev1.IPv6Protocol,
			direction: metalnetv1alpha1.FirewallRuleDirectionIngress,
			destinationPrefix: &metalnetv1alpha1.IPPrefix{
				Prefix: netip.MustParsePrefix("2001:db8::/32"),
			},
			wantSourcePrefix:      "::/0",
			wantDestinationPrefix: "2001:db8::/32",
		},
		{
			name:      "IPv6 egress",
			ipFamily:  corev1.IPv6Protocol,
			direction: metalnetv1alpha1.FirewallRuleDirectionEgress,
			sourcePrefix: &metalnetv1alpha1.IPPrefix{
				Prefix: netip.MustParsePrefix("2001:db8::/32"),
			},
			wantSourcePrefix:      "2001:db8::/32",
			wantDestinationPrefix: "::/0",
		},
	}

	protocolType := metalnetv1alpha1.FirewallRuleProtocolTypeICMP
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dpdkClient := &capturingFirewallDPDKClient{}
			reconciler := &NetworkInterfaceReconciler{DPDK: dpdkClient}
			rule := &metalnetv1alpha1.FirewallRule{
				Direction:         tt.direction,
				IpFamily:          tt.ipFamily,
				SourcePrefix:      tt.sourcePrefix,
				DestinationPrefix: tt.destinationPrefix,
				ProtocolMatch:     &metalnetv1alpha1.ProtocolMatch{ProtocolType: &protocolType},
			}

			if err := reconciler.createDPDKFwRule(context.Background(), &metalnetv1alpha1.NetworkInterface{}, rule); err != nil {
				t.Fatalf("createDPDKFwRule() unexpected error: %v", err)
			}
			if dpdkClient.rule == nil {
				t.Fatal("CreateFirewallRule() was not called")
			}
			if got := dpdkClient.rule.Spec.SourcePrefix; got == nil || got.String() != tt.wantSourcePrefix {
				t.Errorf("source prefix = %v, want %s", got, tt.wantSourcePrefix)
			}
			if got := dpdkClient.rule.Spec.DestinationPrefix; got == nil || got.String() != tt.wantDestinationPrefix {
				t.Errorf("destination prefix = %v, want %s", got, tt.wantDestinationPrefix)
			}
		})
	}
}
