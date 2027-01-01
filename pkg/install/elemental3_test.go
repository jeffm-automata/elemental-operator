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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jaypipes/ghw"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/twpayne/go-vfs"
	"github.com/twpayne/go-vfs/vfst"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/runtime"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/elementalcli"
	"github.com/rancher/elemental-operator/pkg/register"
)

// A made-up token: the tests check it never appears in plain text in the hook.
const e3TestToken = "e3-test-agent-token-0123456789abcdef"

// Stand-ins for the binaries the hook installs (the running elemental-register and the medium's system agent);
// bytes a here-document or a text tool would damage.
const e3TestSelf = "/run/elemental/bin/elemental-register"

var (
	e3TestSelfContent  = []byte("\x7fELF register\x00\x01\x02\nELEMENTAL_FILE_END\n\xff\xfe" + strings.Repeat("r", 5000))
	e3TestAgentContent = []byte("\x7fELF agent\x00\r\n#ELEMENTAL_PAYLOAD\n\x80" + strings.Repeat("a", 3000))
)

type fakeElemental3Runner struct {
	resets int
	calls  []elementalcli.Elemental3Install
	hooks  [][]byte
	// descriptions holds the installation description each call was given (nil: none).
	descriptions [][]byte
	fs           vfs.FS
	err          error
}

func (f *fakeElemental3Runner) Reset(conf elementalcli.Elemental3Install) error {
	f.resets++
	return f.Install(conf)
}

func (f *fakeElemental3Runner) Install(conf elementalcli.Elemental3Install) error {
	f.calls = append(f.calls, conf)
	hook, err := f.fs.ReadFile(conf.ConfigScript)
	Expect(err).ToNot(HaveOccurred())
	info, err := f.fs.Stat(conf.ConfigScript)
	Expect(err).ToNot(HaveOccurred())
	Expect(info.Mode().Perm()).To(Equal(os.FileMode(0700)))
	f.hooks = append(f.hooks, hook)
	var desc []byte
	if conf.Description != "" {
		desc, err = f.fs.ReadFile(conf.Description)
		Expect(err).ToNot(HaveOccurred())
		info, err := f.fs.Stat(conf.Description)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
	}
	f.descriptions = append(f.descriptions, desc)
	return f.err
}

func e3Config() elementalv1.Config {
	return elementalv1.Config{
		Elemental: elementalv1.Elemental{
			Registration: elementalv1.Registration{
				URL:    "https://rancher.example.test/elemental/registration/abcdef",
				CACert: "a test ca",
				Auth:   "tpm",
			},
			SystemAgent: elementalv1.SystemAgent{
				URL:             "https://rancher.example.test/k8s/clusters/local",
				Token:           e3TestToken,
				SecretName:      "m-test",
				SecretNamespace: "fleet-default",
			},
		},
	}
}

// runHook runs a rendered hook with sh under a new root directory and returns the root.
func runHook(hook []byte) (string, error) {
	dir := GinkgoT().TempDir()
	root := filepath.Join(dir, "root")
	Expect(os.MkdirAll(filepath.Join(root, "tmp"), 0755)).To(Succeed())
	script := filepath.Join(dir, "hook.sh")
	Expect(os.WriteFile(script, hook, 0700)).To(Succeed())
	out, err := exec.Command("sh", script, root).CombinedOutput()
	if err != nil {
		return root, errors.New(string(out))
	}
	Expect(string(out)).To(BeEmpty(), "the hook prints nothing: the installer logs its output")
	return root, nil
}

var _ = Describe("Elemental 3 installation hook", Label("elemental3"), func() {
	It("writes every file root-only under the given root, with no temporary file left", func() {
		files := []HookFile{
			{Path: "/var/lib/elemental/registration/config.yaml", Mode: "0600", Content: []byte("elemental:\n  registration:\n    url: x\n")},
			{Path: "/etc/rancher/elemental/agent/envs", Mode: "0600", Content: []byte(e3TestToken)},
			{Path: "/var/lib/elemental/empty", Mode: "0600", Content: []byte{}},
			// A line that would end a plain here-document must survive.
			{Path: "/var/lib/elemental/tricky", Mode: "0640", Content: []byte("ELEMENTAL_FILE_END\n'\"$(id)\n")},
		}
		hook, err := RenderElemental3Hook(vfs.OSFS, files, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(hook)).ToNot(ContainSubstring(e3TestToken))
		Expect(string(hook)).ToNot(ContainSubstring("medium's own installation hook"))

		root, err := runHook(hook)
		Expect(err).ToNot(HaveOccurred())
		for _, f := range files {
			data, err := os.ReadFile(filepath.Join(root, f.Path))
			Expect(err).ToNot(HaveOccurred())
			Expect(data).To(Equal(f.Content))
			info, err := os.Stat(filepath.Join(root, f.Path))
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().Perm().String()).To(Equal(map[string]string{"0600": "-rw-------", "0640": "-rw-r-----"}[f.Mode]))
		}
		dirInfo, err := os.Stat(filepath.Join(root, "/var/lib/elemental/registration"))
		Expect(err).ToNot(HaveOccurred())
		Expect(dirInfo.Mode().Perm()).To(Equal(os.FileMode(0700)))
		for _, parent := range []string{"/var/lib/elemental", "/var/lib", "/etc/rancher", "/etc/rancher/elemental"} {
			info, err := os.Stat(filepath.Join(root, parent))
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0755)), "parents stay traversable: %s", parent)
		}
		leftovers, _ := filepath.Glob(filepath.Join(root, "*/*/*/*/*.elemental-tmp"))
		Expect(leftovers).To(BeEmpty())

		// A second run (a reset from the recovery system runs the hook again) writes the same files again.
		Expect(os.WriteFile(filepath.Join(root, files[1].Path), []byte("changed"), 0600)).To(Succeed())
		script := filepath.Join(filepath.Dir(root), "hook.sh")
		Expect(exec.Command("sh", script, root).Run()).To(Succeed())
		data, _ := os.ReadFile(filepath.Join(root, files[1].Path))
		Expect(data).To(Equal(files[1].Content))
	})

	It("runs the medium's own hook first, with the same arguments, and stops when it fails", func() {
		chained := []byte("#!/bin/sh\nset -eu\nmkdir -p \"$1/var/lib/rancher\"\necho cluster > \"$1/var/lib/rancher/server.yaml\"\n" +
			"[ ! -e \"$1/var/lib/elemental/registration/config.yaml\" ]\n")
		files := []HookFile{{Path: "/var/lib/elemental/registration/config.yaml", Mode: "0600", Content: []byte("reg")}}
		hook, err := RenderElemental3Hook(vfs.OSFS, files, chained)
		Expect(err).ToNot(HaveOccurred())
		root, err := runHook(hook)
		Expect(err).ToNot(HaveOccurred())
		data, err := os.ReadFile(filepath.Join(root, "/var/lib/rancher/server.yaml"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("cluster\n"))
		Expect(filepath.Join(root, files[0].Path)).To(BeAnExistingFile())
		tmpLeft, _ := os.ReadDir(filepath.Join(root, "tmp"))
		Expect(tmpLeft).To(BeEmpty())

		failing, err := RenderElemental3Hook(vfs.OSFS, files, []byte("#!/bin/sh\nexit 3\n"))
		Expect(err).ToNot(HaveOccurred())
		root, err = runHook(failing)
		Expect(err).To(HaveOccurred())
		Expect(filepath.Join(root, files[0].Path)).ToNot(BeAnExistingFile())
	})

	It("refuses paths and modes it cannot write safely", func() {
		_, err := RenderElemental3Hook(vfs.OSFS, []HookFile{{Path: "relative", Mode: "0600"}}, nil)
		Expect(err).To(HaveOccurred())
		_, err = RenderElemental3Hook(vfs.OSFS, []HookFile{{Path: "/a'b", Mode: "0600"}}, nil)
		Expect(err).To(HaveOccurred())
		_, err = RenderElemental3Hook(vfs.OSFS, []HookFile{{Path: "/a", Mode: "600; rm"}}, nil)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("Elemental 3 installer", Label("elemental3"), func() {
	var fs *vfst.TestFS
	var runner *fakeElemental3Runner
	var inst *elemental3Installer

	BeforeEach(func() {
		var cleanup func()
		var err error
		fs, cleanup, err = vfst.NewTestFS(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(cleanup)
		runner = &fakeElemental3Runner{fs: fs}
		disks := []*ghw.Disk{{Name: "vda", SizeBytes: 50 * 1024 * 1024 * 1024}, {Name: "sdb", SizeBytes: 8 * 1024 * 1024 * 1024}}
		inst = NewElemental3Installer(fs, disks).(*elemental3Installer)
		inst.runner = runner
		Expect(vfs.MkdirAll(fs, "/run/elemental/bin", 0755)).To(Succeed())
		Expect(fs.WriteFile(e3TestSelf, e3TestSelfContent, 0755)).To(Succeed())
		inst.self = e3TestSelf
	})

	It("installs to the registration's device with the hook, and removes the hook afterwards", func() {
		config := e3Config()
		config.Elemental.Install.Device = "/dev/vda"
		config.Elemental.Install.Debug = true
		state := register.State{EmulatedTPM: true, EmulatedTPMSeed: 42}
		Expect(inst.InstallElemental(config, state, elementalv1.NetworkConfig{})).To(Succeed())

		Expect(runner.calls).To(HaveLen(1))
		Expect(runner.calls[0]).To(Equal(elementalcli.Elemental3Install{Target: "/dev/vda", ConfigScript: Elemental3HookFile, Debug: true}))
		Expect(elementalcli.Elemental3InstallArgs(runner.calls[0])).To(Equal([]string{
			"elemental3ctl", "--debug", "install", "--target", "/dev/vda", "--config", Elemental3HookFile}))
		_, err := fs.Stat(Elemental3HookFile)
		Expect(os.IsNotExist(err)).To(BeTrue(), "the hook holds the agent token and must not stay in the live system")

		hook := runner.hooks[0]
		Expect(string(hook)).ToNot(ContainSubstring(e3TestToken))
		root, err := runHook(hook)
		Expect(err).ToNot(HaveOccurred())

		regData, err := os.ReadFile(filepath.Join(root, Elemental3RegistrationConfig))
		Expect(err).ToNot(HaveOccurred())
		reg := elementalv1.Config{}
		Expect(yaml.Unmarshal(regData, &reg)).To(Succeed())
		Expect(reg.Elemental.Registration).To(Equal(config.Elemental.Registration))
		Expect(reg.Elemental.SystemAgent.Token).To(BeEmpty(), "the registration file does not carry the agent token")

		stateData, err := os.ReadFile(filepath.Join(root, Elemental3RegistrationState))
		Expect(err).ToNot(HaveOccurred())
		gotState := register.State{}
		Expect(yaml.Unmarshal(stateData, &gotState)).To(Succeed())
		Expect(gotState.EmulatedTPMSeed).To(Equal(int64(42)), "the TPM emulation seed is kept, so the identity survives a reset")

		conn, err := os.ReadFile(filepath.Join(root, agentStateDir, "elemental_connection.json"))
		Expect(err).ToNot(HaveOccurred())
		ci := map[string]interface{}{}
		Expect(json.Unmarshal(conn, &ci)).To(Succeed())
		Expect(ci["kubeConfig"]).To(ContainSubstring(e3TestToken))
		Expect(ci["secretName"]).To(Equal("m-test"))
		for _, p := range []string{Elemental3RegistrationConfig, Elemental3RegistrationState,
			filepath.Join(agentStateDir, "elemental_connection.json"), filepath.Join(agentConfDir, "config.yaml"),
			filepath.Join(agentConfDir, "envs")} {
			info, err := os.Stat(filepath.Join(root, p))
			Expect(err).ToNot(HaveOccurred(), p)
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)), p)
		}
	})

	It("picks the disk with the device selector", func() {
		config := e3Config()
		config.Elemental.Install.DeviceSelector = elementalv1.DeviceSelector{
			{Key: elementalv1.DeviceSelectorKeySize, Operator: elementalv1.DeviceSelectorOpGt, Values: []string{"20Gi"}},
		}
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(runner.calls[0].Target).To(Equal("/dev/vda"))

		config.Elemental.Install.DeviceSelector[0].Values = []string{"100Gi"}
		err := inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})
		Expect(err).To(MatchError(ContainSubstring("no device found matching selector")))
		Expect(runner.calls).To(HaveLen(1))
	})

	It("chains the installation hook named by the medium's description", func() {
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("configScript: /run/initramfs/live/Install/setup.sh\n"), 0644)).To(Succeed())
		medium := []byte("#!/bin/sh\necho medium-hook\n")
		Expect(fs.WriteFile("/run/initramfs/live/Install/setup.sh", medium, 0700)).To(Succeed())
		config := e3Config()
		config.Elemental.Install.Device = "/dev/sdb"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(string(runner.hooks[0])).To(ContainSubstring(base64.StdEncoding.EncodeToString(medium)))

		// A description without a hook chains nothing.
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("disks: []\n"), 0644)).To(Succeed())
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(string(runner.hooks[1])).ToNot(ContainSubstring("medium's own installation hook"))

		// A description naming a missing hook is an error, not a silent skip.
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("configScript: /nowhere.sh\n"), 0644)).To(Succeed())
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("/nowhere.sh")))
		Expect(runner.calls).To(HaveLen(2))
	})

	It("names the medium's live script in the description it installs with, so the recovery partition gets it (L85 D6)", func() {
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/LiveOS", 0755)).To(Succeed())
		// The layout of the published installer medium's description: no installer.configScript; a key this
		// client does not know must survive.
		medium := "sourceOS: raw:///run/initramfs/live/LiveOS/squashfs.img\n" +
			"disks:\n- partitions:\n  - role: efi\n  - role: recovery\n  - role: system\n" +
			"installer:\n  overlayTree: dir:///run/initramfs/live\n  kernelCmdline: console=ttyS0\n" +
			"futureKey: kept\n"
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte(medium), 0644)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveSetup, []byte("#!/bin/sh\n"), 0755)).To(Succeed())
		config := e3Config()
		config.Elemental.Install.Device = "/dev/vda"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())

		Expect(runner.calls).To(HaveLen(1))
		Expect(runner.calls[0].Description).To(Equal(Elemental3HookDescription))
		Expect(elementalcli.Elemental3InstallArgs(runner.calls[0])).To(Equal([]string{
			"elemental3ctl", "install", "--description", Elemental3HookDescription, "--target", "/dev/vda", "--config", Elemental3HookFile}))
		got := map[string]interface{}{}
		Expect(yaml.Unmarshal(runner.descriptions[0], &got)).To(Succeed())
		want := map[string]interface{}{}
		Expect(yaml.Unmarshal([]byte(medium), &want)).To(Succeed())
		want["installer"].(map[string]interface{})["configScript"] = "/run/initramfs/live/LiveOS/setup.sh"
		Expect(got).To(Equal(want))
		_, err := fs.Stat(Elemental3HookDescription)
		Expect(os.IsNotExist(err)).To(BeTrue(), "the copy is removed after the installation")

		// A description with no installer section, and one that already names another script.
		for _, d := range []string{"disks: []\n", "installer:\n  configScript: /elsewhere.sh\n", ""} {
			Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte(d), 0644)).To(Succeed())
			Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
			got := map[string]interface{}{}
			Expect(yaml.Unmarshal(runner.descriptions[len(runner.descriptions)-1], &got)).To(Succeed())
			Expect(got["installer"]).To(Equal(map[string]interface{}{"configScript": "/run/initramfs/live/LiveOS/setup.sh"}), d)
		}

		// A broken description is an error, not a silent installation without a reset path.
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("installer: [a, b]\n"), 0644)).To(Succeed())
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("installer is not a mapping")))

		// No live script on the medium: the medium's own description, as before.
		Expect(fs.Remove(Elemental3LiveSetup)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte(medium), 0644)).To(Succeed())
		n := len(runner.calls)
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(runner.calls[n].Description).To(BeEmpty())
	})

	It("resets with the recovery partition's own description", func() {
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/LiveOS", 0755)).To(Succeed())
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveSetup, []byte("#!/bin/sh\n"), 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("disks: []\n"), 0644)).To(Succeed())
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(runner.calls[0].Description).To(BeEmpty())
		Expect(elementalcli.Elemental3ResetArgs(runner.calls[0])).ToNot(ContainElement("--description"))
	})

	It("resets with the recovery partition's real size when the kept description names a larger one (L87)", func() {
		// What the installer kept on the recovery partition of a seed-medium machine: the partition has 1152 MiB,
		// the description 1408 MiB (the installer sized the content after partitioning).
		kept := "sourceOS:\n    uri: raw:///run/initramfs/live/LiveOS/squashfs.img\n" +
			"disks:\n    - partitions:\n" +
			"        - label: EFI\n          size: 1024\n          role: efi\n          uuid: 8d6da81b-c127-4ebb-8078-e8883d27ca8b\n" +
			"        - label: RECOVERY\n          fileSystem: ext4\n          size: 1408\n          role: recovery\n          uuid: 2805cb92-3dca-4de0-872c-2abb08e4706e\n          hidden: true\n" +
			"        - label: SYSTEM\n          role: system\n          uuid: 876a324e-bfd2-4d36-a827-a592c2df2af5\n" +
			"configScript: /run/initramfs/live/Install/setup.sh\nfutureKey: kept\n"
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte(kept), 0644)).To(Succeed())
		Expect(fs.WriteFile("/run/initramfs/live/Install/setup.sh", []byte("#!/bin/sh\n"), 0700)).To(Succeed())
		inst.disks = []*ghw.Disk{{Name: "vda", SizeBytes: 30 * 1024 * 1024 * 1024, Partitions: []*ghw.Partition{
			{Name: "vda1", Label: "EFI", UUID: "8D6DA81B-C127-4EBB-8078-E8883D27CA8B", SizeBytes: 1024 * 1024 * 1024},
			{Name: "vda2", Label: "RECOVERY", UUID: "2805CB92-3DCA-4DE0-872C-2ABB08E4706E", SizeBytes: 1152 * 1024 * 1024},
			{Name: "vda3", Label: "SYSTEM", UUID: "876A324E-BFD2-4D36-A827-A592C2DF2AF5", SizeBytes: 28 * 1024 * 1024 * 1024},
		}}}
		var commands []string
		inst.command = func(name string, args ...string) ([]byte, error) {
			commands = append(commands, strings.Join(append([]string{name}, args...), " "))
			return nil, nil
		}
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(runner.calls[0].Description).To(Equal(Elemental3HookDescription))
		Expect(commands).To(ContainElement("sfdisk --delete /dev/vda 3"))
		Expect(elementalcli.Elemental3ResetArgs(runner.calls[0])).To(Equal([]string{
			"elemental3ctl", "reset", "--description", Elemental3HookDescription, "--config", Elemental3HookFile}))
		var got struct {
			Disks []struct {
				Partitions []struct {
					Label string `yaml:"label"`
					Size  int    `yaml:"size"`
					UUID  string `yaml:"uuid"`
				} `yaml:"partitions"`
			} `yaml:"disks"`
			ConfigScript string `yaml:"configScript"`
			FutureKey    string `yaml:"futureKey"`
		}
		Expect(yaml.Unmarshal(runner.descriptions[0], &got)).To(Succeed())
		Expect(got.Disks[0].Partitions[1].Size).To(Equal(1152), "the size the partition has")
		Expect(got.Disks[0].Partitions[0].Size).To(Equal(1024))
		Expect(got.Disks[0].Partitions[2].Size).To(Equal(0), "the system partition keeps taking the rest")
		Expect(got.ConfigScript).To(Equal("/run/initramfs/live/Install/setup.sh"), "the kept hook is still chained")
		Expect(got.FutureKey).To(Equal("kept"))
		_, err := fs.Stat(Elemental3HookDescription)
		Expect(os.IsNotExist(err)).To(BeTrue(), "the copy is removed after the reset")

		// Sizes that agree, or no partition found: the kept description as it is.
		for _, size := range []uint64{1408, 0} {
			inst.disks[0].Partitions[1].SizeBytes = size * 1024 * 1024
			if size == 0 {
				inst.disks[0].Partitions = inst.disks[0].Partitions[:1]
			}
			n := len(runner.calls)
			Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
			Expect(runner.calls[n].Description).To(BeEmpty())
		}
	})

	It("removes the system partition before the reset creates it again, and nothing else (L87)", func() {
		desc := "disks:\n    - partitions:\n" +
			"        - label: EFI\n          role: efi\n          uuid: 8d6da81b-c127-4ebb-8078-e8883d27ca8b\n" +
			"        - label: RECOVERY\n          size: 1152\n          role: recovery\n          uuid: 2805cb92-3dca-4de0-872c-2abb08e4706e\n" +
			"        - label: SYSTEM\n          role: system\n          uuid: 876a324e-bfd2-4d36-a827-a592c2df2af5\n"
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte(desc), 0644)).To(Succeed())
		inst.disks = []*ghw.Disk{{Name: "nvme0n1", SizeBytes: 30 * 1024 * 1024 * 1024, Partitions: []*ghw.Partition{
			{Name: "nvme0n1p1", Label: "EFI", UUID: "8D6DA81B-C127-4EBB-8078-E8883D27CA8B", SizeBytes: 1024 * 1024 * 1024},
			{Name: "nvme0n1p2", Label: "RECOVERY", UUID: "2805CB92-3DCA-4DE0-872C-2ABB08E4706E", SizeBytes: 1152 * 1024 * 1024},
			{Name: "nvme0n1p3", Label: "SYSTEM", UUID: "876A324E-BFD2-4D36-A827-A592C2DF2AF5", SizeBytes: 28 * 1024 * 1024 * 1024},
		}}}
		var log []string
		inst.command = func(name string, args ...string) ([]byte, error) {
			log = append(log, strings.Join(append([]string{name}, args...), " "))
			return nil, nil
		}
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(log).To(Equal([]string{
			"wipefs --all /dev/nvme0n1p3",
			"sfdisk --delete /dev/nvme0n1 3",
			"partx -u /dev/nvme0n1",
			"udevadm settle",
		}), "the installer's reset formats only partitions it creates: the old system file system must go first")
		Expect(runner.resets).To(Equal(1))
		Expect(runner.calls[0].Description).To(BeEmpty(), "sizes agree: the kept description as it is")

		// No system partition on the disk (a disk image's first boot): nothing to remove.
		log = nil
		inst.disks[0].Partitions = inst.disks[0].Partitions[:2]
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(log).To(BeEmpty())
		Expect(runner.resets).To(Equal(2))

		// Removing fails: no reset on a half-prepared disk.
		inst.disks[0].Partitions = append(inst.disks[0].Partitions, &ghw.Partition{Name: "nvme0n1p3", Label: "SYSTEM", SizeBytes: 1})
		inst.command = func(name string, args ...string) ([]byte, error) {
			if name == "sfdisk" {
				return []byte("busy"), errors.New("exit status 1")
			}
			return nil, nil
		}
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("removing partition 3 of /dev/nvme0n1")))
		Expect(runner.resets).To(Equal(2))
	})

	It("reports an installer failure and still removes the hook", func() {
		runner.err = errors.New("boom")
		config := e3Config()
		config.Elemental.Install.Device = "/dev/vda"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("boom")))
		_, err := fs.Stat(Elemental3HookFile)
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("does not reset the network or configure a pre-installed OS", func() {
		Expect(inst.ResetElementalNetwork()).To(MatchError(ErrElemental3Unsupported))
		Expect(inst.WriteLocalSystemAgentConfig(e3Config().Elemental)).To(MatchError(ErrElemental3Unsupported))
	})

	It("lists the Elemental 2 settings it does not apply", func() {
		Expect(Elemental3UnsupportedSettings(e3Config(), elementalv1.NetworkConfig{})).To(BeEmpty())
		config := e3Config()
		config.CloudConfig = map[string]runtime.RawExtension{"users": {Raw: []byte(`[{"name":"root"}]`)}}
		config.Elemental.Install.ConfigURLs = []string{"x"}
		config.Elemental.Install.PowerOff = true
		// The CRD default (the API server writes it into every registration) is not a setting the user made (L85 D4).
		config.Elemental.Install.Snapshotter = elementalv1.SnapshotterConfig{Type: "loopdevice", MaxSnaps: 2}
		Expect(Elemental3UnsupportedSettings(config, elementalv1.NetworkConfig{})).ToNot(ContainElement(HavePrefix("install.snapshotter")))
		config.Elemental.Install.Snapshotter = elementalv1.SnapshotterConfig{Type: "loopdevice", MaxSnaps: 5}
		Expect(Elemental3UnsupportedSettings(config, elementalv1.NetworkConfig{})).To(ContainElement(HavePrefix("install.snapshotter")))
		config.Elemental.Install.Snapshotter = elementalv1.SnapshotterConfig{Type: "btrfs", MaxSnaps: 2}
		config.Elemental.Reset.Enabled = true
		config.Elemental.Reset.SystemURI = "oci:example/os:1"
		config.Elemental.Reset.ResetPersistent = true
		config.Elemental.Reset.ResetOEM = true
		config.Elemental.Reset.Reboot = true
		got := Elemental3UnsupportedSettings(config, elementalv1.NetworkConfig{IPAddresses: map[string]string{"a": "b"}})
		names := []string{}
		for _, g := range got {
			names = append(names, strings.SplitN(g, " ", 2)[0])
		}
		// reset.enabled is applied (operator-driven reset from the recovery system); the defaults of the other reset
		// fields are not reported.
		Expect(names).To(Equal([]string{"cloud-config", "install.config-urls", "install.poweroff", "install.snapshotter", "network", "reset.system-uri"}))

		// Reset settings of a registration without reset are not reported either.
		config.Elemental.Reset.Enabled = false
		Expect(Elemental3UnsupportedSettings(config, elementalv1.NetworkConfig{})).ToNot(ContainElement(HavePrefix("reset.")))
	})
})

var _ = Describe("Elemental 3 installed system", Label("elemental3"), func() {
	var fs *vfst.TestFS
	var runner *fakeElemental3Runner
	var inst *elemental3Installer

	BeforeEach(func() {
		var cleanup func()
		var err error
		fs, cleanup, err = vfst.NewTestFS(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(cleanup)
		runner = &fakeElemental3Runner{fs: fs}
		inst = NewElemental3Installer(fs, []*ghw.Disk{{Name: "vda", SizeBytes: 50 * 1024 * 1024 * 1024}}).(*elemental3Installer)
		inst.runner = runner
		Expect(vfs.MkdirAll(fs, "/run/elemental/bin", 0755)).To(Succeed())
		Expect(fs.WriteFile(e3TestSelf, e3TestSelfContent, 0755)).To(Succeed())
		inst.self = e3TestSelf
	})

	withAgentOnMedium := func() {
		Expect(vfs.MkdirAll(fs, filepath.Dir(Elemental3LiveSystemAgent), 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveSystemAgent, e3TestAgentContent, 0755)).To(Succeed())
	}

	install := func(config elementalv1.Config) string {
		config.Elemental.Install.Device = "/dev/vda"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		root, err := runHook(runner.hooks[len(runner.hooks)-1])
		Expect(err).ToNot(HaveOccurred())
		return root
	}

	expectLink := func(root, path, target string) {
		GinkgoHelper()
		got, err := os.Readlink(filepath.Join(root, path))
		Expect(err).ToNot(HaveOccurred(), path)
		Expect(got).To(Equal(target))
	}

	It("installs elemental-register, the medium's system agent and their units, enabled", func() {
		withAgentOnMedium()
		root := install(e3Config())

		for path, want := range map[string][]byte{Elemental3RegisterBin: e3TestSelfContent, Elemental3SystemAgentBin: e3TestAgentContent} {
			got, err := os.ReadFile(filepath.Join(root, path))
			Expect(err).ToNot(HaveOccurred(), path)
			Expect(got).To(Equal(want), "binary copied byte for byte: %s", path)
			info, _ := os.Stat(filepath.Join(root, path))
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0755)), path)
		}
		binDir, _ := os.Stat(filepath.Join(root, Elemental3BinDir))
		Expect(binDir.Mode().Perm()).To(Equal(os.FileMode(0755)))

		agentUnit, err := os.ReadFile(filepath.Join(root, "/etc/systemd/system", Elemental3SystemAgentUnit))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(agentUnit)).To(ContainSubstring("ExecStart=/usr/local/bin/elemental-system-agent sentinel"))
		Expect(string(agentUnit)).To(ContainSubstring("Environment=CATTLE_AGENT_CONFIG=/etc/rancher/elemental/agent/config.yaml"))
		Expect(string(agentUnit)).To(ContainSubstring("EnvironmentFile=-/etc/rancher/elemental/agent/envs"))
		regUnit, err := os.ReadFile(filepath.Join(root, "/etc/systemd/system", Elemental3RegisterUnit))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(regUnit)).To(ContainSubstring("ExecStart=/usr/local/bin/elemental-register --debug --installer elemental3\n"),
			"the update registration reads the registration under /var (the elemental3 default paths)")
		Expect(filepath.Join(root, "/etc/systemd/system", Elemental3RegisterTimer)).To(BeAnExistingFile())
		for _, unit := range []string{Elemental3SystemAgentUnit, Elemental3RegisterUnit, Elemental3RegisterTimer, Elemental3HostnameUnit} {
			info, err := os.Stat(filepath.Join(root, "/etc/systemd/system", unit))
			Expect(err).ToNot(HaveOccurred(), unit)
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0644)), unit)
		}
		unitDir, _ := os.Stat(filepath.Join(root, "/etc/systemd/system"))
		Expect(unitDir.Mode().Perm()).To(Equal(os.FileMode(0755)), "a public file's directory stays readable")

		expectLink(root, "/etc/systemd/system/multi-user.target.wants/"+Elemental3SystemAgentUnit, "/etc/systemd/system/"+Elemental3SystemAgentUnit)
		expectLink(root, "/etc/systemd/system/timers.target.wants/"+Elemental3RegisterTimer, "/etc/systemd/system/"+Elemental3RegisterTimer)
		expectLink(root, "/etc/systemd/system/multi-user.target.wants/"+Elemental3HostnameUnit, "/etc/systemd/system/"+Elemental3HostnameUnit)

		// The secrets stay root only next to the public units.
		info, _ := os.Stat(filepath.Join(root, agentConfDir))
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0700)))
		Expect(string(runner.hooks[0])).ToNot(ContainSubstring(e3TestToken))

		// A second run (a reset runs the hook again) replaces binaries, units and links.
		Expect(os.WriteFile(filepath.Join(root, Elemental3RegisterBin), []byte("old"), 0755)).To(Succeed())
		script := filepath.Join(filepath.Dir(root), "hook.sh")
		out, err := exec.Command("sh", script, root).CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(out))
		got, _ := os.ReadFile(filepath.Join(root, Elemental3RegisterBin))
		Expect(got).To(Equal(e3TestSelfContent))
		expectLink(root, "/etc/systemd/system/multi-user.target.wants/"+Elemental3SystemAgentUnit, "/etc/systemd/system/"+Elemental3SystemAgentUnit)
	})

	It("installs and registers without a system agent on the medium, and does not enable one", func() {
		root := install(e3Config())
		Expect(filepath.Join(root, Elemental3RegisterBin)).To(BeAnExistingFile())
		Expect(filepath.Join(root, Elemental3SystemAgentBin)).ToNot(BeAnExistingFile())
		Expect(filepath.Join(root, "/etc/systemd/system", Elemental3SystemAgentUnit)).ToNot(BeAnExistingFile())
		_, err := os.Lstat(filepath.Join(root, "/etc/systemd/system/multi-user.target.wants", Elemental3SystemAgentUnit))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("sets the MachineInventory name as hostname at first boot unless the medium sets one", func() {
		root := install(e3Config())
		unit, err := os.ReadFile(filepath.Join(root, "/etc/systemd/system", Elemental3HostnameUnit))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(unit)).To(ContainSubstring("ExecStart=/usr/bin/hostnamectl set-hostname m-test\n"))
		Expect(string(unit)).To(ContainSubstring("ConditionFileNotEmpty=!/etc/hostname\n"),
			"the Elemental 3 OS image has an empty /etc/hostname: only a non-empty one is a hostname the medium set (L85)")
		Expect(string(unit)).ToNot(ContainSubstring("ConditionPathExists=!/etc/hostname"))
		Expect(filepath.Join(root, "/etc/hostname")).ToNot(BeAnExistingFile(),
			"a hostname file in the new system would make a first-boot configuration that writes one fail")

		config := e3Config()
		config.Elemental.SystemAgent.SecretName = "bad_name;reboot"
		root = install(config)
		Expect(filepath.Join(root, "/etc/systemd/system", Elemental3HostnameUnit)).ToNot(BeAnExistingFile())
	})

	It("accepts as hostname what the registration server makes of a name, and nothing else", func() {
		for _, name := range []string{"m-0a1b2c", "e3.edge-1", "a", strings.Repeat("a", 63)} {
			Expect(isValidHostname(name)).To(BeTrue(), name)
		}
		for _, name := range []string{"", "-a", "a-", "a..b", "a_b", "a b", "a'b", strings.Repeat("a", 65)} {
			Expect(isValidHostname(name)).To(BeFalse(), name)
		}
	})

	It("refuses a payload source it cannot read", func() {
		inst.self = "/nowhere/elemental-register"
		config := e3Config()
		config.Elemental.Install.Device = "/dev/vda"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("/nowhere/elemental-register")))
		Expect(runner.calls).To(BeEmpty())
	})

	It("resets from the recovery system with a new hook that chains the medium's hook, not the old registration", func() {
		withAgentOnMedium()
		// The installation: the medium has a hook of its own (Kubernetes image).
		medium := []byte("#!/bin/sh\nset -eu\nmkdir -p \"$1/var/lib/rancher\"\necho cluster >> \"$1/var/lib/rancher/server.yaml\"\n")
		Expect(vfs.MkdirAll(fs, "/run/initramfs/live/Install", 0755)).To(Succeed())
		Expect(fs.WriteFile(Elemental3LiveInstallDesc, []byte("configScript: /run/initramfs/live/Install/setup.sh\n"), 0644)).To(Succeed())
		Expect(fs.WriteFile("/run/initramfs/live/Install/setup.sh", medium, 0700)).To(Succeed())
		installRoot := install(e3Config())
		installHook := runner.hooks[0]
		Expect(filepath.Join(installRoot, "/var/lib/rancher/server.yaml")).To(BeAnExistingFile())

		// The recovery system: the installer kept the installation's hook as the description's hook.
		Expect(fs.WriteFile("/run/initramfs/live/Install/setup.sh", installHook, 0700)).To(Succeed())
		wrapped, ours, err := UnwrapElemental3Hook(installHook)
		Expect(err).ToNot(HaveOccurred())
		Expect(ours).To(BeTrue())
		Expect(wrapped).To(Equal(medium))

		config := e3Config()
		config.Elemental.SystemAgent.Token = "e3-new-token-after-reset"
		config.Elemental.SystemAgent.SecretName = "m-new"
		config.Elemental.Reset.Debug = true
		Expect(inst.ResetElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(Succeed())
		Expect(runner.resets).To(Equal(1))
		Expect(runner.calls[1]).To(Equal(elementalcli.Elemental3Install{ConfigScript: Elemental3HookFile, Debug: true}))
		Expect(elementalcli.Elemental3ResetArgs(runner.calls[1])).To(Equal([]string{
			"elemental3ctl", "--debug", "reset", "--config", Elemental3HookFile}))
		_, err = fs.Stat(Elemental3HookFile)
		Expect(os.IsNotExist(err)).To(BeTrue())

		resetHook := runner.hooks[1]
		Expect(bytes.Count(resetHook, []byte(elemental3HookMark))).To(Equal(1), "the old hook is not nested in the new one")
		root, err := runHook(resetHook)
		Expect(err).ToNot(HaveOccurred())
		server, _ := os.ReadFile(filepath.Join(root, "/var/lib/rancher/server.yaml"))
		Expect(string(server)).To(Equal("cluster\n"), "the medium's hook ran once")
		conn, err := os.ReadFile(filepath.Join(root, agentStateDir, "elemental_connection.json"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(conn)).To(ContainSubstring("e3-new-token-after-reset"))
		Expect(string(conn)).ToNot(ContainSubstring(e3TestToken))
		Expect(filepath.Join(root, Elemental3SystemAgentBin)).To(BeAnExistingFile())
		unit, _ := os.ReadFile(filepath.Join(root, "/etc/systemd/system", Elemental3HostnameUnit))
		Expect(string(unit)).To(ContainSubstring("set-hostname m-new"))
	})

	It("does not take a foreign hook for its own", func() {
		_, ours, err := UnwrapElemental3Hook([]byte("#!/bin/sh\n# Written by someone else.\n"))
		Expect(ours).To(BeFalse())
		Expect(err).ToNot(HaveOccurred())
		hook, err := RenderElemental3Hook(vfs.OSFS, []HookFile{{Path: "/a", Mode: "0600", Content: []byte("x")}}, nil)
		Expect(err).ToNot(HaveOccurred())
		wrapped, ours, err := UnwrapElemental3Hook(hook)
		Expect(ours).To(BeTrue())
		Expect(err).ToNot(HaveOccurred())
		Expect(wrapped).To(BeNil())
	})
})
