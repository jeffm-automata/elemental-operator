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

type fakeElemental3Runner struct {
	calls []elementalcli.Elemental3Install
	hooks [][]byte
	fs    vfs.FS
	err   error
}

func (f *fakeElemental3Runner) Install(conf elementalcli.Elemental3Install) error {
	f.calls = append(f.calls, conf)
	hook, err := f.fs.ReadFile(conf.ConfigScript)
	Expect(err).ToNot(HaveOccurred())
	info, err := f.fs.Stat(conf.ConfigScript)
	Expect(err).ToNot(HaveOccurred())
	Expect(info.Mode().Perm()).To(Equal(os.FileMode(0700)))
	f.hooks = append(f.hooks, hook)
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
		hook, err := RenderElemental3Hook(files, nil)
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
		hook, err := RenderElemental3Hook(files, chained)
		Expect(err).ToNot(HaveOccurred())
		root, err := runHook(hook)
		Expect(err).ToNot(HaveOccurred())
		data, err := os.ReadFile(filepath.Join(root, "/var/lib/rancher/server.yaml"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("cluster\n"))
		Expect(filepath.Join(root, files[0].Path)).To(BeAnExistingFile())
		tmpLeft, _ := os.ReadDir(filepath.Join(root, "tmp"))
		Expect(tmpLeft).To(BeEmpty())

		failing, err := RenderElemental3Hook(files, []byte("#!/bin/sh\nexit 3\n"))
		Expect(err).ToNot(HaveOccurred())
		root, err = runHook(failing)
		Expect(err).To(HaveOccurred())
		Expect(filepath.Join(root, files[0].Path)).ToNot(BeAnExistingFile())
	})

	It("refuses paths and modes it cannot write safely", func() {
		_, err := RenderElemental3Hook([]HookFile{{Path: "relative", Mode: "0600"}}, nil)
		Expect(err).To(HaveOccurred())
		_, err = RenderElemental3Hook([]HookFile{{Path: "/a'b", Mode: "0600"}}, nil)
		Expect(err).To(HaveOccurred())
		_, err = RenderElemental3Hook([]HookFile{{Path: "/a", Mode: "600; rm"}}, nil)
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

	It("reports an installer failure and still removes the hook", func() {
		runner.err = errors.New("boom")
		config := e3Config()
		config.Elemental.Install.Device = "/dev/vda"
		Expect(inst.InstallElemental(config, register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ContainSubstring("boom")))
		_, err := fs.Stat(Elemental3HookFile)
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("does not reset, reset the network or configure a pre-installed OS", func() {
		Expect(inst.ResetElemental(e3Config(), register.State{}, elementalv1.NetworkConfig{})).To(MatchError(ErrElemental3Unsupported))
		Expect(inst.ResetElementalNetwork()).To(MatchError(ErrElemental3Unsupported))
		Expect(inst.WriteLocalSystemAgentConfig(e3Config().Elemental)).To(MatchError(ErrElemental3Unsupported))
	})

	It("lists the Elemental 2 settings it does not apply", func() {
		Expect(Elemental3UnsupportedSettings(e3Config(), elementalv1.NetworkConfig{})).To(BeEmpty())
		config := e3Config()
		config.CloudConfig = map[string]runtime.RawExtension{"users": {Raw: []byte(`[{"name":"root"}]`)}}
		config.Elemental.Install.ConfigURLs = []string{"x"}
		config.Elemental.Install.PowerOff = true
		config.Elemental.Install.Snapshotter.Type = "loopdevice"
		config.Elemental.Reset.Enabled = true
		got := Elemental3UnsupportedSettings(config, elementalv1.NetworkConfig{IPAddresses: map[string]string{"a": "b"}})
		names := []string{}
		for _, g := range got {
			names = append(names, strings.SplitN(g, " ", 2)[0])
		}
		Expect(names).To(Equal([]string{"cloud-config", "install.config-urls", "install.poweroff", "install.snapshotter", "network", "reset.enabled"}))
	})
})
