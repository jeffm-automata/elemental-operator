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
	It("leaves Elemental 2 seed images as they were", func() {
		seedImg := &elementalv1.SeedImage{Spec: elementalv1.SeedImageSpec{BaseImage: "http://localhost/e2.iso"}}
		Expect(validateElemental3(seedImg)).To(Succeed())
		pod := fillBuildImagePod(seedImg, "builder:latest", corev1.PullNever)
		Expect(pod.Spec.InitContainers[0].Args[0]).To(ContainSubstring(
			"-map /overlay/reg/livecd-cloud-config.yaml /livecd-cloud-config.yaml -map /overlay/iso-config/cloud-config.yaml /iso-config/cloud-config.yaml"))
		Expect(configMapItems(seedImg)).To(HaveLen(3))
	})

	It("has a live script that the shell accepts and that installs through the registration", func() {
		dir := GinkgoT().TempDir()
		script := filepath.Join(dir, "setup.sh")
		Expect(os.WriteFile(script, []byte(elemental3LiveSetup), 0755)).To(Succeed())
		out, err := exec.Command("sh", "-n", script).CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(out))

		Expect(elemental3LiveSetup).To(HavePrefix("#!/bin/sh\n"))
		Expect(elemental3LiveSetup).To(ContainSubstring(
			"ExecStart=/run/elemental/bin/elemental-register --debug --install --installer elemental3 --config-path $live/elemental/registration.yaml"))
		Expect(elemental3LiveSetup).To(ContainSubstring("systemctl mask elemental-autoinstall.service"))
		Expect(elemental3LiveSetup).To(ContainSubstring("systemctl enable " + elemental3InstallUnit))
		Expect(elemental3LiveSetup).To(ContainSubstring("OnSuccess=reboot.target"))
		Expect(strings.Count(elemental3LiveSetup, "<< EOF")).To(Equal(strings.Count(elemental3LiveSetup, "\nEOF\n")))
		Expect(elemental3LiveSetup).ToNot(ContainSubstring("autologin"), "no root shell on the console of a registration medium")
	})
})

var _ client.Object = (*elementalv1.SeedImage)(nil)
