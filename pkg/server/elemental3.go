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

package server

import (
	"strings"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/install"
	"github.com/rancher/elemental-operator/pkg/network"
)

// installerAnnotation is the annotation elemental-register sends with every registration; its value names the OS
// installer of the machine (elemental2 or elemental3).
const installerAnnotation = "installer"

// annotateElemental3IgnoredSettings lists, on the MachineInventory of an Elemental 3 machine, the settings of its
// MachineRegistration the machine does not apply (Elemental 2 settings with no Elemental 3 meaning), so that the
// MachineInventory controller can report them in the ConfigurationApplied condition. The client logs the same
// list. The annotation is refreshed at every registration and removed when nothing is ignored, or when the machine
// is not (any longer) an Elemental 3 one.
func annotateElemental3IgnoredSettings(inventory *elementalv1.MachineInventory, registration *elementalv1.MachineRegistration) {
	prefix := registration.Spec.GetLabelPrefix()
	key := prefix + elementalv1.MachineInventoryIgnoredSettingsAnnotation
	if inventory.Annotations[prefix+installerAnnotation] != elementalv1.InstallerElemental3 {
		delete(inventory.Annotations, key)
		return
	}
	names := []string{}
	for _, s := range install.Elemental3UnsupportedSettings(registration.Spec.Config, registrationNetwork(registration)) {
		names = append(names, strings.SplitN(s, " ", 2)[0])
	}
	if len(names) == 0 {
		delete(inventory.Annotations, key)
		return
	}
	if inventory.Annotations == nil {
		inventory.Annotations = map[string]string{}
	}
	inventory.Annotations[key] = strings.Join(names, ", ")
}

// registrationNetwork returns what Elemental3UnsupportedSettings needs to know of the registration's network
// configuration: whether it has any.
func registrationNetwork(registration *elementalv1.MachineRegistration) elementalv1.NetworkConfig {
	netConf := elementalv1.NetworkConfig{}
	n := registration.Spec.Config.Network
	if (n.Configurator != "" && n.Configurator != network.ConfiguratorNone) || len(n.IPAddresses) > 0 {
		netConf.IPAddresses = map[string]string{"": ""}
	}
	return netConf
}
