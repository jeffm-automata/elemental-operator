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

package install

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"github.com/jaypipes/ghw/pkg/block"
	"github.com/twpayne/go-vfs"
	"go.yaml.in/yaml/v3"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/elementalcli"
	"github.com/rancher/elemental-operator/pkg/log"
	"github.com/rancher/elemental-operator/pkg/register"
)

// Paths of an Elemental 3 system. /var is shared by all snapshots, so the registration survives OS upgrades
// (an Elemental 3 system has no /oem partition).
const (
	Elemental3RegistrationDir    = "/var/lib/elemental/registration"
	Elemental3RegistrationConfig = Elemental3RegistrationDir + "/config.yaml"
	Elemental3RegistrationState  = Elemental3RegistrationDir + "/state.yaml"

	// Paths of the Elemental 3 installer medium (see the Elemental 3 tool, pkg/installer/media.go).
	Elemental3LiveMount       = "/run/initramfs/live"
	Elemental3LiveInstallDesc = Elemental3LiveMount + "/Install/install.yaml"

	// Elemental3HookDir holds the installation hook while the installer runs; it is removed afterwards.
	Elemental3HookDir  = "/run/elemental/register"
	Elemental3HookFile = Elemental3HookDir + "/elemental3-install-hook.sh"
)

// ErrElemental3Unsupported is returned for operations that have no Elemental 3 implementation yet.
var ErrElemental3Unsupported = errors.New("not supported on Elemental 3 systems")

// HookFile is one file the Elemental 3 installation hook writes into the installed system.
type HookFile struct {
	Path    string
	Mode    string
	Content []byte
}

// NewElemental3Installer returns the Installer of Elemental 3 systems. It installs with the installer of the
// Elemental 3 medium (elemental3ctl) and places the registration and the system agent configuration into the new
// system with the installation's configuration hook, so that none of it is in the first-boot configuration, which
// an Elemental 3 system keeps on its EFI partition where every local user can read it.
func NewElemental3Installer(fs vfs.FS, disks []*block.Disk) Installer {
	return &elemental3Installer{
		fs:      fs,
		disks:   disks,
		runner:  elementalcli.NewElemental3Runner(),
		helpers: &installer{fs: fs, disks: disks},
	}
}

var _ Installer = (*elemental3Installer)(nil)

type elemental3Installer struct {
	fs      vfs.FS
	disks   []*block.Disk
	runner  elementalcli.Elemental3Runner
	helpers *installer
}

func (i *elemental3Installer) InstallElemental(config elementalv1.Config, state register.State, networkConfig elementalv1.NetworkConfig) error {
	for _, s := range Elemental3UnsupportedSettings(config, networkConfig) {
		log.Warningf("Not applied on Elemental 3: %s", s)
	}

	device := config.Elemental.Install.Device
	if device == "" {
		deviceName, err := i.helpers.findInstallationDevice(config.Elemental.Install.DeviceSelector)
		if err != nil {
			return fmt.Errorf("failed picking installation device: %w", err)
		}
		device = deviceName
	} else if len(config.Elemental.Install.DeviceSelector) > 0 {
		log.Warningf("Both device and device-selector set, using device-field '%s'", device)
	}

	files, err := i.hookFiles(config, state)
	if err != nil {
		return err
	}
	chained, err := i.mediumConfigScript()
	if err != nil {
		return err
	}
	hook, err := RenderElemental3Hook(files, chained)
	if err != nil {
		return err
	}

	if err := vfs.MkdirAll(i.fs, Elemental3HookDir, 0700); err != nil {
		return fmt.Errorf("creating directory '%s': %w", Elemental3HookDir, err)
	}
	if err := i.fs.WriteFile(Elemental3HookFile, hook, 0700); err != nil {
		return fmt.Errorf("writing installation hook: %w", err)
	}
	// The hook holds the system agent token: keep it only while the installer runs. The installer keeps its own
	// copy on the recovery partition (root only), which a reset runs again.
	defer func() {
		if err := i.fs.Remove(Elemental3HookFile); err != nil && !os.IsNotExist(err) {
			log.Warningf("removing installation hook: %s", err)
		}
	}()

	if err := i.runner.Install(elementalcli.Elemental3Install{
		Target:       device,
		ConfigScript: Elemental3HookFile,
		Debug:        config.Elemental.Install.Debug,
	}); err != nil {
		return fmt.Errorf("failed to install Elemental 3: %w", err)
	}

	log.Info("Elemental 3 install completed, please reboot")
	return nil
}

func (i *elemental3Installer) ResetElemental(_ elementalv1.Config, _ register.State, _ elementalv1.NetworkConfig) error {
	return fmt.Errorf("reset: %w", ErrElemental3Unsupported)
}

func (i *elemental3Installer) ResetElementalNetwork() error {
	return fmt.Errorf("network reset: %w", ErrElemental3Unsupported)
}

func (i *elemental3Installer) WriteLocalSystemAgentConfig(_ elementalv1.Elemental) error {
	return fmt.Errorf("no-toolkit (pre-installed OS) mode: %w", ErrElemental3Unsupported)
}

// hookFiles returns the files the installation hook writes: the registration (for later registration updates
// and a reset), the registration state (TPM emulation seed, first registration time) and the system agent
// configuration with its token.
func (i *elemental3Installer) hookFiles(config elementalv1.Config, state register.State) ([]HookFile, error) {
	registration, err := yaml.Marshal(elementalv1.Config{
		Elemental: elementalv1.Elemental{Registration: config.Elemental.Registration},
	})
	if err != nil {
		return nil, fmt.Errorf("marshalling registration config: %w", err)
	}
	stateBytes, err := yaml.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("marshalling registration state: %w", err)
	}
	connectionInfo, err := i.helpers.getConnectionInfoBytes(config.Elemental)
	if err != nil {
		return nil, fmt.Errorf("getting connection info: %w", err)
	}
	agentConfig, err := i.helpers.getAgentConfigBytes()
	if err != nil {
		return nil, fmt.Errorf("getting agent config: %w", err)
	}
	return []HookFile{
		{Path: Elemental3RegistrationConfig, Mode: "0600", Content: registration},
		{Path: Elemental3RegistrationState, Mode: "0600", Content: stateBytes},
		{Path: filepath.Join(agentStateDir, "elemental_connection.json"), Mode: "0600", Content: connectionInfo},
		{Path: filepath.Join(agentConfDir, "config.yaml"), Mode: "0600", Content: agentConfig},
		{Path: filepath.Join(agentConfDir, "envs"), Mode: "0600", Content: i.helpers.getAgentConfigEnvs(config.Elemental)},
	}, nil
}

// mediumConfigScript returns the installation hook the installer medium names in its description (an image
// built with Kubernetes has one: it writes the cluster configuration), so that the registration hook can run it
// first instead of replacing it. A medium without one returns nil.
func (i *elemental3Installer) mediumConfigScript() ([]byte, error) {
	data, err := i.fs.ReadFile(Elemental3LiveInstallDesc)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading installer description '%s': %w", Elemental3LiveInstallDesc, err)
	}
	desc := struct {
		ConfigScript string `yaml:"configScript"`
	}{}
	if err := yaml.Unmarshal(data, &desc); err != nil {
		return nil, fmt.Errorf("parsing installer description '%s': %w", Elemental3LiveInstallDesc, err)
	}
	if desc.ConfigScript == "" {
		return nil, nil
	}
	script, err := i.fs.ReadFile(desc.ConfigScript)
	if err != nil {
		return nil, fmt.Errorf("reading the medium's installation hook '%s': %w", desc.ConfigScript, err)
	}
	return script, nil
}

// Elemental3UnsupportedSettings lists the settings of a MachineRegistration that an Elemental 3 installation
// does not apply. They are Elemental 2 (elemental-toolkit) settings; the Elemental 3 equivalents are part of the
// installer medium (its configuration directory), not of the registration.
func Elemental3UnsupportedSettings(config elementalv1.Config, networkConfig elementalv1.NetworkConfig) []string {
	var out []string
	add := func(set bool, name, why string) {
		if set {
			out = append(out, fmt.Sprintf("%s (%s)", name, why))
		}
	}
	inst := config.Elemental.Install
	add(len(config.CloudConfig) > 0, "cloud-config", "use the medium's butane.yaml")
	add(len(inst.ConfigURLs) > 0, "install.config-urls", "cloud-init configuration of elemental-toolkit")
	add(inst.ConfigDir != "", "install.config-dir", "elemental-toolkit configuration")
	add(inst.ISO != "", "install.iso", "the OS comes from the installer medium")
	add(inst.SystemURI != "", "install.system-uri", "the OS comes from the installer medium")
	add(inst.Firmware != "", "install.firmware", "set by the installer medium")
	add(inst.NoFormat, "install.no-format", "elemental-toolkit option")
	add(inst.TTY != "", "install.tty", "set by the installer medium")
	add(inst.PowerOff, "install.poweroff", "the medium reboots after installing")
	add(inst.EjectCD, "install.eject-cd", "elemental-toolkit option")
	add(inst.DisableBootEntry, "install.disable-boot-entry", "set by the installer medium")
	add(inst.Snapshotter.Type != "", "install.snapshotter", "Elemental 3 uses btrfs snapshots")
	add(config.Elemental.Reset.Enabled, "reset.enabled", "reset of Elemental 3 machines is not built yet")
	add(len(networkConfig.Config) > 0 || len(networkConfig.IPAddresses) > 0, "network",
		"use the medium's network directory")
	sort.Strings(out)
	return out
}

const elemental3HookTemplate = `#!/bin/sh
# Written by elemental-register. The Elemental 3 installer runs it inside the new system once the system is
# written (the configuration hook of the installation; a reset from the recovery system runs it again). It places
# the registration of this machine with the Elemental operator and the system agent configuration straight into
# the installed system, root only, instead of into the first-boot configuration.
#
# The optional first argument is a root directory to write under (tests); the installer passes none.
set -eu

root="${1:-}"

writeFile() {
  target="${root}$1"
  dir="$(dirname "$target")"
  # Missing parents as usual (0755); the directory of the file itself root only (0700).
  (umask 022 && mkdir -p "$(dirname "$dir")")
  (umask 077 && mkdir -p "$dir")
  tmp="${target}.elemental-tmp"
  rm -f "$tmp"
  (umask 077 && base64 -d > "$tmp")
  chmod "$2" "$tmp"
  chown 0:0 "$tmp" 2>/dev/null || [ -n "$root" ]
  mv -f "$tmp" "$target"
}
{{- if .Chained }}

# The installer medium's own installation hook (it writes the cluster configuration), run first.
chained="$(mktemp "${root}/tmp/elemental-medium-hook.XXXXXX")"
base64 -d > "$chained" <<'ELEMENTAL_FILE_END'
{{ .Chained }}
ELEMENTAL_FILE_END
chmod 0700 "$chained"
rc=0
"$chained" "$@" || rc=$?
rm -f "$chained"
[ "$rc" -eq 0 ] || exit "$rc"
{{- end }}
{{ range .Files }}
writeFile '{{ .Path }}' {{ .Mode }} <<'ELEMENTAL_FILE_END'
{{ .Content }}
ELEMENTAL_FILE_END
{{ end -}}
`

var elemental3Hook = template.Must(template.New("hook").Parse(elemental3HookTemplate))

// RenderElemental3Hook renders the installation hook that writes the given files (base64, so that no content can
// end a here-document) after running the chained hook of the installer medium, if any.
func RenderElemental3Hook(files []HookFile, chained []byte) ([]byte, error) {
	type file struct{ Path, Mode, Content string }
	data := struct {
		Chained string
		Files   []file
	}{}
	if len(chained) > 0 {
		data.Chained = wrap76(base64.StdEncoding.EncodeToString(chained))
	}
	for _, f := range files {
		if !filepath.IsAbs(f.Path) || strings.ContainsAny(f.Path, "'\n") {
			return nil, fmt.Errorf("invalid hook file path %q", f.Path)
		}
		if len(f.Mode) != 4 || strings.Trim(f.Mode, "01234567") != "" {
			return nil, fmt.Errorf("invalid mode %q for %s", f.Mode, f.Path)
		}
		data.Files = append(data.Files, file{Path: f.Path, Mode: f.Mode, Content: wrap76(base64.StdEncoding.EncodeToString(f.Content))})
	}
	var buf bytes.Buffer
	if err := elemental3Hook.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("rendering installation hook: %w", err)
	}
	return buf.Bytes(), nil
}

func wrap76(s string) string {
	var b strings.Builder
	for len(s) > 76 {
		b.WriteString(s[:76])
		b.WriteByte('\n')
		s = s[76:]
	}
	b.WriteString(s)
	return b.String()
}
