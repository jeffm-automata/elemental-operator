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
	"fmt"
	"strings"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
)

// An Elemental 3 seed image is the Elemental 3 installer ISO given as base image with three files added, the same
// way (xorriso replay) and at about the same speed as an Elemental 2 seed image:
//   - /elemental/registration.yaml: the registration (URL, CA, TPM options, labels); no token of the cluster;
//   - /elemental/elemental-register: the registration client of this operator, from the builder image;
//   - /LiveOS/setup.sh: the live system's configuration script (it replaces the medium's default one, which starts
//     the unattended installation), so that the live system runs elemental-register --install --installer
//     elemental3 instead: register, then install with the medium's installer, then reboot.
const (
	configMapKeyElemental3Setup = "elemental3-setup"

	elemental3SetupMountPath    = "e3/setup.sh"
	elemental3RegisterInBuilder = "/usr/sbin/elemental-register"

	elemental3ISORegistration = "/elemental/registration.yaml"
	elemental3ISORegister     = "/elemental/elemental-register"
	elemental3ISOSetup        = "/LiveOS/setup.sh"

	elemental3InstallUnit = "elemental-register-install.service"
)

// elemental3LiveSetup is the live system's configuration script of an Elemental 3 seed image. The live system of
// an Elemental 3 installer medium runs /run/initramfs/live/LiveOS/setup.sh at boot (the Elemental 3 tool puts its
// default unattended installer there).
const elemental3LiveSetup = `#!/bin/sh
# Written by the Elemental operator (SeedImage with installer elemental3). The live system of the Elemental 3
# installer medium runs it at boot. It starts the registration of this machine with the Elemental operator, which
# then installs the machine with the medium's installer and reboots it.
set -eu

live=/run/initramfs/live

# System extensions on the medium are loaded at boot, as with the medium's default configuration.
rm -rf /run/extensions
ln -s "$live/extensions" /run/extensions

mkdir -p /run/elemental/bin
install -m 0755 "$live/elemental/elemental-register" /run/elemental/bin/elemental-register

# The medium's own unattended installation must not start: the registration installs.
systemctl mask elemental-autoinstall.service >/dev/null 2>&1 || true

# Show the progress on the first virtual terminal.
mkdir -p /etc/systemd/system/getty@tty1.service.d
cat > /etc/systemd/system/getty@tty1.service.d/override.conf << EOF
[Service]
ExecStart=
ExecStart=-/usr/bin/journalctl --follow --no-pager --unit ` + elemental3InstallUnit + `
EOF

cat > /etc/systemd/system/` + elemental3InstallUnit + ` << EOF
[Unit]
Description=Elemental registration and installation
Wants=network-online.target
After=network-online.target
ConditionPathExists=$live/elemental/registration.yaml
OnSuccess=reboot.target
StartLimitIntervalSec=1800
StartLimitBurst=30

[Service]
Type=oneshot
ExecStart=/run/elemental/bin/elemental-register --debug --install --installer elemental3 --config-path $live/elemental/registration.yaml
Restart=on-failure
RestartSec=30

[Install]
WantedBy=multi-user.target
EOF

systemctl enable ` + elemental3InstallUnit + `
`

func isElemental3(seedImg *elementalv1.SeedImage) bool {
	return seedImg.Spec.Installer == elementalv1.InstallerElemental3
}

// validateElemental3 returns why a SeedImage cannot be built for Elemental 3, or nil.
func validateElemental3(seedImg *elementalv1.SeedImage) error {
	if !isElemental3(seedImg) {
		return nil
	}
	if seedImg.Spec.Type == elementalv1.TypeRaw {
		return fmt.Errorf("installer %s supports seed images of type %s only", elementalv1.InstallerElemental3, elementalv1.TypeIso)
	}
	if len(seedImg.Spec.CloudConfig) > 0 {
		return fmt.Errorf("installer %s: cloud-config is not applied to an Elemental 3 installer medium; put the configuration into the medium (its butane.yaml) instead", elementalv1.InstallerElemental3)
	}
	return nil
}

// elemental3XorrisoCommand adds the registration, the registration client and the live configuration script to
// the Elemental 3 installer ISO.
func elemental3XorrisoCommand(baseIsoPath string) string {
	return strings.Join([]string{
		"xorriso", "-indev", baseIsoPath, "-outdev", "/iso/$(ELEMENTAL_OUTPUT_NAME)",
		"-map", "/overlay/reg/livecd-cloud-config.yaml", elemental3ISORegistration,
		"-map", elemental3RegisterInBuilder, elemental3ISORegister,
		"-map", "/overlay/" + elemental3SetupMountPath, elemental3ISOSetup,
		"-boot_image", "any", "replay",
	}, " ")
}
