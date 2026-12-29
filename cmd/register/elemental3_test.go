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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"github.com/twpayne/go-vfs"
	"github.com/twpayne/go-vfs/vfst"
	"go.uber.org/mock/gomock"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/install"
	imocks "github.com/rancher/elemental-operator/pkg/install/mocks"
	"github.com/rancher/elemental-operator/pkg/register"
	rmocks "github.com/rancher/elemental-operator/pkg/register/mocks"
)

// newCommand builds the command with one client and the Elemental 2 installer, as the tests written before
// --installer expect.
func newCommand(fs vfs.FS, client register.Client, stateHandler register.StateHandler, installer install.Installer) *cobra.Command {
	return newCommandWith(fs, func(string) register.Client { return client }, stateHandler,
		map[string]install.Installer{installerElemental2: installer})
}

var _ = Describe("elemental-register --installer elemental3", Label("registration", "cli", "elemental3"), func() {
	var fs vfs.FS
	var cmd *cobra.Command
	var client *rmocks.MockClient
	var e2, e3 *imocks.MockInstaller
	var stateHandler *rmocks.MockStateHandler
	var clientFor []string

	BeforeEach(func() {
		var fsCleanup func()
		var err error
		fs, fsCleanup, err = vfst.NewTestFS(map[string]interface{}{})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(fsCleanup)
		mockCtrl := gomock.NewController(GinkgoT())
		client = rmocks.NewMockClient(mockCtrl)
		e2 = imocks.NewMockInstaller(mockCtrl)
		e3 = imocks.NewMockInstaller(mockCtrl)
		stateHandler = rmocks.NewMockStateHandler(mockCtrl)
		clientFor = nil
		newClient := func(name string) register.Client {
			clientFor = append(clientFor, name)
			return client
		}
		cmd = newCommandWith(fs, newClient, stateHandler, map[string]install.Installer{
			installerElemental2: e2,
			installerElemental3: e3,
		})
	})

	It("installs with the Elemental 3 installer from the seed medium's registration", func() {
		marshalIntoFile(fs, baseConfigFixture, defaultElemental3LiveConfigPath)
		state := register.State{}
		stateHandler.EXPECT().Init(defaultElemental3LiveStatePath).Return(nil)
		stateHandler.EXPECT().Load().Return(state, nil)
		stateHandler.EXPECT().Save(state).Return(nil)
		client.EXPECT().
			Register(baseConfigFixture.Elemental.Registration, []byte(baseConfigFixture.Elemental.Registration.CACert), &state).
			Return(marshalToBytes(alternateConfigFixture), nil)
		e3.EXPECT().InstallElemental(alternateConfigFixture, state, elementalv1.NetworkConfig{}).Return(nil)

		cmd.SetArgs([]string{"--install", "--installer", "elemental3"})
		Expect(cmd.Execute()).To(Succeed())
		Expect(clientFor).To(Equal([]string{installerElemental3}))
	})

	It("updates the registration of an installed Elemental 3 system from /var", func() {
		marshalIntoFile(fs, baseConfigFixture, install.Elemental3RegistrationConfig)
		stateHandler.EXPECT().Init(install.Elemental3RegistrationState).Return(nil)
		stateHandler.EXPECT().Load().Return(stateFixture, nil)
		stateHandler.EXPECT().Save(stateFixture).Return(nil)
		client.EXPECT().
			Register(baseConfigFixture.Elemental.Registration, []byte(baseConfigFixture.Elemental.Registration.CACert), &stateFixture).
			Return(marshalToBytes(baseConfigFixture), nil)

		cmd.SetArgs([]string{"--installer", "elemental3"})
		Expect(cmd.Execute()).To(Succeed())
	})

	It("resets from the recovery system: registers again with an empty state, then resets with the Elemental 3 installer", func() {
		marshalIntoFile(fs, baseConfigFixture, defaultElemental3LiveConfigPath)
		empty := register.State{}
		stateHandler.EXPECT().Init(defaultElemental3LiveStatePath).Return(nil)
		// No Load: a reset registers as a new machine, as an Elemental 2 reset does (the TPM identity is kept).
		stateHandler.EXPECT().Save(empty).Return(nil)
		client.EXPECT().
			Register(baseConfigFixture.Elemental.Registration, []byte(baseConfigFixture.Elemental.Registration.CACert), &empty).
			Return(marshalToBytes(alternateConfigFixture), nil)
		e3.EXPECT().ResetElemental(alternateConfigFixture, empty, elementalv1.NetworkConfig{}).Return(nil)

		cmd.SetArgs([]string{"--reset", "--installer", "elemental3"})
		Expect(cmd.Execute()).To(Succeed())
		Expect(clientFor).To(Equal([]string{installerElemental3}))
	})

	It("keeps paths that are given", func() {
		marshalIntoFile(fs, baseConfigFixture, "/custom/reg.yaml")
		state := register.State{}
		stateHandler.EXPECT().Init("/custom/state.yaml").Return(nil)
		stateHandler.EXPECT().Load().Return(state, nil)
		stateHandler.EXPECT().Save(state).Return(nil)
		client.EXPECT().Register(gomock.Any(), gomock.Any(), gomock.Any()).Return(marshalToBytes(baseConfigFixture), nil)
		e3.EXPECT().InstallElemental(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		cmd.SetArgs([]string{"--install", "--installer", "elemental3", "--config-path", "/custom/reg.yaml", "--state-path", "/custom/state.yaml"})
		Expect(cmd.Execute()).To(Succeed())
	})

	It("keeps Elemental 2 the default, with the Elemental 2 installer and paths", func() {
		marshalIntoFile(fs, baseConfigFixture, defaultLiveConfigPath)
		state := register.State{}
		stateHandler.EXPECT().Init(defaultLiveStatePath).Return(nil)
		stateHandler.EXPECT().Load().Return(state, nil)
		stateHandler.EXPECT().Save(state).Return(nil)
		client.EXPECT().Register(gomock.Any(), gomock.Any(), gomock.Any()).Return(marshalToBytes(baseConfigFixture), nil)
		e2.EXPECT().InstallElemental(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

		cmd.SetArgs([]string{"--install"})
		Expect(cmd.Execute()).To(Succeed())
		Expect(clientFor).To(Equal([]string{installerElemental2}))
	})

	It("refuses what Elemental 3 does not support, before registering", func() {
		for _, args := range [][]string{
			{"--installer", "elemental3", "--no-toolkit"},
			{"--installer", "elemental3", "--reset-network"},
			{"--installer", "elemental3", "--reset", "--install"},
			{"--installer", "elemental4"},
		} {
			cmd = newCommandWith(fs, func(string) register.Client { return client }, stateHandler,
				map[string]install.Installer{installerElemental2: e2, installerElemental3: e3})
			cmd.SetArgs(args)
			Expect(cmd.Execute()).ToNot(Succeed(), "%v", args)
		}
	})
})
