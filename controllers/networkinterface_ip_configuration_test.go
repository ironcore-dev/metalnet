// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"testing"

	metalnetv1alpha1 "github.com/ironcore-dev/metalnet/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestIsValidIPConfigurationAlignment(t *testing.T) {
	tests := []struct {
		name       string
		ips        []metalnetv1alpha1.IP
		ipFamilies []corev1.IPFamily
		wantValid  bool
	}{
		{
			name:       "aligned IPv4",
			ips:        []metalnetv1alpha1.IP{metalnetv1alpha1.MustParseIP("10.0.0.1")},
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
			wantValid:  true,
		},
		{
			name: "aligned dual stack",
			ips: []metalnetv1alpha1.IP{
				metalnetv1alpha1.MustParseIP("10.0.0.1"),
				metalnetv1alpha1.MustParseIP("2001:db8::1"),
			},
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			wantValid:  true,
		},
		{
			name:       "missing IP for family",
			ips:        []metalnetv1alpha1.IP{metalnetv1alpha1.MustParseIP("10.0.0.1")},
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			wantValid:  false,
		},
		{
			name: "extra IP",
			ips: []metalnetv1alpha1.IP{
				metalnetv1alpha1.MustParseIP("10.0.0.1"),
				metalnetv1alpha1.MustParseIP("2001:db8::1"),
			},
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol},
			wantValid:  false,
		},
		{
			name: "reversed dual stack addresses",
			ips: []metalnetv1alpha1.IP{
				metalnetv1alpha1.MustParseIP("2001:db8::1"),
				metalnetv1alpha1.MustParseIP("10.0.0.1"),
			},
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			wantValid:  false,
		},
	}

	reconciler := &NetworkInterfaceReconciler{EnableIPv6Support: true}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Errorf("IP configuration validation or lookup panicked: %v", recovered)
				}
			}()

			valid, err := reconciler.isValidIPConfiguration(tt.ips, tt.ipFamilies)
			if valid != tt.wantValid {
				t.Errorf("isValidIPConfiguration() valid = %t, want %t (error: %v)", valid, tt.wantValid, err)
			}
			if tt.wantValid && err != nil {
				t.Errorf("isValidIPConfiguration() unexpected error: %v", err)
			}
			if !tt.wantValid && err == nil {
				t.Error("isValidIPConfiguration() returned no error for invalid configuration")
			}
			if !valid {
				return
			}

			for i, family := range tt.ipFamilies {
				got := getIP(family, tt.ipFamilies, tt.ips)
				if gotFamily := metalnetv1alpha1.NewIP(got).Family(); gotFamily != family {
					t.Errorf("getIP(%s) = %s, which has family %s", family, got, gotFamily)
				}
				if tt.wantValid && got != tt.ips[i].Addr {
					t.Errorf("getIP(%s) = %s, want %s", family, got, tt.ips[i].Addr)
				}
			}
		})
	}
}
