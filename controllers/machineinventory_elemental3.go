/*
Copyright © 2022 - 2026 SUSE LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	systemagent "github.com/rancher/elemental-operator/internal/system-agent"
	"github.com/rancher/elemental-operator/pkg/util"
)

// inventoryAnnotation returns the value of an annotation the registration server stores with the registration's
// label prefix (elemental.cattle.io/ by default), whatever the prefix.
func inventoryAnnotation(mInventory *elementalv1.MachineInventory, name string) (string, bool) {
	for k, v := range mInventory.Annotations {
		if k == name || strings.HasSuffix(k, "/"+name) {
			return v, true
		}
	}
	return "", false
}

// newElemental3ResetPlan returns the reset plan of an Elemental 3 machine. As for Elemental 2, the system agent
// boots the machine into its recovery system once and the recovery system reinstalls it after registering again.
// The recovery system of an Elemental 3 machine is its installer medium (with the seed medium's registration and
// client, see elemental3LiveSetup); it resets only when it finds the request this plan leaves on the EFI partition,
// so that a recovery boot by hand never wipes a machine. Nothing is written with the agent's file mechanism: the EFI
// partition is FAT, which may refuse the owner and mode the agent sets.
func (r *MachineInventoryReconciler) newElemental3ResetPlan(ctx context.Context, resetNetwork bool) (string, []byte, error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.Info("Creating new Elemental 3 Reset plan secret")
	if resetNetwork {
		logger.Info("The network configuration of an Elemental 3 machine comes from its installer medium: not reset")
	}

	request := elemental3EfiMount + "/" + elemental3ResetRequest
	resetPlan := systemagent.Plan{
		OneTimeInstructions: []systemagent.OneTimeInstruction{
			{CommonInstruction: systemagent.CommonInstruction{
				Name:    "request the reset from the recovery system",
				Command: "/bin/sh",
				Args: []string{"-c", fmt.Sprintf("mkdir -p %s && echo %q > %s && sync",
					elemental3EfiMount+"/"+strings.Split(elemental3ResetRequest, "/")[0],
					time.Now().UTC().Format(time.RFC3339), request)},
			}},
			{CommonInstruction: systemagent.CommonInstruction{
				Name:    "configure next boot to recovery mode",
				Command: "grub2-editenv",
				Args:    []string{elemental3EfiMount + "/grubenv", "set", "next_entry=recovery"},
			}},
			{CommonInstruction: systemagent.CommonInstruction{
				Name:    "schedule reboot",
				Command: "shutdown",
				Args:    []string{"-r", "+1"}, // Need to have time to confirm plan execution before rebooting
			}},
		},
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(resetPlan); err != nil {
		return "", nil, fmt.Errorf("failed to encode plan: %w", err)
	}
	plan := buf.Bytes()
	return util.PlanChecksum(plan), plan, nil
}

// setElemental3ConfigurationCondition reports on the MachineInventory of an Elemental 3 machine which settings of
// its MachineRegistration the machine does not apply (the registration server lists them in an annotation).
func setElemental3ConfigurationCondition(mInventory *elementalv1.MachineInventory) {
	if !isElemental3Inventory(mInventory) {
		return
	}
	ignored, _ := inventoryAnnotation(mInventory, elementalv1.MachineInventoryIgnoredSettingsAnnotation)
	if ignored == "" {
		meta.SetStatusCondition(&mInventory.Status.Conditions, metav1.Condition{
			Type:    elementalv1.ConfigurationAppliedCondition,
			Reason:  elementalv1.Elemental3SettingsAppliedReason,
			Status:  metav1.ConditionTrue,
			Message: "every setting of the MachineRegistration applies to this Elemental 3 machine",
		})
		return
	}
	meta.SetStatusCondition(&mInventory.Status.Conditions, metav1.Condition{
		Type:   elementalv1.ConfigurationAppliedCondition,
		Reason: elementalv1.Elemental3SettingsIgnoredReason,
		Status: metav1.ConditionFalse,
		Message: "not applied on Elemental 3 (the installer medium provides them): " + ignored +
			"; the machine registered and installed without them",
	})
}
