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

package tpm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"gotest.tools/v3/assert"
)

// TestAttestationChannelReadsWholeMessages sends JSON messages longer than the reads of a JSON decoder (which
// starts with a small buffer) and checks that every message is read whole, one after the other. Reading each
// chunk from a new websocket message made the TPM challenge hang until the registration deadline.
func TestAttestationChannelReadsWholeMessages(t *testing.T) {
	type msg struct {
		Seq  int    `json:"seq"`
		Data string `json:"data"`
	}
	sent := []msg{{1, strings.Repeat("a", 2000)}, {2, strings.Repeat("b", 30)}, {3, strings.Repeat("c", 5000)}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for _, m := range sent {
			data, _ := json.Marshal(m)
			if err := c.WriteMessage(websocket.BinaryMessage, data); err != nil {
				return
			}
		}
		_, _, _ = c.ReadMessage()
	}))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	assert.NilError(t, err)
	defer conn.Close()

	ch := &AttestationChannel{conn: conn}
	for _, want := range sent {
		got := msg{}
		assert.NilError(t, json.NewDecoder(&smallReads{ch}).Decode(&got))
		assert.DeepEqual(t, got, want)
	}
}

// smallReads reads at most 64 bytes at a time, as a JSON decoder does at first.
type smallReads struct{ r *AttestationChannel }

func (s *smallReads) Read(p []byte) (int, error) {
	if len(p) > 64 {
		p = p[:64]
	}
	return s.r.Read(p)
}
