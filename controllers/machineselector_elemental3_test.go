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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/test"
)

var _ = Describe("Elemental 2 selectors and Elemental 3 machines", Label("elemental3"), func() {
	var r *MachineInventorySelectorReconciler
	var miSelector *elementalv1.MachineInventorySelector
	var e3, e2 *elementalv1.MachineInventory

	BeforeEach(func() {
		r = &MachineInventorySelectorReconciler{Client: cl}
		miSelector = &elementalv1.MachineInventorySelector{
			ObjectMeta: metav1.ObjectMeta{Name: "e3-selector", Namespace: "default", UID: "e3-test"},
			Spec: elementalv1.MachineInventorySelectorSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{"site": "e3-lab"}},
			},
		}
		e3 = &elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{
			Name: "e3-machine", Namespace: "default",
			Labels:      map[string]string{"site": "e3-lab"},
			Annotations: map[string]string{"elemental.cattle.io/installer": "elemental3"},
		}}
		e2 = &elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{
			Name: "e2-machine", Namespace: "default",
			Labels:      map[string]string{"site": "e3-lab"},
			Annotations: map[string]string{"elemental.cattle.io/installer": "elemental2"},
		}}
	})

	AfterEach(func() {
		Expect(test.CleanupAndWait(ctx, cl, miSelector, e3, e2)).To(Succeed())
	})

	It("never adopts an Elemental 3 machine, even when its labels match", func() {
		Expect(cl.Create(ctx, e3)).To(Succeed())
		Expect(r.findAndAdoptInventory(ctx, miSelector, nil)).To(Succeed())
		Expect(miSelector.Status.MachineInventoryRef).To(BeNil())
		Expect(cl.Get(ctx, types.NamespacedName{Name: e3.Name, Namespace: e3.Namespace}, e3)).To(Succeed())
		Expect(e3.OwnerReferences).To(BeEmpty())
	})

	It("adopts a matching Elemental 2 machine next to it", func() {
		Expect(cl.Create(ctx, e3)).To(Succeed())
		Expect(cl.Create(ctx, e2)).To(Succeed())
		Expect(r.findAndAdoptInventory(ctx, miSelector, nil)).To(Succeed())
		Expect(miSelector.Status.MachineInventoryRef).ToNot(BeNil())
		Expect(miSelector.Status.MachineInventoryRef.Name).To(Equal(e2.Name))
	})

	It("tells Elemental 3 machines by the annotation, with any label prefix", func() {
		for k, want := range map[string]bool{
			"elemental.cattle.io/installer": true,
			"example.org/installer":         true,
			"installer":                     true,
			"elemental.cattle.io/other":     false,
		} {
			m := &elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{k: "elemental3"}}}
			Expect(isElemental3Inventory(m)).To(Equal(want), k)
		}
		Expect(isElemental3Inventory(&elementalv1.MachineInventory{})).To(BeFalse())
		Expect(isElemental3Inventory(&elementalv1.MachineInventory{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{"elemental.cattle.io/installer": "elemental2"}}})).To(BeFalse())
	})
})
