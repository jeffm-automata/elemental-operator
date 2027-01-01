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
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/test"
	managementv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
)

var _ = Describe("Elemental 3 seed image", Label("elemental3"), func() {
	var r *SeedImageReconciler
	var mRegistration *elementalv1.MachineRegistration
	var seedImg *elementalv1.SeedImage
	var setting *managementv3.Setting
	var objKey types.NamespacedName

	BeforeEach(func() {
		r = &SeedImageReconciler{
			Client:                   cl,
			SeedImageImage:           "registry.example.test/seedimage-builder:latest",
			SeedImageImagePullPolicy: corev1.PullIfNotPresent,
		}
		mRegistration = &elementalv1.MachineRegistration{
			ObjectMeta: metav1.ObjectMeta{Name: "e3-registration", Namespace: "default"},
			Spec: elementalv1.MachineRegistrationSpec{
				Config: elementalv1.Config{Elemental: elementalv1.Elemental{
					Registration: elementalv1.Registration{Auth: "tpm"},
					Install:      elementalv1.Install{Device: "/dev/vda"},
				}},
			},
		}
		seedImg = &elementalv1.SeedImage{
			ObjectMeta: metav1.ObjectMeta{Name: "e3-seed", Namespace: "default"},
			Spec: elementalv1.SeedImageSpec{
				BaseImage:              "https://downloads.example.test/elemental3-installer.iso",
				MachineRegistrationRef: &corev1.ObjectReference{Name: mRegistration.Name, Namespace: mRegistration.Namespace},
				Type:                   elementalv1.TypeIso,
				Installer:              elementalv1.InstallerElemental3,
			},
		}
		setting = &managementv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "server-url"}, Value: "https://rancher.example.test"}
		objKey = types.NamespacedName{Namespace: seedImg.Namespace, Name: seedImg.Name}

		Expect(cl.Create(ctx, mRegistration)).To(Succeed())
		Expect(cl.Create(ctx, setting)).To(Succeed())
		mRegistration.Status = elementalv1.MachineRegistrationStatus{
			RegistrationURL:   "https://rancher.example.test/elemental/registration/e3token",
			RegistrationToken: "e3token",
			Conditions: []metav1.Condition{{Type: elementalv1.ReadyCondition, Reason: elementalv1.SuccessfullyCreatedReason,
				Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now()}},
		}
		Expect(cl.Status().Update(ctx, mRegistration)).To(Succeed())
	})

	AfterEach(func() {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: objKey.Namespace, Name: objKey.Name}}
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: objKey.Namespace, Name: objKey.Name}}
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: objKey.Namespace, Name: objKey.Name}}
		Expect(test.CleanupAndWait(ctx, cl, mRegistration, seedImg, setting, pod, svc, cm)).To(Succeed())
	})

	reconcileOnce := func() {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
		Expect(err).ToNot(HaveOccurred())
		Expect(cl.Get(ctx, objKey, seedImg)).To(Succeed())
	}

	It("builds the Elemental 3 installer ISO with the registration, the client and the live script added", func() {
		Expect(cl.Create(ctx, seedImg)).To(Succeed())
		reconcileOnce()

		ready := meta.FindStatusCondition(seedImg.Status.Conditions, elementalv1.ReadyCondition)
		Expect(ready).ToNot(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))

		pod := &corev1.Pod{}
		Expect(cl.Get(ctx, objKey, pod)).To(Succeed())
		Expect(pod.Annotations).To(HaveKeyWithValue(podAnnotationInstaller, elementalv1.InstallerElemental3))
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		cmd := pod.Spec.InitContainers[0].Args[0]
		Expect(cmd).To(ContainSubstring("curl -Lo /iso/base.iso " + seedImg.Spec.BaseImage))
		Expect(cmd).To(ContainSubstring("-map /overlay/reg/livecd-cloud-config.yaml /elemental/registration.yaml"))
		Expect(cmd).To(ContainSubstring("-map /usr/sbin/elemental-register /elemental/elemental-register"))
		Expect(cmd).To(ContainSubstring("$(test -x /usr/sbin/elemental-system-agent && echo -map /usr/sbin/elemental-system-agent /elemental/elemental-system-agent)"))
		Expect(cmd).To(ContainSubstring("-map /overlay/e3/setup.sh /LiveOS/setup.sh"))
		Expect(cmd).ToNot(ContainSubstring("/livecd-cloud-config.yaml -map"), "not the Elemental 2 layout")
		Expect(cmd).ToNot(ContainSubstring("iso-config/cloud-config.yaml"))

		var items []corev1.KeyToPath
		for _, v := range pod.Spec.Volumes {
			if v.ConfigMap != nil {
				items = v.ConfigMap.Items
			}
		}
		Expect(items).To(ContainElement(HaveField("Path", elemental3SetupMountPath)))
		for _, it := range items {
			if it.Path == elemental3SetupMountPath {
				Expect(it.Key).To(Equal(configMapKeyElemental3Setup))
				Expect(*it.Mode).To(Equal(int32(0755)))
			}
		}

		cm := &corev1.ConfigMap{}
		Expect(cl.Get(ctx, objKey, cm)).To(Succeed())
		Expect(string(cm.BinaryData[configMapKeyElemental3Setup])).To(Equal(elemental3LiveSetup))
		reg := string(cm.BinaryData[configMapKeyRegistration])
		Expect(reg).To(ContainSubstring("url: https://rancher.example.test/elemental/registration/e3token"))
		Expect(reg).ToNot(ContainSubstring("token:"), "no cluster or agent token on the medium")
	})

	It("rebuilds when the installer of an existing seed image changes", func() {
		seedImg.Spec.Installer = ""
		Expect(cl.Create(ctx, seedImg)).To(Succeed())
		reconcileOnce()
		pod := &corev1.Pod{}
		Expect(cl.Get(ctx, objKey, pod)).To(Succeed())
		Expect(pod.Annotations[podAnnotationInstaller]).To(BeEmpty())

		seedImg.Spec.Installer = elementalv1.InstallerElemental3
		Expect(cl.Update(ctx, seedImg)).To(Succeed())
		reconcileOnce()
		cm := &corev1.ConfigMap{}
		Expect(cl.Get(ctx, objKey, cm)).To(Succeed())
		Expect(cm.BinaryData).To(HaveKey(configMapKeyElemental3Setup))
		// The old pod is deleted; the next reconcile creates the new one.
		Eventually(func() string {
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: objKey})
			p := &corev1.Pod{}
			if err := cl.Get(ctx, objKey, p); err != nil {
				return ""
			}
			return p.Annotations[podAnnotationInstaller]
		}).Should(Equal(elementalv1.InstallerElemental3))
	})

	DescribeTable("refuses what an Elemental 3 seed image cannot do, without a build pod",
		func(mutate func(*elementalv1.SeedImage), msg string) {
			mutate(seedImg)
			Expect(cl.Create(ctx, seedImg)).To(Succeed())
			reconcileOnce()
			ready := meta.FindStatusCondition(seedImg.Status.Conditions, elementalv1.ReadyCondition)
			Expect(ready).ToNot(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(elementalv1.InvalidConfigurationReason))
			Expect(ready.Message).To(ContainSubstring(msg))
			Expect(cl.Get(ctx, objKey, &corev1.Pod{})).ToNot(Succeed())
		},
		Entry("raw disk images", func(s *elementalv1.SeedImage) { s.Spec.Type = elementalv1.TypeRaw }, "type iso only"),
		Entry("cloud-config", func(s *elementalv1.SeedImage) {
			s.Spec.CloudConfig = map[string]runtime.RawExtension{"users": {Raw: []byte(`[{"name":"x"}]`)}}
		}, "butane.yaml"),
	)

	It("is refused by the API server for an unknown installer", func() {
		seedImg.Spec.Installer = "elemental4"
		err := cl.Create(ctx, seedImg)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.installer"))
		seedImg = &elementalv1.SeedImage{ObjectMeta: metav1.ObjectMeta{Name: "e3-seed", Namespace: "default"}}
	})
})

var _ = Describe("Elemental 3 seed image pieces", Label("elemental3"), func() {
	It("leaves explicit Elemental 2 and raw seed images as they were", func() {
		seedImg := &elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{BaseImage: "http://localhost/e2.iso", Installer: elementalv1.InstallerElemental2}}
		Expect(validateElemental3(seedImg)).To(Succeed())
		pod := fillBuildImagePod(seedImg, "builder:latest", corev1.PullNever)
		Expect(pod.Spec.InitContainers[0].Args[0]).To(Equal("curl -Lo /iso/base.iso http://localhost/e2.iso && " +
			"xorriso -indev /iso/base.iso -outdev /iso/$(ELEMENTAL_OUTPUT_NAME) -map /overlay/reg/livecd-cloud-config.yaml /livecd-cloud-config.yaml -map /overlay/iso-config/cloud-config.yaml /iso-config/cloud-config.yaml -boot_image any replay && " +
			"rm -rf /iso/base.iso && cd /iso && sha256sum $(ELEMENTAL_OUTPUT_NAME) > $(ELEMENTAL_OUTPUT_NAME).sha256 && cd ../"))
		Expect(configMapItems(seedImg)).To(HaveLen(3))

		raw := &elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{BaseImage: "registry.example.test/os:1", Type: elementalv1.TypeRaw}}
		Expect(configMapItems(raw)).To(HaveLen(3))
		Expect(fillBuildImagePod(raw, "builder:latest", corev1.PullNever).Spec.InitContainers[0].Args[0]).To(ContainSubstring("build-disk"))
	})

	It("detects the installer from the base ISO when the SeedImage does not say", func() {
		seedImg := &elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{BaseImage: "http://localhost/any.iso"}}
		cmd := isoBuildCommand(seedImg, "/iso/base.iso")
		Expect(cmd).To(HavePrefix("if " + elemental3Detect("/iso/base.iso") + "; then "))
		Expect(cmd).To(ContainSubstring(elemental3XorrisoCommand("/iso/base.iso")))
		Expect(cmd).To(ContainSubstring("; else " + elemental2XorrisoCommand("/iso/base.iso") + "; fi"))
		Expect(configMapItems(seedImg)).To(HaveLen(4))
	})

	It("has a live script that the shell accepts", func() {
		dir := GinkgoT().TempDir()
		script := filepath.Join(dir, "setup.sh")
		Expect(os.WriteFile(script, []byte(elemental3LiveSetup), 0755)).To(Succeed())
		out, err := exec.Command("sh", "-n", script).CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(out))
		Expect(elemental3LiveSetup).To(HavePrefix("#!/bin/sh\n"))
		Expect(strings.Count(elemental3LiveSetup, "<< EOF")).To(Equal(strings.Count(elemental3LiveSetup, "\nEOF\n")))
		Expect(elemental3LiveSetup).ToNot(ContainSubstring("autologin"), "no root shell on the console of a registration medium")
	})
})

// The live script run under a test root (ELEMENTAL_TEST_ROOT) with a fake systemctl: on the seed medium it
// installs through the registration; in the recovery system of an installed machine (the installer keeps the
// medium there) it installs nothing and resets only on the operator's request.
var _ = Describe("Elemental 3 live script", Label("elemental3"), func() {
	var root, fakeBin, systemctlLog string

	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		root = filepath.Join(dir, "root")
		fakeBin = filepath.Join(dir, "fakebin")
		systemctlLog = filepath.Join(dir, "systemctl.log")
		for _, d := range []string{"run/initramfs/live/elemental", "proc", "etc/systemd/system"} {
			Expect(os.MkdirAll(filepath.Join(root, d), 0755)).To(Succeed())
		}
		Expect(os.WriteFile(filepath.Join(root, "run/initramfs/live/elemental/elemental-register"), []byte("#!/bin/sh\n"), 0644)).To(Succeed())
		Expect(os.MkdirAll(fakeBin, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fakeBin, "systemctl"), []byte("#!/bin/sh\necho \"$*\" >> "+systemctlLog+"\n"), 0755)).To(Succeed())
	})

	run := func(cmdline string) {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(root, "proc/cmdline"), []byte(cmdline+"\n"), 0644)).To(Succeed())
		script := filepath.Join(filepath.Dir(root), "setup.sh")
		Expect(os.WriteFile(script, []byte(elemental3LiveSetup), 0755)).To(Succeed())
		cmd := exec.Command("sh", script)
		cmd.Env = append(os.Environ(), "ELEMENTAL_TEST_ROOT="+root, "PATH="+fakeBin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(out))
		info, err := os.Stat(filepath.Join(root, "usr/local/bin/elemental-register"))
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0755)))
		link, err := os.Readlink(filepath.Join(root, "run/extensions"))
		Expect(err).ToNot(HaveOccurred())
		Expect(link).To(Equal("/run/initramfs/live/extensions"))
	}

	read := func(path string) string {
		GinkgoHelper()
		data, err := os.ReadFile(filepath.Join(root, path))
		Expect(err).ToNot(HaveOccurred(), path)
		return string(data)
	}

	It("installs through the registration on the seed medium", func() {
		run("BOOT_IMAGE=/boot/kernel root=live:CDLABEL=INSTALLER rd.live.image")
		unit := read("etc/systemd/system/" + elemental3InstallUnit)
		Expect(unit).To(ContainSubstring("\nExecStart=/usr/local/bin/elemental-register --debug --install --installer elemental3 --config-path /run/initramfs/live/elemental/registration.yaml\n"))
		Expect(unit).To(ContainSubstring("OnSuccess=reboot.target"))
		Expect(unit).To(ContainSubstring("ConditionPathExists=/run/initramfs/live/elemental/registration.yaml"))
		Expect(unit).ToNot(ContainSubstring("ExecCondition"))
		Expect(unit).ToNot(MatchRegexp(`(?m)^Exec[A-Za-z]*=/run/`),
			"a program under /run is var_run_t: its unit runs as init_t and may not read the medium (SELinux, L85)")
		Expect(unit).To(ContainSubstring("\nExecStartPre=-/usr/sbin/restorecon /usr/local/bin/elemental-register\nExecStart=/usr/local/bin/elemental-register "),
			"the client is labelled bin_t before it starts: tmpfs_t (the live overlay) runs as init_t too (SELinux, L85)")
		Expect(read("etc/systemd/system/getty@tty1.service.d/override.conf")).To(ContainSubstring("--unit " + elemental3InstallUnit))
		Expect(filepath.Join(root, "etc/systemd/system", elemental3ResetUnit)).ToNot(BeAnExistingFile())
		Expect(filepath.Join(root, "usr/local/bin/elemental-reset-request")).ToNot(BeAnExistingFile())
		log, _ := os.ReadFile(systemctlLog)
		Expect(string(log)).To(Equal("mask elemental-autoinstall.service\nenable " + elemental3InstallUnit + "\n"))
	})

	It("installs nothing in the recovery system and resets only on the operator's request", func() {
		run("BOOT_IMAGE=/LiveOS/kernel root=live:LABEL=RECOVERY rd.live.image elm.recovery console=ttyS0")
		Expect(filepath.Join(root, "etc/systemd/system", elemental3InstallUnit)).ToNot(BeAnExistingFile(),
			"installing from the recovery system fails on the busy disk and would retry for ever")
		unit := read("etc/systemd/system/" + elemental3ResetUnit)
		Expect(unit).To(ContainSubstring("\nExecStart=/usr/local/bin/elemental-register --debug --reset --installer elemental3 --config-path /run/initramfs/live/elemental/registration.yaml\n"))
		Expect(unit).To(ContainSubstring("\nExecCondition=/bin/sh /usr/local/bin/elemental-reset-request check\n"))
		Expect(unit).To(ContainSubstring("\nExecStartPost=/bin/sh /usr/local/bin/elemental-reset-request clear\nExecStartPost=/usr/bin/systemctl --no-block reboot\n"),
			"the reboot follows a reset that ran, after the request is cleared")
		Expect(unit).ToNot(MatchRegexp(`(?m)^Exec[A-Za-z]*=/run/`))
		Expect(unit).To(ContainSubstring("\nExecStartPre=-/usr/sbin/restorecon /usr/local/bin/elemental-register\nExecStart=/usr/local/bin/elemental-register "))
		Expect(unit).ToNot(ContainSubstring("OnSuccess="),
			"systemd triggers OnSuccess= also when ExecCondition= skips the unit: a recovery boot by hand would reboot at once (L87)")
		Expect(read("etc/systemd/system/getty@tty1.service.d/override.conf")).To(ContainSubstring("--unit " + elemental3ResetUnit))
		log, _ := os.ReadFile(systemctlLog)
		Expect(string(log)).To(Equal("mask elemental-autoinstall.service\nenable "+elemental3OnceUnit+"\nenable "+elemental3ResetUnit+"\n"),
			"the tool's own reset (elemental-autoinstall) stays masked as well")
		Expect(unit).To(ContainSubstring("\nAfter=network-online.target " + elemental3OnceUnit + "\n"))
		once := read("etc/systemd/system/" + elemental3OnceUnit)
		Expect(once).To(ContainSubstring("\nExecStart=/bin/sh /usr/local/bin/elemental-reset-request once\n"))
		Expect(once).To(ContainSubstring("\nBefore=" + elemental3ResetUnit + "\n"))
		Expect(once).To(ContainSubstring("\nWantedBy=multi-user.target\n"))

		// The request helper, with fake blkid, mount and umount, and the EFI partition as a directory.
		helper := filepath.Join(root, "usr/local/bin/elemental-reset-request")
		info, err := os.Stat(helper)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0755)))
		esp := filepath.Join(filepath.Dir(root), "esp")
		mountLog := filepath.Join(filepath.Dir(root), "mount.log")
		label := filepath.Join(filepath.Dir(root), "label")
		Expect(os.WriteFile(filepath.Join(fakeBin, "blkid"), []byte("#!/bin/sh\n[ \"$*\" = \"-L "+elemental3EfiLabel+"\" ] && cat "+label+"\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fakeBin, "mount"), []byte("#!/bin/sh\necho \"mount $*\" >> "+mountLog+"\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(fakeBin, "umount"), []byte("#!/bin/sh\necho \"umount $*\" >> "+mountLog+"\n"), 0755)).To(Succeed())
		helperRun := func(arg string) error {
			cmd := exec.Command("sh", helper, arg)
			cmd.Env = append(os.Environ(), "ELEMENTAL_ESP_MOUNT="+esp, "PATH="+fakeBin+":"+os.Getenv("PATH"))
			return cmd.Run()
		}

		Expect(helperRun("check")).ToNot(Succeed(), "no EFI partition: no request")
		Expect(os.WriteFile(label, []byte("/dev/vda1\n"), 0644)).To(Succeed())
		Expect(helperRun("check")).ToNot(Succeed(), "no request on the EFI partition: a manual recovery boot")
		request := filepath.Join(esp, elemental3ResetRequest)
		Expect(os.MkdirAll(filepath.Dir(request), 0755)).To(Succeed())
		Expect(os.WriteFile(request, []byte("2026-12-28 00:00:00"), 0600)).To(Succeed())
		Expect(helperRun("check")).To(Succeed())
		Expect(request).To(BeAnExistingFile(), "check does not consume the request: a failed reset is retried")
		Expect(helperRun("clear")).To(Succeed())
		Expect(request).ToNot(BeAnExistingFile())
		Expect(helperRun("check")).ToNot(Succeed())
		log, _ = os.ReadFile(mountLog)
		Expect(string(log)).To(Equal(strings.Join([]string{
			"mount -o ro /dev/vda1 " + esp, "umount " + esp,
			"mount -o ro /dev/vda1 " + esp, "umount " + esp,
			"mount -o rw /dev/vda1 " + esp, "umount " + esp,
			"mount -o ro /dev/vda1 " + esp, "umount " + esp, ""}, "\n")))

		// once (L85 D7): next_entry=recovery, which the reset plan set for one boot, is removed from the environment
		// block on the EFI partition, the one the boot loader reads it from; anything else stays.
		env := filepath.Join(esp, "grubenv")
		editenvLog := filepath.Join(filepath.Dir(root), "editenv.log")
		Expect(os.WriteFile(filepath.Join(fakeBin, "grub2-editenv"), []byte("#!/bin/sh\necho \"$*\" >> "+editenvLog+"\n"+
			"case \"$2\" in list) cat \"$1\" ;; unset) grep -v \"^$3=\" \"$1\" > \"$1.new\"; mv \"$1.new\" \"$1\" ;; esac\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(env, []byte("entries=active 1 recovery\nnext_entry=recovery\n"), 0644)).To(Succeed())
		Expect(os.Remove(mountLog)).To(Succeed())
		Expect(helperRun("once")).To(Succeed())
		data, err := os.ReadFile(env)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("entries=active 1 recovery\n"))
		log, _ = os.ReadFile(mountLog)
		Expect(string(log)).To(Equal("mount -o rw /dev/vda1 " + esp + "\numount " + esp + "\n"))
		// Another chosen entry, or none, is left alone.
		Expect(os.WriteFile(env, []byte("entries=active 1 recovery\nnext_entry=active\n"), 0644)).To(Succeed())
		Expect(helperRun("once")).To(Succeed())
		data, _ = os.ReadFile(env)
		Expect(string(data)).To(Equal("entries=active 1 recovery\nnext_entry=active\n"))
		log, _ = os.ReadFile(editenvLog)
		Expect(string(log)).To(Equal(env + " list\n" + env + " unset next_entry\n" + env + " list\n"))
	})
})

var _ = Describe("Elemental 3 seed image build step", Label("elemental3"), func() {
	var dir, overlay, register, agent, e3iso, e2iso string

	BeforeEach(func() {
		if _, err := exec.LookPath("xorriso"); err != nil {
			Skip("xorriso is not installed")
		}
		dir = GinkgoT().TempDir()
		write := func(path, content string, mode os.FileMode) {
			Expect(os.MkdirAll(filepath.Dir(path), 0755)).To(Succeed())
			Expect(os.WriteFile(path, []byte(content), mode)).To(Succeed())
		}
		write(filepath.Join(dir, "e3", "Install", "install.yaml"), "configScript: /run/initramfs/live/Install/setup.sh\n", 0644)
		write(filepath.Join(dir, "e3", "LiveOS", "setup.sh"), "#!/bin/bash\n# default auto-installer\n", 0755)
		write(filepath.Join(dir, "e3", "LiveOS", "squashfs.img"), "not a squashfs", 0644)
		write(filepath.Join(dir, "e2", "LiveOS", "squashfs.img"), "not a squashfs", 0644)
		write(filepath.Join(dir, "e2", "iso-config", "README"), "e2", 0644)
		overlay = filepath.Join(dir, "overlay")
		write(filepath.Join(overlay, "reg", "livecd-cloud-config.yaml"), "elemental:\n  registration:\n    url: https://rancher.example.test/elemental/registration/x\n", 0644)
		write(filepath.Join(overlay, "iso-config", "cloud-config.yaml"), "#cloud-config\n", 0644)
		write(filepath.Join(overlay, elemental3SetupMountPath), elemental3LiveSetup, 0755)
		register = filepath.Join(dir, "elemental-register")
		write(register, "#!/bin/sh\necho fake register\n", 0755)
		agent = filepath.Join(dir, "elemental-system-agent")
		write(agent, "#!/bin/sh\necho fake agent\n", 0755)
		e3iso, e2iso = filepath.Join(dir, "e3.iso"), filepath.Join(dir, "e2.iso")
		for iso, src := range map[string]string{e3iso: "e3", e2iso: "e2"} {
			out, err := exec.Command("xorriso", "-outdev", iso, "-map", filepath.Join(dir, src), "/").CombinedOutput()
			Expect(err).ToNot(HaveOccurred(), string(out))
		}
	})

	// build runs the build step as the pod would, with the pod's paths pointed at the test directory, and returns the
	// files of the resulting ISO.
	build := func(seedImg *elementalv1.SeedImage, base string) string {
		out := filepath.Join(dir, "out.iso")
		_ = os.Remove(out)
		cmd := isoBuildCommand(seedImg, base)
		cmd = strings.ReplaceAll(cmd, "/iso/$(ELEMENTAL_OUTPUT_NAME)", out)
		cmd = strings.ReplaceAll(cmd, "/overlay/", overlay+"/")
		cmd = strings.ReplaceAll(cmd, elemental3RegisterInBuilder, register)
		cmd = strings.ReplaceAll(cmd, elemental3AgentInBuilder, agent)
		log, err := exec.Command("bash", "-c", cmd).CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(log))
		extracted := filepath.Join(dir, "extracted")
		Expect(os.RemoveAll(extracted)).To(Succeed())
		log, err = exec.Command("xorriso", "-osirrox", "on", "-indev", out, "-extract", "/", extracted).CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(log))
		return extracted
	}

	expectElemental3 := func(root string) {
		reg, err := os.ReadFile(filepath.Join(root, "elemental", "registration.yaml"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(reg)).To(ContainSubstring("registration/x"))
		setup, err := os.ReadFile(filepath.Join(root, "LiveOS", "setup.sh"))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(setup)).To(Equal(elemental3LiveSetup), "the medium's default auto-installer is replaced")
		for _, f := range []string{"LiveOS/setup.sh", "elemental/elemental-register", "elemental/elemental-system-agent"} {
			info, err := os.Stat(filepath.Join(root, f))
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().Perm()&0111).ToNot(BeZero(), "%s stays executable", f)
		}
		Expect(filepath.Join(root, "Install", "install.yaml")).To(BeAnExistingFile())
		Expect(filepath.Join(root, "livecd-cloud-config.yaml")).ToNot(BeAnExistingFile())
	}

	It("adds the Elemental 3 files when asked to", func() {
		expectElemental3(build(&elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{Installer: elementalv1.InstallerElemental3}}, e3iso))
	})

	It("detects an Elemental 3 installer ISO", func() {
		expectElemental3(build(&elementalv1.SeedImage{}, e3iso))
	})

	It("builds without the system agent when the builder image has none", func() {
		agent = filepath.Join(dir, "missing-agent")
		root := build(&elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{Installer: elementalv1.InstallerElemental3}}, e3iso)
		Expect(filepath.Join(root, "elemental", "elemental-register")).To(BeAnExistingFile())
		Expect(filepath.Join(root, "elemental", "elemental-system-agent")).ToNot(BeAnExistingFile())
	})

	It("detects with only xorriso and the shell, as in the builder image (no grep)", func() {
		xorriso, err := exec.LookPath("xorriso")
		Expect(err).ToNot(HaveOccurred())
		bash, err := exec.LookPath("bash")
		Expect(err).ToNot(HaveOccurred())
		onlyXorriso := filepath.Join(dir, "only-xorriso")
		Expect(os.MkdirAll(onlyXorriso, 0755)).To(Succeed())
		Expect(os.Symlink(xorriso, filepath.Join(onlyXorriso, "xorriso"))).To(Succeed())
		detect := func(iso string) string {
			cmd := exec.Command(bash, "-c", "if "+elemental3Detect(iso)+"; then echo elemental3; else echo elemental2; fi")
			cmd.Env = []string{"PATH=" + onlyXorriso}
			out, err := cmd.CombinedOutput()
			Expect(err).ToNot(HaveOccurred(), string(out))
			return string(out)
		}
		Expect(detect(e3iso)).To(Equal("elemental3\n"))
		Expect(detect(e2iso)).To(Equal("elemental2\n"))
		Expect(detect(filepath.Join(dir, "missing.iso"))).To(Equal("elemental2\n"))
	})

	It("builds an Elemental 2 ISO as before when it detects one", func() {
		root := build(&elementalv1.SeedImage{}, e2iso)
		Expect(filepath.Join(root, "livecd-cloud-config.yaml")).To(BeAnExistingFile())
		Expect(filepath.Join(root, "iso-config", "cloud-config.yaml")).To(BeAnExistingFile())
		Expect(filepath.Join(root, "elemental")).ToNot(BeAnExistingFile())
		Expect(filepath.Join(root, "LiveOS", "setup.sh")).ToNot(BeAnExistingFile())
	})
})

var _ client.Object = (*elementalv1.SeedImage)(nil)
