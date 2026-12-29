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

package register

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	"github.com/gorilla/websocket"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
)

var _ = Describe("machines without a TPM", Label("registration", "elemental3"), func() {
	var saved []string

	BeforeEach(func() {
		saved = TPMDevices
		dir := GinkgoT().TempDir()
		TPMDevices = []string{filepath.Join(dir, "tpmrm0"), filepath.Join(dir, "tpm0")}
		DeferCleanup(func() { TPMDevices = saved })
	})

	It("refuses TPM authentication with a message that says what to do", func() {
		state := &State{}
		_, err := NewClient().Register(elementalv1.Registration{Auth: "tpm", URL: "https://unused.example.test"}, nil, state)
		Expect(err).To(MatchError(ErrNoTPM))
		Expect(err.Error()).To(ContainSubstring("no TPM 2.0 device"))
		Expect(err.Error()).To(ContainSubstring("emulate-tpm: true"))
		Expect(err.Error()).To(ContainSubstring("emulated-tpm-seed: -1"))
		Expect(state.EmulatedTPMSeed).To(BeZero(), "nothing is recorded for a refused machine")
	})

	It("accepts the machine through the registration's emulated-TPM option", func() {
		Expect(checkTPMPresent(elementalv1.Registration{Auth: "tpm", EmulateTPM: true})).To(Succeed())
		state := &State{}
		auth, err := getAuthenticator(elementalv1.Registration{Auth: "tpm", EmulateTPM: true, EmulatedTPMSeed: 7}, state)
		Expect(err).ToNot(HaveOccurred())
		Expect(auth.GetName()).To(Equal("TPM"))
		Expect(state.EmulatedTPM).To(BeTrue())
		Expect(state.EmulatedTPMSeed).To(Equal(int64(7)))
	})

	It("accepts a machine with either TPM device node", func() {
		for _, dev := range TPMDevices {
			Expect(os.WriteFile(dev, nil, 0600)).To(Succeed())
			Expect(checkTPMPresent(elementalv1.Registration{Auth: "tpm"})).To(Succeed())
			Expect(os.Remove(dev)).To(Succeed())
		}
	})

	It("does not ask for a TPM with other authentication methods", func() {
		Expect(checkTPMPresent(elementalv1.Registration{Auth: "mac"})).To(Succeed())
		Expect(checkTPMPresent(elementalv1.Registration{Auth: "sys-uuid"})).To(Succeed())
	})
})

var _ = Describe("client annotations", Label("registration", "elemental3"), func() {
	It("sends the client's extra annotations with the computed ones, which win", func() {
		received := make(chan []byte, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upgrader := websocket.Upgrader{}
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			msgType, data, err := ReadMessage(c)
			if err != nil || msgType != MsgAnnotations {
				return
			}
			received <- data
			_ = WriteMessage(c, MsgReady, nil)
		}))
		DeferCleanup(server.Close)
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(conn.Close)

		c := NewClient(WithAnnotations(map[string]string{"installer": "elemental3", "auth": "spoofed"})).(*client)
		Expect(sendAnnotations(conn, elementalv1.Registration{Auth: "tpm"}, c.annotations)).To(Succeed())

		var data []byte
		Eventually(received).Should(Receive(&data))
		got := map[string]string{}
		Expect(json.Unmarshal(data, &got)).To(Succeed())
		Expect(got).To(HaveKeyWithValue("installer", "elemental3"))
		Expect(got).To(HaveKeyWithValue("auth", "tpm"))
		Expect(got).To(HaveKey("reg-version"))
	})

	It("sends no extra annotation by default", func() {
		Expect(NewClient().(*client).annotations).To(BeEmpty())
	})
})
