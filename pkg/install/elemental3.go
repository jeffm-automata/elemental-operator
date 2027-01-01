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
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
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
	// Elemental3LiveSetup is the live system's configuration script of the medium (a seed medium's is the one the
	// SeedImage build puts there, see controllers/seedimage_elemental3.go).
	Elemental3LiveSetup = Elemental3LiveMount + "/LiveOS/setup.sh"

	// Elemental3HookDir holds the installation hook while the installer runs; it is removed afterwards.
	Elemental3HookDir  = "/run/elemental/register"
	Elemental3HookFile = Elemental3HookDir + "/elemental3-install-hook.sh"
	// Elemental3HookDescription is the copy of the medium's installation description the installation uses, which
	// names the live configuration script for the recovery system (see recoveryDescription).
	Elemental3HookDescription = Elemental3HookDir + "/install.yaml"

	// Elemental3LiveSystemAgent is the system agent the seed medium carries next to elemental-register (the
	// SeedImage build adds both). The hook installs it, so that the installed system applies the plans of the
	// operator (MachineInventory plan secret) as an Elemental 2 system does.
	Elemental3LiveSystemAgent = Elemental3LiveMount + "/elemental/elemental-system-agent"

	// Installed system: binaries in /usr/local/bin (a volume shared by all snapshots, labelled for execution
	// after the relabel the installer requests for a configuration hook), units in /etc/systemd/system.
	Elemental3BinDir         = "/usr/local/bin"
	Elemental3RegisterBin    = Elemental3BinDir + "/elemental-register"
	Elemental3SystemAgentBin = Elemental3BinDir + "/elemental-system-agent"
	elemental3UnitDir        = "/etc/systemd/system"

	Elemental3SystemAgentUnit = "elemental-system-agent.service"
	Elemental3RegisterUnit    = "elemental-register.service"
	Elemental3RegisterTimer   = "elemental-register.timer"
	Elemental3HostnameUnit    = "elemental-hostname.service"

	// elemental3HookMark is the first comment line of every hook elemental-register writes. A reset from the
	// recovery system finds such a hook as the medium's own (the installer kept it on the recovery partition) and
	// chains the hook it wraps instead of the whole old hook.
	elemental3HookMark = "# Written by elemental-register."
)

// ErrElemental3Unsupported is returned for operations that have no Elemental 3 implementation yet.
var ErrElemental3Unsupported = errors.New("not supported on Elemental 3 systems")

// HookFile is one file the Elemental 3 installation hook writes into the installed system: Content inline, or the
// local file Source carried as a payload behind the script (binaries), or, with LinkTo, a symbolic link.
type HookFile struct {
	Path    string
	Mode    string
	Content []byte
	Source  string
	LinkTo  string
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
	// self is the elemental-register binary the hook installs; empty: the running executable.
	self string
	// command runs a system command (wipefs, sfdisk, ...); nil: the real one.
	command func(name string, args ...string) ([]byte, error)
}

func (i *elemental3Installer) run(name string, args ...string) ([]byte, error) {
	if i.command != nil {
		return i.command(name, args...)
	}
	log.Debugf("running: %s %s", name, strings.Join(args, " "))
	return exec.Command(name, args...).CombinedOutput()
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

	if err := i.withHook(config, state, func(hook string) error {
		description, err := i.recoveryDescription()
		if err != nil {
			return err
		}
		if description != "" {
			defer func() {
				if err := i.fs.Remove(description); err != nil && !os.IsNotExist(err) {
					log.Warningf("removing installation description: %s", err)
				}
			}()
		}
		return i.runner.Install(elementalcli.Elemental3Install{
			Target:       device,
			ConfigScript: hook,
			Description:  description,
			Debug:        config.Elemental.Install.Debug,
		})
	}); err != nil {
		return fmt.Errorf("failed to install Elemental 3: %w", err)
	}

	log.Info("Elemental 3 install completed, please reboot")
	return nil
}

// ResetElemental reinstalls the machine from the recovery system it was booted into (elemental3ctl reset), with a
// new installation hook: elemental-register has registered again with an empty state just before, as an Elemental 2
// reset does, so the hook carries the new MachineInventory's agent token. The recovery system is the installer
// medium the machine was installed from, kept on its recovery partition with the seed medium's files, so the
// registration and the client are the ones of the original seed medium.
func (i *elemental3Installer) ResetElemental(config elementalv1.Config, state register.State, networkConfig elementalv1.NetworkConfig) error {
	for _, s := range Elemental3UnsupportedSettings(config, networkConfig) {
		log.Warningf("Not applied on Elemental 3: %s", s)
	}
	if err := i.withHook(config, state, func(hook string) error {
		description, err := i.resetDescription()
		if err != nil {
			return err
		}
		if description != "" {
			defer func() {
				if err := i.fs.Remove(description); err != nil && !os.IsNotExist(err) {
					log.Warningf("removing reset description: %s", err)
				}
			}()
		}
		used := description
		if used == "" {
			used = Elemental3LiveInstallDesc
		}
		if err := i.removeResetPartitions(used); err != nil {
			return err
		}
		return i.runner.Reset(elementalcli.Elemental3Install{
			ConfigScript: hook,
			Description:  description,
			Debug:        config.Elemental.Install.Debug || config.Elemental.Reset.Debug,
		})
	}); err != nil {
		return fmt.Errorf("failed to reset Elemental 3: %w", err)
	}
	log.Info("Elemental 3 reset completed, please reboot")
	return nil
}

// withHook writes the installation hook, runs the given installer call with its path and removes it again.
func (i *elemental3Installer) withHook(config elementalv1.Config, state register.State, run func(hook string) error) error {
	files, err := i.hookFiles(config, state)
	if err != nil {
		return err
	}
	chained, err := i.mediumConfigScript()
	if err != nil {
		return err
	}
	hook, err := RenderElemental3Hook(i.fs, files, chained)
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
	// copy on the recovery partition (root only), which a reset chains (see mediumConfigScript).
	defer func() {
		if err := i.fs.Remove(Elemental3HookFile); err != nil && !os.IsNotExist(err) {
			log.Warningf("removing installation hook: %s", err)
		}
	}()
	return run(Elemental3HookFile)
}

// recoveryDescription writes a copy of the medium's installation description that names the medium's live
// configuration script as the one of the installer (installer.configScript), and returns its path; "" when the
// medium has no description or no live script (the installer then uses its own description, as before).
//
// The installer keeps the medium on the recovery partition, but copies the medium's LiveOS directory there only
// as far as the description names its files: the squashfs image always, LiveOS/setup.sh only from
// installer.configScript, which the published installer media do not set (their setup.sh is the unattended
// installer). Without the script the recovery system of a seed-medium machine runs neither the registration's
// reset unit nor the live system's SELinux relabel, which the medium's boot runs only when the script exists; then
// D-Bus fails and the recovery system has no network (L85, D6). The script itself starts nothing in a recovery
// system unless the operator asked for a reset (see elemental3LiveSetup in the operator's SeedImage code).
func (i *elemental3Installer) recoveryDescription() (string, error) {
	if _, err := i.fs.Stat(Elemental3LiveSetup); err != nil {
		if os.IsNotExist(err) {
			log.Warningf("No live configuration script on the medium (%s): the recovery system cannot reset this machine", Elemental3LiveSetup)
			return "", nil
		}
		return "", fmt.Errorf("checking the live configuration script '%s': %w", Elemental3LiveSetup, err)
	}
	data, err := i.fs.ReadFile(Elemental3LiveInstallDesc)
	if os.IsNotExist(err) {
		log.Warningf("No installation description on the medium (%s): the recovery system cannot reset this machine", Elemental3LiveInstallDesc)
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading installer description '%s': %w", Elemental3LiveInstallDesc, err)
	}
	out, err := setInstallerConfigScript(data, Elemental3LiveSetup)
	if err != nil {
		return "", fmt.Errorf("installer description '%s': %w", Elemental3LiveInstallDesc, err)
	}
	if err := vfs.MkdirAll(i.fs, Elemental3HookDir, 0700); err != nil {
		return "", fmt.Errorf("creating directory '%s': %w", Elemental3HookDir, err)
	}
	if err := i.fs.WriteFile(Elemental3HookDescription, out, 0600); err != nil {
		return "", fmt.Errorf("writing installation description: %w", err)
	}
	return Elemental3HookDescription, nil
}

// resetDescription writes a copy of the recovery partition's installation description in which the recovery
// partition has the size it really has on the disk, and returns its path; "" when the sizes agree or the
// description or the partition cannot be found (the installer then uses the description as it is, as before).
//
// The installer creates the recovery partition with the size the description names, then sizes the partition's
// content and writes the larger size into the description it keeps there, without growing the partition. A seed
// medium adds the registration client and the system agent (about 100 MB) to what the recovery partition holds, so
// the kept description names more than the partition has (1408 MiB for 1152 MiB, L87) and the reset's
// systemd-repart cannot match the disk: "Can't fit requested partitions into available free space". A reset does
// not change the recovery partition, so its real size is the right one for the reset.
func (i *elemental3Installer) resetDescription() (string, error) {
	data, err := i.fs.ReadFile(Elemental3LiveInstallDesc)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading installer description '%s': %w", Elemental3LiveInstallDesc, err)
	}
	out, changed, err := setRecoverySize(data, i.partitionSizeMiB)
	if err != nil {
		log.Warningf("Installer description '%s': %s: resetting with it as it is", Elemental3LiveInstallDesc, err)
		return "", nil
	}
	if !changed {
		return "", nil
	}
	if err := vfs.MkdirAll(i.fs, Elemental3HookDir, 0700); err != nil {
		return "", fmt.Errorf("creating directory '%s': %w", Elemental3HookDir, err)
	}
	if err := i.fs.WriteFile(Elemental3HookDescription, out, 0600); err != nil {
		return "", fmt.Errorf("writing reset description: %w", err)
	}
	return Elemental3HookDescription, nil
}

// removeResetPartitions removes from the disk the partitions the reset creates again: every partition of the
// description except the EFI and the recovery partition (the system partition of the installed OS). The installer's
// reset only creates partitions that are missing and formats only those (systemd-repart), then creates the system
// partition's btrfs subvolumes, which fails on the old file system ("creating subvolume .../@", L87): its reset is
// written for a disk image's first boot, which has no system partition yet. A partition not found on the disk is
// left as it is.
func (i *elemental3Installer) removeResetPartitions(descriptionPath string) error {
	data, err := i.fs.ReadFile(descriptionPath)
	if err != nil {
		return fmt.Errorf("reading reset description '%s': %w", descriptionPath, err)
	}
	var d struct {
		Disks []struct {
			Partitions []struct {
				Role  string `yaml:"role"`
				Label string `yaml:"label"`
				UUID  string `yaml:"uuid"`
			} `yaml:"partitions"`
		} `yaml:"disks"`
	}
	if err := yaml.Unmarshal(data, &d); err != nil {
		return fmt.Errorf("parsing reset description '%s': %w", descriptionPath, err)
	}
	for _, disk := range d.Disks {
		for _, part := range disk.Partitions {
			if part.Role == "efi" || part.Role == "recovery" {
				continue
			}
			dev, p := i.findPartition(part.UUID, part.Label)
			if p == nil {
				continue
			}
			num := strings.TrimLeft(p.Name[len(strings.TrimRight(p.Name, "0123456789")):], "0")
			if num == "" {
				return fmt.Errorf("partition %s: no partition number", p.Name)
			}
			log.Infof("Removing partition /dev/%s (%s, role %s): the reset creates it again", p.Name, part.Label, part.Role)
			if out, err := i.run("wipefs", "--all", "/dev/"+p.Name); err != nil {
				return fmt.Errorf("wiping /dev/%s: %w: %s", p.Name, err, out)
			}
			if out, err := i.run("sfdisk", "--delete", "/dev/"+dev, num); err != nil {
				return fmt.Errorf("removing partition %s of /dev/%s: %w: %s", num, dev, err, out)
			}
			_, _ = i.run("partx", "-u", "/dev/"+dev)
			_, _ = i.run("udevadm", "settle")
		}
	}
	return nil
}

// findPartition returns the disk name and the partition with the given partition UUID or, when none has it, with
// the given label (partition or file system label); nil when there is none.
func (i *elemental3Installer) findPartition(uuid, label string) (string, *block.Partition) {
	var byLabel *block.Partition
	var byLabelDisk string
	for _, d := range i.disks {
		for _, p := range d.Partitions {
			if uuid != "" && strings.EqualFold(p.UUID, uuid) {
				return d.Name, p
			}
			if byLabel == nil && label != "" && (p.Label == label || p.FilesystemLabel == label) {
				byLabel, byLabelDisk = p, d.Name
			}
		}
	}
	return byLabelDisk, byLabel
}

// partitionSizeMiB returns the size in MiB of the partition with the given partition UUID or, when none has it,
// with the given label (partition or file system label); false when there is none.
func (i *elemental3Installer) partitionSizeMiB(uuid, label string) (uint64, bool) {
	if _, p := i.findPartition(uuid, label); p != nil {
		return p.SizeBytes / (1024 * 1024), true
	}
	return 0, false
}

// setRecoverySize returns the description with the size of its recovery partition set to what sizeOf reports for
// it (by uuid, then label), everything else as it was; changed is false when nothing had to change.
func setRecoverySize(description []byte, sizeOf func(uuid, label string) (uint64, bool)) ([]byte, bool, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(description, &doc); err != nil {
		return nil, false, fmt.Errorf("parsing: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, false, errors.New("not a mapping")
	}
	changed := false
	disks := lookup(doc.Content[0], "disks")
	if disks == nil || disks.Kind != yaml.SequenceNode {
		return nil, false, nil
	}
	for _, disk := range disks.Content {
		parts := lookup(disk, "partitions")
		if parts == nil || parts.Kind != yaml.SequenceNode {
			continue
		}
		for _, part := range parts.Content {
			if role := lookup(part, "role"); role == nil || role.Value != "recovery" {
				continue
			}
			var uuid, label string
			if n := lookup(part, "uuid"); n != nil {
				uuid = n.Value
			}
			if n := lookup(part, "label"); n != nil {
				label = n.Value
			}
			size, ok := sizeOf(uuid, label)
			if !ok || size == 0 {
				continue
			}
			want := strconv.FormatUint(size, 10)
			node := mappingValue(part, "size")
			if node.Value == want {
				continue
			}
			log.Warningf("Recovery partition: the installation description says %s MiB, the partition has %s MiB: resetting with %s MiB", node.Value, want, want)
			*node = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: want}
			changed = true
		}
	}
	if !changed {
		return nil, false, nil
	}
	out, err := yaml.Marshal(&doc)
	return out, true, err
}

// lookup returns the value node of key in the mapping m, nil when m is no mapping or has no such key.
func lookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for n := 0; n+1 < len(m.Content); n += 2 {
		if m.Content[n].Value == key {
			return m.Content[n+1]
		}
	}
	return nil
}

// setInstallerConfigScript returns the installation description with installer.configScript set to script and
// everything else as it was (also keys this client does not know).
func setInstallerConfigScript(description []byte, script string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(description, &doc); err != nil {
		return nil, fmt.Errorf("parsing: %w", err)
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("not a mapping")
	}
	installer := mappingValue(doc.Content[0], "installer")
	if installer.Kind == yaml.ScalarNode && installer.Tag == "!!null" {
		*installer = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	if installer.Kind != yaml.MappingNode {
		return nil, errors.New("installer is not a mapping")
	}
	*mappingValue(installer, "configScript") = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: script}
	return yaml.Marshal(&doc)
}

// mappingValue returns the value node of key in the mapping m, added as null when missing.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for n := 0; n+1 < len(m.Content); n += 2 {
		if m.Content[n].Value == key {
			return m.Content[n+1]
		}
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	return value
}

// ResetElementalNetwork is not supported: the network configuration of an Elemental 3 system comes from its
// installer medium, not from the registration.
func (i *elemental3Installer) ResetElementalNetwork() error {
	return fmt.Errorf("network reset: %w", ErrElemental3Unsupported)
}

func (i *elemental3Installer) WriteLocalSystemAgentConfig(_ elementalv1.Elemental) error {
	return fmt.Errorf("no-toolkit (pre-installed OS) mode: %w", ErrElemental3Unsupported)
}

// hookFiles returns the files the installation hook writes: the registration (for later registration updates
// and a reset), the registration state (TPM emulation seed, first registration time), the system agent
// configuration with its token, and the pieces that make the installed system manageable by the operator: the
// registration client and the system agent (from the seed medium) with their units, and the hostname rule.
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
	files := []HookFile{
		{Path: Elemental3RegistrationConfig, Mode: "0600", Content: registration},
		{Path: Elemental3RegistrationState, Mode: "0600", Content: stateBytes},
		{Path: filepath.Join(agentStateDir, "elemental_connection.json"), Mode: "0600", Content: connectionInfo},
		{Path: filepath.Join(agentConfDir, "config.yaml"), Mode: "0600", Content: agentConfig},
		{Path: filepath.Join(agentConfDir, "envs"), Mode: "0600", Content: i.helpers.getAgentConfigEnvs(config.Elemental)},
	}
	system, err := i.systemFiles(config)
	if err != nil {
		return nil, err
	}
	return append(files, system...), nil
}

// systemFiles returns the binaries and units of the installed system. Elemental 3 OS images carry neither the
// registration client nor the system agent, so the seed medium brings them: elemental-register is the running
// binary itself, the system agent the one next to it on the medium. Without a system agent on the medium the
// machine registers and installs, but cannot apply plans (cluster bootstrap, reset): that is logged.
func (i *elemental3Installer) systemFiles(config elementalv1.Config) ([]HookFile, error) {
	self, err := i.executable()
	if err != nil {
		return nil, fmt.Errorf("finding the elemental-register binary: %w", err)
	}
	files := []HookFile{
		{Path: Elemental3RegisterBin, Mode: "0755", Source: self},
		{Path: filepath.Join(elemental3UnitDir, Elemental3RegisterUnit), Mode: "0644", Content: []byte(elemental3RegisterUnit)},
		{Path: filepath.Join(elemental3UnitDir, Elemental3RegisterTimer), Mode: "0644", Content: []byte(elemental3RegisterTimer)},
		enableUnit("timers.target", Elemental3RegisterTimer),
	}
	if _, err := i.fs.Stat(Elemental3LiveSystemAgent); err == nil {
		files = append(files,
			HookFile{Path: Elemental3SystemAgentBin, Mode: "0755", Source: Elemental3LiveSystemAgent},
			HookFile{Path: filepath.Join(elemental3UnitDir, Elemental3SystemAgentUnit), Mode: "0644", Content: []byte(elemental3SystemAgentUnit)},
			enableUnit("multi-user.target", Elemental3SystemAgentUnit),
		)
	} else {
		log.Warningf("No system agent on the medium (%s): the installed system will not apply the operator's plans", Elemental3LiveSystemAgent)
	}
	if name := config.Elemental.SystemAgent.SecretName; name != "" {
		if !isValidHostname(name) {
			log.Warningf("MachineInventory name %q is not a valid hostname: the hostname is not set", name)
		} else {
			files = append(files,
				HookFile{Path: filepath.Join(elemental3UnitDir, Elemental3HostnameUnit), Mode: "0644", Content: []byte(elemental3HostnameUnit(name))},
				enableUnit("multi-user.target", Elemental3HostnameUnit),
			)
		}
	}
	return files, nil
}

func (i *elemental3Installer) executable() (string, error) {
	if i.self != "" {
		return i.self, nil
	}
	return os.Executable()
}

// enableUnit is what systemctl enable does for a unit with WantedBy=<target>.
func enableUnit(target, unit string) HookFile {
	return HookFile{
		Path:   filepath.Join(elemental3UnitDir, target+".wants", unit),
		LinkTo: filepath.Join(elemental3UnitDir, unit),
	}
}

// isValidHostname tells whether a MachineInventory name can be the machine's hostname: at most 64 characters of
// letters, digits, '-' and '.', starting and ending with a letter or digit. The registration server already
// sanitizes names built from the registration's template this way.
func isValidHostname(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !isHostnameChar(c) {
				return false
			}
		}
	}
	return true
}

func isHostnameChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// The system agent unit: the Elemental 2 system agent (rancher-system-agent) with the configuration the hook
// writes; it applies the plans of the MachineInventory's plan secret.
const elemental3SystemAgentUnit = `[Unit]
Description=Elemental system agent (plans of the Elemental operator)
Documentation=https://github.com/rancher/system-agent
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
Environment=CATTLE_AGENT_CONFIG=/etc/rancher/elemental/agent/config.yaml
EnvironmentFile=-/etc/rancher/elemental/agent/envs
ExecStart=` + Elemental3SystemAgentBin + ` sentinel
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
`

// The update registration: OS and system data of the installed system reach the MachineInventory (annotations,
// templated labels), as the Elemental 2 elemental-register timer does. It reads the registration under /var.
const elemental3RegisterUnit = `[Unit]
Description=Elemental registration update
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
ExecStart=` + Elemental3RegisterBin + ` --debug --installer elemental3
`

const elemental3RegisterTimer = `[Unit]
Description=Elemental registration update

[Timer]
OnBootSec=1min
OnUnitActiveSec=30min
RandomizedDelaySec=2min

[Install]
WantedBy=timers.target
`

// elemental3HostnameUnit sets the MachineInventory's name as the hostname at the first boot, the Elemental 2 rule
// (there the cluster's bootstrap plan sets it). A hostname the medium's own first-boot configuration sets wins:
// the unit runs only while /etc/hostname is missing or empty (the Elemental 3 OS image ships an empty one, L85).
// Not written by the hook, as a hostname file in the new system would make a first-boot configuration that writes
// it fail.
func elemental3HostnameUnit(name string) string {
	return `[Unit]
Description=Elemental: set the hostname to the MachineInventory name
ConditionFileNotEmpty=!/etc/hostname

[Service]
Type=oneshot
ExecStart=/usr/bin/hostnamectl set-hostname ` + name + `

[Install]
WantedBy=multi-user.target
`
}

// mediumConfigScript returns the installation hook the installer medium names in its description (an image
// built with Kubernetes has one: it writes the cluster configuration), so that the registration hook can run it
// first instead of replacing it. A medium without one returns nil. In a recovery system the description names the
// hook of the installation (elemental-register's), which the installer kept: then the hook it wraps is returned,
// so that a reset runs the medium's hook once and the old registration files are not written at all.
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
	if wrapped, ours, err := UnwrapElemental3Hook(script); ours {
		if err != nil {
			return nil, fmt.Errorf("reading the hook of the installation '%s': %w", desc.ConfigScript, err)
		}
		return wrapped, nil
	}
	return script, nil
}

// UnwrapElemental3Hook tells whether script is a hook elemental-register wrote and, if so, returns the medium's hook
// it chains (nil when it chains none).
func UnwrapElemental3Hook(script []byte) ([]byte, bool, error) {
	text := string(script)
	if !strings.HasPrefix(text, "#!/bin/sh\n"+elemental3HookMark) {
		return nil, false, nil
	}
	if end := strings.Index(text, "\n"+elemental3PayloadMark+"\n"); end >= 0 {
		text = text[:end]
	}
	const start = "base64 -d > \"$chained\" <<'ELEMENTAL_FILE_END'\n"
	from := strings.Index(text, start)
	if from < 0 {
		return nil, true, nil
	}
	rest := text[from+len(start):]
	to := strings.Index(rest, "\nELEMENTAL_FILE_END\n")
	if to < 0 {
		return nil, true, errors.New("unterminated chained hook")
	}
	wrapped, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(rest[:to], "\n", ""))
	if err != nil {
		return nil, true, fmt.Errorf("decoding chained hook: %w", err)
	}
	return wrapped, true, nil
}

// Elemental3UnsupportedSettings lists the settings of a MachineRegistration that an Elemental 3 installation
// does not apply. They are Elemental 2 (elemental-toolkit) settings; the Elemental 3 equivalents are part of the
// installer medium (its configuration directory), not of the registration. They are ignored, not refused: one
// MachineRegistration serves Elemental 2 and Elemental 3 machines alike (and the Elemental 2 machines it migrates).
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
	add(snapshotterSet(inst.Snapshotter), "install.snapshotter", "Elemental 3 uses btrfs snapshots")
	reset := config.Elemental.Reset
	add(reset.Enabled && len(reset.ConfigURLs) > 0, "reset.config-urls", "cloud-init configuration of elemental-toolkit")
	add(reset.Enabled && reset.SystemURI != "", "reset.system-uri", "a reset reinstalls the recovery system's OS")
	add(reset.Enabled && reset.PowerOff, "reset.poweroff", "the recovery system reboots after a reset")
	add(len(networkConfig.Config) > 0 || len(networkConfig.IPAddresses) > 0, "network",
		"use the medium's network directory")
	sort.Strings(out)
	return out
}

// The snapshotter the MachineRegistration CRD defaults to (api/v1beta1 SnapshotterConfig); the API server writes
// it into every registration that does not set one, so only another value is a setting the user made.
const (
	defaultSnapshotterType     = "loopdevice"
	defaultSnapshotterMaxSnaps = 2
)

// snapshotterSet tells whether the registration sets a snapshotter other than the CRD default (L85, D4: the
// default was reported as an ignored setting on every Elemental 3 machine).
func snapshotterSet(s elementalv1.SnapshotterConfig) bool {
	return (s.Type != "" && s.Type != defaultSnapshotterType) ||
		(s.MaxSnaps != 0 && s.MaxSnaps != defaultSnapshotterMaxSnaps)
}

// The payload mark ends the script; binaries follow it byte for byte. The shell never reads past the exit before it.
const elemental3PayloadMark = "#ELEMENTAL_PAYLOAD"

const elemental3HookTemplate = `#!/bin/sh
` + elemental3HookMark + ` The Elemental 3 installer runs it inside the new system once the system is
# written (the configuration hook of the installation; a reset from the recovery system runs it again). It places
# the registration of this machine with the Elemental operator, the system agent configuration, and the
# registration client and system agent themselves straight into the installed system, root only where secret,
# instead of into the first-boot configuration.
#
# The optional first argument is a root directory to write under (tests); the installer passes none.
set -eu

root="${1:-}"
self="$0"
# Byte offset of the payload in this file (padded to a fixed width, so that the number does not change the offset).
payload={{ printf "%-10d" .PayloadOffset }} # payload offset

prepare() {
  target="${root}$1"
  dir="$(dirname "$target")"
  # Missing parents as usual (0755); the directory of the file itself root only (0700) unless the file is public.
  (umask 022 && mkdir -p "$(dirname "$dir")")
  (umask "$2" && mkdir -p "$dir")
  tmp="${target}.elemental-tmp"
  rm -f "$tmp"
}

finish() {
  chmod "$1" "$tmp"
  chown 0:0 "$tmp" 2>/dev/null || [ -n "$root" ]
  mv -f "$tmp" "$target"
}

writeFile() {
  prepare "$1" "$3"
  (umask 077 && base64 -d > "$tmp")
  finish "$2"
}

copyPayload() {
  prepare "$1" 022
  (umask 077 && tail -c +$((payload + $3 + 1)) "$self" | head -c "$4" > "$tmp")
  [ "$(wc -c < "$tmp")" -eq "$4" ]
  finish "$2"
}

link() {
  prepare "$1" 022
  ln -s "$2" "$tmp"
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
{{- if .LinkTo }}
link '{{ .Path }}' '{{ .LinkTo }}'
{{- else if .Payload }}
copyPayload '{{ .Path }}' {{ .Mode }} {{ .Offset }} {{ .Length }}
{{- else }}
writeFile '{{ .Path }}' {{ .Mode }} {{ .Umask }} <<'ELEMENTAL_FILE_END'
{{ .Content }}
ELEMENTAL_FILE_END
{{- end }}
{{ end -}}
exit 0
` + elemental3PayloadMark + `
`

var elemental3Hook = template.Must(template.New("hook").Parse(elemental3HookTemplate))

// RenderElemental3Hook renders the installation hook that writes the given files (inline ones base64, so that no
// content can end a here-document; Source files as a payload behind the script) after running the chained hook of
// the installer medium, if any.
func RenderElemental3Hook(fs vfs.FS, files []HookFile, chained []byte) ([]byte, error) {
	type file struct {
		Path, Mode, Content, Umask, LinkTo string
		Payload                            bool
		Offset, Length                     int64
	}
	data := struct {
		Chained       string
		Files         []file
		PayloadOffset int
	}{}
	if len(chained) > 0 {
		data.Chained = wrap76(base64.StdEncoding.EncodeToString(chained))
	}
	var payload bytes.Buffer
	for _, f := range files {
		if !filepath.IsAbs(f.Path) || strings.ContainsAny(f.Path, "'\n") {
			return nil, fmt.Errorf("invalid hook file path %q", f.Path)
		}
		if f.LinkTo != "" {
			if !filepath.IsAbs(f.LinkTo) || strings.ContainsAny(f.LinkTo, "'\n") {
				return nil, fmt.Errorf("invalid link target %q for %s", f.LinkTo, f.Path)
			}
			data.Files = append(data.Files, file{Path: f.Path, LinkTo: f.LinkTo})
			continue
		}
		if len(f.Mode) != 4 || strings.Trim(f.Mode, "01234567") != "" {
			return nil, fmt.Errorf("invalid mode %q for %s", f.Mode, f.Path)
		}
		if f.Source != "" {
			content, err := fs.ReadFile(f.Source)
			if err != nil {
				return nil, fmt.Errorf("reading %s for %s: %w", f.Source, f.Path, err)
			}
			data.Files = append(data.Files, file{Path: f.Path, Mode: f.Mode, Payload: true,
				Offset: int64(payload.Len()), Length: int64(len(content))})
			payload.Write(content)
			continue
		}
		// The directory of a secret file is root only; the directory of a file anyone may read stays traversable.
		umask := "077"
		if f.Mode[2:] != "00" {
			umask = "022"
		}
		data.Files = append(data.Files, file{Path: f.Path, Mode: f.Mode, Umask: umask,
			Content: wrap76(base64.StdEncoding.EncodeToString(f.Content))})
	}
	render := func() ([]byte, error) {
		var buf bytes.Buffer
		if err := elemental3Hook.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("rendering installation hook: %w", err)
		}
		return buf.Bytes(), nil
	}
	script, err := render()
	if err != nil {
		return nil, err
	}
	data.PayloadOffset = len(script)
	if script, err = render(); err != nil {
		return nil, err
	}
	if len(script) != data.PayloadOffset {
		return nil, errors.New("rendering installation hook: payload offset changed the script length")
	}
	return append(script, payload.Bytes()...), nil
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
