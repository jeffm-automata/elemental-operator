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
	"strings"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
)

// installerAnnotation is the annotation elemental-register sends with every registration (stored with the
// registration's label prefix, elemental.cattle.io/ by default).
const installerAnnotation = "installer"

// isElemental3Inventory tells whether a MachineInventory belongs to a machine installed with Elemental 3. Such a
// machine has no elemental-toolkit and is not managed through Elemental 2 plans, so an Elemental 2
// MachineInventorySelector must never adopt it, whatever its labels.
func isElemental3Inventory(mInventory *elementalv1.MachineInventory) bool {
	for k, v := range mInventory.Annotations {
		if (k == installerAnnotation || strings.HasSuffix(k, "/"+installerAnnotation)) && v == elementalv1.InstallerElemental3 {
			return true
		}
	}
	return false
}
