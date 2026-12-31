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

package main

import (
	"bytes"
	"flag"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/twpayne/go-vfs/vfst"
	"go.uber.org/mock/gomock"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	imocks "github.com/rancher/elemental-operator/pkg/install/mocks"
	"github.com/rancher/elemental-operator/pkg/register"
	rmocks "github.com/rancher/elemental-operator/pkg/register/mocks"
)

// L85 D5: with --debug (the units of the live, recovery and installed systems pass it) the configuration the
// registration server returns was logged whole, with the system agent token, into the machine's journal.
var _ = Describe("elemental-register --debug", Label("registration", "cli", "secrets"), func() {
	const token = "agent-token-must-not-be-logged-0123456789"
	const password = "cloud-config-password-must-not-be-logged"

	It("logs the fetched configuration without the agent token or the cloud-config", func() {
		fs, cleanup, err := vfst.NewTestFS(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(cleanup)
		mockCtrl := gomock.NewController(GinkgoT())
		client := rmocks.NewMockClient(mockCtrl)
		stateHandler := rmocks.NewMockStateHandler(mockCtrl)
		cmd := newCommand(fs, client, stateHandler, imocks.NewMockInstaller(mockCtrl))

		var logs bytes.Buffer
		klog.LogToStderr(false)
		klog.SetOutput(&logs)
		DeferCleanup(func() {
			klog.Flush()
			klog.SetOutput(GinkgoWriter)
			klog.LogToStderr(true)
			var fl flag.FlagSet
			klog.InitFlags(&fl)
			Expect(fl.Set("v", "0")).To(Succeed())
		})

		marshalIntoFile(fs, baseConfigFixture, defaultConfigPath)
		state := register.State{InitialRegistration: time.Now()}
		stateHandler.EXPECT().Init(defaultStatePath).Return(nil)
		stateHandler.EXPECT().Load().Return(state, nil)
		stateHandler.EXPECT().Save(state).Return(nil)
		returned := baseConfigFixture.DeepCopy()
		returned.Elemental.SystemAgent = elementalv1.SystemAgent{URL: "https://manager.example.test/k8s/clusters/local",
			Token: token, SecretName: "m-1", SecretNamespace: "fleet-default"}
		returned.CloudConfig = map[string]runtime.RawExtension{"users": {Raw: []byte(`[{"name":"root","passwd":"` + password + `"}]`)}}
		client.EXPECT().Register(baseConfigFixture.Elemental.Registration, gomock.Any(), &state).Return(marshalToBytes(returned), nil)

		cmd.SetArgs([]string{"--debug"})
		Expect(cmd.Execute()).To(Succeed())
		klog.Flush()

		Expect(logs.String()).To(ContainSubstring("Fetched configuration from manager cluster"))
		Expect(logs.String()).To(ContainSubstring("secret-name: m-1"), "the rest of the configuration is still logged")
		Expect(logs.String()).ToNot(ContainSubstring(token))
		Expect(logs.String()).ToNot(ContainSubstring(password))
	})

	It("redacts only what is there, and does not log what it cannot parse", func() {
		out := redactedConfig([]byte("elemental:\n  system-agent:\n    url: u\n"))
		conf := map[string]interface{}{}
		Expect(yaml.Unmarshal([]byte(out), &conf)).To(Succeed())
		Expect(conf).To(Equal(map[string]interface{}{"elemental": map[string]interface{}{"system-agent": map[string]interface{}{"url": "u"}}}))
		Expect(redactedConfig([]byte("token: [" + token))).ToNot(ContainSubstring(token))
	})
})
