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
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	systemagent "github.com/rancher/elemental-operator/internal/system-agent"
	"github.com/rancher/elemental-operator/pkg/network"
	"github.com/rancher/elemental-operator/pkg/test"
)

var _ = Describe("reset of an Elemental 3 machine", Label("elemental3"), func() {
	var r *MachineInventoryReconciler
	var mInventory *elementalv1.MachineInventory
	var key types.NamespacedName

	reconcileOnce := func() {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).ToNot(HaveOccurred())
	}

	BeforeEach(func() {
		r = &MachineInventoryReconciler{Client: cl}
		mInventory = &elementalv1.MachineInventory{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "e3-machine-reset",
				Namespace: "default",
				Annotations: map[string]string{
					elementalv1.MachineInventoryResettableAnnotation: "true",
					"elemental.cattle.io/installer":                  "elemental3",
				},
				Finalizers: []string{elementalv1.MachineInventoryFinalizer},
			},
			// A network configuration of the registration: an Elemental 2 machine would reset it too.
			Spec: elementalv1.MachineInventorySpec{Network: elementalv1.NetworkConfig{Configurator: network.ConfiguratorNmstate}},
		}
		key = types.NamespacedName{Name: mInventory.Name, Namespace: mInventory.Namespace}
		Expect(cl.Create(ctx, mInventory)).To(Succeed())
		reconcileOnce() // plan secret
		Expect(cl.Delete(ctx, mInventory)).To(Succeed())
		reconcileOnce() // reset plan
		reconcileOnce() // plan status
	})

	AfterEach(func() {
		// envtest runs no garbage collector: the plan secret goes by hand.
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
		Expect(test.CleanupAndWait(ctx, cl, mInventory, secret)).To(Succeed())
	})

	It("boots the recovery system once with a reset request, and holds the MachineInventory until the plan is applied", func() {
		planSecret := &corev1.Secret{}
		Expect(cl.Get(ctx, key, planSecret)).To(Succeed())
		Expect(planSecret.Annotations[elementalv1.PlanTypeAnnotation]).To(Equal(elementalv1.PlanTypeReset))

		plan := systemagent.Plan{}
		Expect(json.Unmarshal(planSecret.Data["plan"], &plan)).To(Succeed())
		Expect(plan.Files).To(BeEmpty(), "nothing goes to /oem (no such partition) nor through the agent's file writer onto FAT")
		Expect(plan.OneTimeInstructions).To(HaveLen(3))
		request := plan.OneTimeInstructions[0]
		Expect(request.Command).To(Equal("/bin/sh"))
		Expect(request.Args).To(HaveLen(2))
		Expect(request.Args[1]).To(HavePrefix("mkdir -p /boot/elemental && echo "))
		Expect(request.Args[1]).To(HaveSuffix(" > /boot/elemental/reset-request && sync"))
		Expect(plan.OneTimeInstructions[1].Command).To(Equal("grub2-editenv"))
		Expect(plan.OneTimeInstructions[1].Args).To(Equal([]string{"/boot/grubenv", "set", "next_entry=recovery"}))
		Expect(plan.OneTimeInstructions[2].Command).To(Equal("shutdown"))
		Expect(plan.OneTimeInstructions[2].Args).To(Equal([]string{"-r", "+1"}))
		for _, in := range plan.OneTimeInstructions {
			Expect(in.Args).ToNot(ContainElement("--reset-network"), "the network comes from the installer medium")
			Expect(strings.Join(in.Args, " ")).ToNot(ContainSubstring("/oem/"))
		}

		Expect(cl.Get(ctx, key, mInventory)).To(Succeed())
		Expect(mInventory.Status.Plan.Checksum).ToNot(BeEmpty())
		Expect(mInventory.Finalizers).To(ContainElement(elementalv1.MachineInventoryFinalizer))

		// The agent applied the plan: the MachineInventory goes; the recovery system then registers the machine again.
		planSecret.Data["applied-checksum"] = []byte("applied")
		Expect(cl.Update(ctx, planSecret)).To(Succeed())
		reconcileOnce()
		Expect(apierrors.IsNotFound(cl.Get(ctx, key, mInventory))).To(BeTrue())
	})

	It("writes the request where the recovery system's script looks for it", func() {
		Expect(elemental3LiveSetup).To(ContainSubstring("blkid -L " + elemental3EfiLabel))
		Expect(elemental3LiveSetup).To(ContainSubstring(`"$mnt/` + elemental3ResetRequest + `"`))
		_, planBytes, err := r.newElemental3ResetPlan(ctx, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(planBytes)).To(ContainSubstring(elemental3EfiMount + "/" + elemental3ResetRequest))
	})
})

var _ = Describe("Elemental 3 settings that do not apply", Label("elemental3"), func() {
	var r *MachineInventoryReconciler
	var e3, e2 *elementalv1.MachineInventory

	BeforeEach(func() {
		r = &MachineInventoryReconciler{Client: cl}
		e3 = &elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{
			Name: "e3-machine-settings", Namespace: "default",
			Finalizers: []string{elementalv1.MachineInventoryFinalizer},
			Annotations: map[string]string{
				"elemental.cattle.io/installer":        "elemental3",
				"elemental.cattle.io/ignored-settings": "cloud-config, install.iso",
			},
		}}
		e2 = &elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{
			Name: "e2-machine-settings", Namespace: "default",
			Finalizers:  []string{elementalv1.MachineInventoryFinalizer},
			Annotations: map[string]string{"elemental.cattle.io/installer": "elemental2"},
		}}
		Expect(cl.Create(ctx, e3)).To(Succeed())
		Expect(cl.Create(ctx, e2)).To(Succeed())
	})

	AfterEach(func() {
		secrets := []client.Object{e3, e2}
		for _, o := range []*elementalv1.MachineInventory{e3, e2} {
			secrets = append(secrets, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace}})
		}
		Expect(test.CleanupAndWait(ctx, cl, secrets...)).To(Succeed())
	})

	reconcileAll := func(objs ...*elementalv1.MachineInventory) {
		GinkgoHelper()
		for _, o := range objs {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(o)})
			Expect(err).ToNot(HaveOccurred())
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed())
		}
	}

	It("reports them in the ConfigurationApplied condition of the Elemental 3 machine", func() {
		reconcileAll(e3, e2)
		cond := meta.FindStatusCondition(e3.Status.Conditions, elementalv1.ConfigurationAppliedCondition)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(elementalv1.Elemental3SettingsIgnoredReason))
		Expect(cond.Message).To(ContainSubstring("cloud-config, install.iso"))
		Expect(meta.FindStatusCondition(e3.Status.Conditions, elementalv1.ReadyCondition)).ToNot(BeNil(), "the machine is not held back")

		Expect(meta.FindStatusCondition(e2.Status.Conditions, elementalv1.ConfigurationAppliedCondition)).To(BeNil(),
			"Elemental 2 machines apply every setting: no condition")

		// The registration server removes the list when nothing is ignored any more.
		delete(e3.Annotations, "elemental.cattle.io/ignored-settings")
		Expect(cl.Update(ctx, e3)).To(Succeed())
		reconcileAll(e3)
		cond = meta.FindStatusCondition(e3.Status.Conditions, elementalv1.ConfigurationAppliedCondition)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(elementalv1.Elemental3SettingsAppliedReason))
	})
})
