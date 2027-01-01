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
	elemental3ResetUnit   = "elemental-register-reset.service"
	// elemental3OnceUnit makes the recovery boot of a reset plan happen once (see elemental3LiveSetup).
	elemental3OnceUnit = "elemental-recovery-once.service"

	// The system agent, carried next to elemental-register when the builder image has it: the installation hook
	// installs it on the machine, so that the machine applies the operator's plans.
	elemental3AgentInBuilder = "/usr/sbin/elemental-system-agent"
	elemental3ISOAgent       = "/elemental/elemental-system-agent"

	// What the recovery system of an Elemental 3 machine is told by (the Elemental 3 tool's kernel argument of the
	// recovery entry), and where the reset plan leaves the reset request: on the EFI partition (label EFI), which
	// the installed system mounts at /boot and the recovery system can mount.
	elemental3RecoveryMark = "elm.recovery"
	elemental3EfiLabel     = "EFI"
	elemental3EfiMount     = "/boot"
	elemental3ResetRequest = "elemental/reset-request"
)

// elemental3LiveSetup is the live system's configuration script of an Elemental 3 seed image. The live system of
// an Elemental 3 installer medium runs /run/initramfs/live/LiveOS/setup.sh at boot (the Elemental 3 tool puts its
// default unattended installer there).
//
// The installer keeps the medium on the installed machine's recovery partition, with this script and the files
// under /elemental (the medium is the installer's overlay of the recovery system). So the recovery system runs this
// script too: there it installs nothing, and resets the machine only when the Elemental operator asked for it (the
// reset plan of a deleted MachineInventory leaves a request on the EFI partition and boots the recovery system
// once), as an Elemental 2 machine resets from its recovery system.
const elemental3LiveSetup = `#!/bin/sh
# Written by the Elemental operator (SeedImage with installer elemental3). The live system of the Elemental 3
# installer medium runs it at boot. It starts the registration of this machine with the Elemental operator, which
# then installs the machine with the medium's installer and reboots it. In the recovery system of an installed
# machine it starts the reset the Elemental operator requested, if any, instead.
set -eu

live=/run/initramfs/live
# SELinux (the live system enforces it): a program the units start must be bin_t, so that it runs as
# unconfined_service_t, which may read the medium (iso9660_t); one that is var_run_t (under /run) or tmpfs_t (the
# live root's overlay, which the live relabel leaves as it is) runs as init_t and is denied (L85). So the client lives
# in /usr/local/bin of the live root, its unit labels it with restorecon first, and the reset helper (a script) is run
# by /bin/sh.
bin=/usr/local/bin
units=/etc/systemd/system
# Tests run the script under a root directory; the live system passes nothing.
r="${ELEMENTAL_TEST_ROOT:-}"

# System extensions on the medium are loaded at boot, as with the medium's default configuration.
rm -rf "$r/run/extensions"
ln -s "$live/extensions" "$r/run/extensions"

mkdir -p "$r$bin"
install -m 0755 "$r$live/elemental/elemental-register" "$r$bin/elemental-register"

# The medium's own unattended installation or reset must not start: the registration installs or resets.
systemctl mask elemental-autoinstall.service >/dev/null 2>&1 || true

if grep -qw ` + elemental3RecoveryMark + ` "$r/proc/cmdline"; then
  unit=` + elemental3ResetUnit + `
  mode="--reset"
  cat > "$r$bin/elemental-reset-request" << 'END_OF_HELPER'
#!/bin/sh
# check: succeeds when the Elemental operator requested a reset of this machine (a file on its EFI partition).
# clear: removes the request.
# once: removes next_entry=recovery from the boot loader environment on the EFI partition, which the reset plan set
# for one boot.
set -u
dev="$(blkid -L ` + elemental3EfiLabel + ` 2>/dev/null || true)"
[ -n "$dev" ] || exit 1
mnt="${ELEMENTAL_ESP_MOUNT:-/run/elemental/esp}"
mkdir -p "$mnt"
opts=ro
case "${1:-}" in clear|once) opts=rw ;; esac
mount -o "$opts" "$dev" "$mnt" || exit 1
rc=1
case "${1:-}" in
  check) [ -f "$mnt/` + elemental3ResetRequest + `" ] && rc=0 ;;
  clear) rm -f "$mnt/` + elemental3ResetRequest + `" && rc=0 ;;
  once)
    rc=0
    case "$(grub2-editenv "$mnt/grubenv" list 2>/dev/null)" in
      *next_entry=recovery*) grub2-editenv "$mnt/grubenv" unset next_entry || rc=1 ;;
    esac ;;
esac
umount "$mnt" || true
exit "$rc"
END_OF_HELPER
  chmod 0755 "$r$bin/elemental-reset-request"
  # No OnSuccess=reboot.target here: when ExecCondition= fails (no request: a recovery boot by hand) systemd skips the
  # unit and still triggers its OnSuccess= dependencies, so the recovery system would reboot at once (L87). The reboot
  # follows the reset itself instead; ExecStartPost= runs only when ExecStart= succeeded.
  extra="ExecCondition=/bin/sh $bin/elemental-reset-request check
ExecStartPost=/bin/sh $bin/elemental-reset-request clear
ExecStartPost=/usr/bin/systemctl --no-block reboot"
  onsuccess=""
  description="Elemental reset requested by the Elemental operator"
  # The reset plan boots the recovery system once (grub2-editenv set next_entry=recovery); the boot loader
  # configuration that published installer media write clears next_entry in another environment block than the one
  # it reads it from, so every later boot would be the recovery system again (L85, D7). Clear it here, at every
  # recovery boot, before the reset runs.
  cat > "$r$units/` + elemental3OnceUnit + `" << EOF
[Unit]
Description=Elemental: boot the recovery system once only
Before=$unit

[Service]
Type=oneshot
ExecStart=/bin/sh $bin/elemental-reset-request once

[Install]
WantedBy=multi-user.target
EOF
  systemctl enable ` + elemental3OnceUnit + `
  after=" ` + elemental3OnceUnit + `"
else
  unit=` + elemental3InstallUnit + `
  mode="--install"
  extra=""
  after=""
  onsuccess="OnSuccess=reboot.target"
  description="Elemental registration and installation"
fi

# Show the progress on the first virtual terminal.
mkdir -p "$r$units/getty@tty1.service.d"
cat > "$r$units/getty@tty1.service.d/override.conf" << EOF
[Service]
ExecStart=
ExecStart=-/usr/bin/journalctl --follow --no-pager --unit $unit
EOF

cat > "$r$units/$unit" << EOF
[Unit]
Description=$description
Wants=network-online.target
After=network-online.target$after
ConditionPathExists=$live/elemental/registration.yaml
$onsuccess
StartLimitIntervalSec=1800
StartLimitBurst=30

[Service]
Type=oneshot
ExecStartPre=-/usr/sbin/restorecon $bin/elemental-register
ExecStart=$bin/elemental-register --debug $mode --installer elemental3 --config-path $live/elemental/registration.yaml
$extra
Restart=on-failure
RestartSec=30

[Install]
WantedBy=multi-user.target
EOF

systemctl enable $unit
`

// isElemental3 tells whether the SeedImage asks for an Elemental 3 seed image explicitly.
func isElemental3(seedImg *elementalv1.SeedImage) bool {
	return seedImg.Spec.Installer == elementalv1.InstallerElemental3
}

// mayBeElemental3 tells whether the seed image can turn out to be an Elemental 3 one: asked for explicitly, or an
// ISO whose installer is detected from the base image (installer not set).
func mayBeElemental3(seedImg *elementalv1.SeedImage) bool {
	switch seedImg.Spec.Installer {
	case elementalv1.InstallerElemental3:
		return true
	case "":
		return seedImg.Spec.Type != elementalv1.TypeRaw
	default:
		return false
	}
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

// elemental3Detect succeeds when the ISO is an Elemental 3 installer medium: it has the installer's description
// /Install/install.yaml, which Elemental 2 ISOs do not have. Only xorriso and the shell: the seedimage-builder image
// has no grep (L85: with grep the detection always failed in the build pod and built Elemental 2 seed images).
func elemental3Detect(baseIsoPath string) string {
	return fmt.Sprintf("case \"$(xorriso -indev %s -find /Install -name install.yaml 2>/dev/null)\" in *\"'/Install/install.yaml'\"*) true ;; *) false ;; esac", baseIsoPath)
}

// elemental2XorrisoCommand adds the registration and the cloud-config to an Elemental 2 base ISO (unchanged).
func elemental2XorrisoCommand(baseIsoPath string) string {
	return fmt.Sprintf("xorriso -indev %s -outdev /iso/$(ELEMENTAL_OUTPUT_NAME) -map /overlay/reg/livecd-cloud-config.yaml /livecd-cloud-config.yaml -map /overlay/iso-config/cloud-config.yaml /iso-config/cloud-config.yaml -boot_image any replay", baseIsoPath)
}

// isoBuildCommand returns the build step of an ISO seed image: Elemental 2 or Elemental 3 as the SeedImage says, or,
// when it says nothing, as detected from the base ISO. So an Elemental 3 installer ISO offered as a base image (for
// example by an OS channel) builds an Elemental 3 seed image with the unchanged Elemental 2 UI and API.
func isoBuildCommand(seedImg *elementalv1.SeedImage, baseIsoPath string) string {
	switch seedImg.Spec.Installer {
	case elementalv1.InstallerElemental3:
		return elemental3XorrisoCommand(baseIsoPath)
	case elementalv1.InstallerElemental2:
		return elemental2XorrisoCommand(baseIsoPath)
	}
	e3 := elemental3XorrisoCommand(baseIsoPath)
	if len(seedImg.Spec.CloudConfig) > 0 {
		e3 = "echo 'Elemental 3 installer ISO: the cloud-config of the SeedImage is not applied' && " + e3
	}
	return fmt.Sprintf("if %s; then echo 'Elemental 3 installer ISO detected' && %s; else %s; fi",
		elemental3Detect(baseIsoPath), e3, elemental2XorrisoCommand(baseIsoPath))
}

// elemental3XorrisoCommand adds the registration, the registration client, the system agent (when the builder
// image has one) and the live configuration script to the Elemental 3 installer ISO.
func elemental3XorrisoCommand(baseIsoPath string) string {
	return strings.Join([]string{
		"xorriso", "-indev", baseIsoPath, "-outdev", "/iso/$(ELEMENTAL_OUTPUT_NAME)",
		"-map", "/overlay/reg/livecd-cloud-config.yaml", elemental3ISORegistration,
		"-map", elemental3RegisterInBuilder, elemental3ISORegister,
		fmt.Sprintf("$(test -x %s && echo -map %s %s)", elemental3AgentInBuilder, elemental3AgentInBuilder, elemental3ISOAgent),
		"-map", "/overlay/" + elemental3SetupMountPath, elemental3ISOSetup,
		"-boot_image", "any", "replay",
	}, " ")
}
