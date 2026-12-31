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

package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"gotest.tools/v3/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/install"
	"github.com/rancher/elemental-operator/pkg/register"
	managementv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
)

// TestElemental3RegistrationEndToEnd registers an Elemental 3 machine (the operator's own client, as
// elemental-register --installer elemental3 runs it, with TPM authentication on an emulated TPM) against the
// operator's unchanged registration server and an unchanged MachineRegistration, and checks the MachineInventory it
// gets and the configuration the installer receives. A second registration with the same TPM identity and no
// state (a reinstall, or the migration of an Elemental 2 node by reset) must find the same MachineInventory.
func TestElemental3RegistrationEndToEnd(t *testing.T) {
	const (
		namespace  = "fleet-default"
		regToken   = "e3-registration-token"
		agentToken = "e3-fake-service-account-token"
	)
	scheme := runtime.NewScheme()
	assert.NilError(t, elementalv1.AddToScheme(scheme))
	assert.NilError(t, clientgoscheme.AddToScheme(scheme))
	assert.NilError(t, managementv3.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mustCreate := func(obj client.Object) {
		t.Helper()
		assert.NilError(t, cl.Create(ctx, obj))
	}
	mustCreate(&elementalv1.MachineRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "e3-edge", Namespace: namespace},
		Spec: elementalv1.MachineRegistrationSpec{
			MachineName:            "e3-${Random/Hex/6}",
			MachineInventoryLabels: map[string]string{"site": "lab-a"},
			Config: elementalv1.Config{Elemental: elementalv1.Elemental{
				Install: elementalv1.Install{Device: "/dev/vda"},
			}},
		},
		Status: elementalv1.MachineRegistrationStatus{
			ServiceAccountRef: &v1.ObjectReference{Name: "e3-edge", Namespace: namespace},
			RegistrationURL:   "https://rancher.example.test/elemental/registration/" + regToken,
			RegistrationToken: regToken,
			Conditions:        []metav1.Condition{{Type: "Ready", Status: "True"}},
		},
	})
	mustCreate(&v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "e3-edge", Namespace: namespace}})
	mustCreate(&v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "e3-edge" + elementalv1.SASecretSuffix, Namespace: namespace},
		Type:       v1.SecretTypeServiceAccountToken,
		Data:       map[string][]byte{"token": []byte(agentToken)},
	})
	mustCreate(&managementv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "server-url"}, Value: "https://rancher.example.test"})
	mustCreate(&managementv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "cacerts"}, Value: "cacerts"})

	// The MachineInventory controller marks the network configuration ready; it does not run here.
	go func() {
		for ctx.Err() == nil {
			list := &elementalv1.MachineInventoryList{}
			if cl.List(ctx, list) == nil {
				for i := range list.Items {
					m := &list.Items[i]
					if len(m.Status.Conditions) == 0 {
						m.Status.Conditions = []metav1.Condition{{Type: elementalv1.NetworkConfigReady, Status: metav1.ConditionTrue,
							Reason: "Test", LastTransitionTime: metav1.Now()}}
						_ = cl.Update(ctx, m)
					}
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()

	wsServer := httptest.NewServer(New(ctx, cl))
	defer wsServer.Close()

	reg := elementalv1.Registration{
		URL:             wsServer.URL + "/elemental/registration/" + regToken,
		Auth:            "tpm",
		EmulateTPM:      true,
		EmulatedTPMSeed: 424242,
		NoSMBIOS:        true,
	}
	e3Client := register.NewClient(register.WithAnnotations(map[string]string{"installer": "elemental3"}))

	state := register.State{}
	data, err := e3Client.Register(reg, nil, &state)
	assert.NilError(t, err)
	assert.Assert(t, state.IsUpdatable())

	list := &elementalv1.MachineInventoryList{}
	assert.NilError(t, cl.List(ctx, list))
	assert.Equal(t, len(list.Items), 1)
	inv := list.Items[0]
	assert.Equal(t, inv.Namespace, namespace)
	assert.Assert(t, inv.Spec.TPMHash != "")
	assert.Assert(t, len(inv.Name) == len("e3-")+6, "name from the registration's template: %s", inv.Name)
	assert.Equal(t, inv.Labels["site"], "lab-a")
	assert.Equal(t, inv.Annotations["elemental.cattle.io/installer"], "elemental3")
	assert.Equal(t, inv.Annotations["elemental.cattle.io/auth"], "emulated-tpm")

	conf := elementalv1.Config{}
	assert.NilError(t, yaml.Unmarshal(data, &conf))
	assert.Equal(t, conf.Elemental.Install.Device, "/dev/vda")
	assert.Equal(t, conf.Elemental.SystemAgent.Token, agentToken)
	assert.Equal(t, conf.Elemental.SystemAgent.SecretName, inv.Name)
	assert.Equal(t, conf.Elemental.SystemAgent.SecretNamespace, namespace)
	assert.Equal(t, conf.Elemental.Registration.URL, "https://rancher.example.test/elemental/registration/"+regToken)
	assert.Equal(t, len(install.Elemental3UnsupportedSettings(conf, elementalv1.NetworkConfig{})), 0,
		"a plain registration has nothing Elemental 3 would ignore")

	// The real API server sets the creation time; the fake client does not. The server tells a known machine by it.
	inv.CreationTimestamp = metav1.Now()
	inv.Labels["site"] = "lab-a"
	inv.Labels["role"] = "worker"
	assert.NilError(t, cl.Update(ctx, &inv))

	// Same TPM identity, no state: the same MachineInventory, its name and labels kept.
	again := register.State{}
	_, err = e3Client.Register(reg, nil, &again)
	assert.NilError(t, err)
	list = &elementalv1.MachineInventoryList{}
	assert.NilError(t, cl.List(ctx, list))
	assert.Equal(t, len(list.Items), 1)
	assert.Equal(t, list.Items[0].Name, inv.Name)
	assert.Equal(t, list.Items[0].Spec.TPMHash, inv.Spec.TPMHash)
	assert.Equal(t, list.Items[0].Labels["role"], "worker")

	// Another TPM identity is another machine.
	other := reg
	other.EmulatedTPMSeed = 777
	_, err = e3Client.Register(other, nil, &register.State{})
	assert.NilError(t, err)
	list = &elementalv1.MachineInventoryList{}
	assert.NilError(t, cl.List(ctx, list))
	assert.Equal(t, len(list.Items), 2)
}

// newElemental3TestServer serves the given MachineRegistration as TestElemental3RegistrationEndToEnd does, and
// returns the fake API client and the registration URL.
func newElemental3TestServer(t *testing.T, ctx context.Context, spec elementalv1.MachineRegistrationSpec) (client.Client, string) {
	t.Helper()
	const (
		namespace = "fleet-default"
		regToken  = "e3-registration-token-2"
	)
	scheme := runtime.NewScheme()
	assert.NilError(t, elementalv1.AddToScheme(scheme))
	assert.NilError(t, clientgoscheme.AddToScheme(scheme))
	assert.NilError(t, managementv3.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, obj := range []client.Object{
		&elementalv1.MachineRegistration{
			ObjectMeta: metav1.ObjectMeta{Name: "e3-edge", Namespace: namespace},
			Spec:       spec,
			Status: elementalv1.MachineRegistrationStatus{
				ServiceAccountRef: &v1.ObjectReference{Name: "e3-edge", Namespace: namespace},
				RegistrationURL:   "https://rancher.example.test/elemental/registration/" + regToken,
				RegistrationToken: regToken,
				Conditions:        []metav1.Condition{{Type: "Ready", Status: "True"}},
			},
		},
		&v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "e3-edge", Namespace: namespace}},
		&v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "e3-edge" + elementalv1.SASecretSuffix, Namespace: namespace},
			Type:       v1.SecretTypeServiceAccountToken,
			Data:       map[string][]byte{"token": []byte("e3-fake-service-account-token")},
		},
		&managementv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "server-url"}, Value: "https://rancher.example.test"},
		&managementv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "cacerts"}, Value: "cacerts"},
	} {
		assert.NilError(t, cl.Create(ctx, obj))
	}
	go func() {
		for ctx.Err() == nil {
			list := &elementalv1.MachineInventoryList{}
			if cl.List(ctx, list) == nil {
				for i := range list.Items {
					m := &list.Items[i]
					if len(m.Status.Conditions) == 0 {
						m.Status.Conditions = []metav1.Condition{{Type: elementalv1.NetworkConfigReady, Status: metav1.ConditionTrue,
							Reason: "Test", LastTransitionTime: metav1.Now()}}
						_ = cl.Update(ctx, m)
					}
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	wsServer := httptest.NewServer(New(ctx, cl))
	t.Cleanup(wsServer.Close)
	return cl, wsServer.URL + "/elemental/registration/" + regToken
}

func onlyInventory(t *testing.T, ctx context.Context, cl client.Client) elementalv1.MachineInventory {
	t.Helper()
	list := &elementalv1.MachineInventoryList{}
	assert.NilError(t, cl.List(ctx, list))
	assert.Equal(t, len(list.Items), 1)
	return list.Items[0]
}

// TestElemental3RegistrationTemplatesAndMigration: the labels and annotations of the registration's templates reach
// the MachineInventory of an Elemental 3 machine; the Elemental 2 settings it ignores are listed on it; an Elemental 2
// machine reinstalled with Elemental 3 (J-MIGRATE-02) keeps its MachineInventory, name and labels and becomes an
// Elemental 3 one; and after the deletion that triggers a reset, the machine registers as a new one with the same
// TPM identity, as an Elemental 2 machine does.
func TestElemental3RegistrationTemplatesAndMigration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cloudConfig := map[string]runtime.RawExtension{"users": {Raw: []byte(`[{"name":"root","passwd":"x"}]`)}}
	cl, url := newElemental3TestServer(t, ctx, elementalv1.MachineRegistrationSpec{
		MachineName:                 "m-${Random/Hex/6}",
		MachineInventoryLabels:      map[string]string{"site": "lab-a", "batch": "b-${Random/Hex/4}"},
		MachineInventoryAnnotations: map[string]string{"owner": "edge-team", "serial": "s-${Random/Hex/8}"},
		Config: elementalv1.Config{
			CloudConfig: cloudConfig,
			Elemental: elementalv1.Elemental{
				// The snapshotter is the CRD default, which the API server writes into every registration: it is not
				// listed as ignored (L85 D4).
				Install: elementalv1.Install{Device: "/dev/vda", ISO: "https://example.test/e2.iso",
					Snapshotter: elementalv1.SnapshotterConfig{Type: "loopdevice", MaxSnaps: 2}},
				Reset: elementalv1.Reset{Enabled: true, ResetPersistent: true, ResetOEM: true, Reboot: true},
			},
		},
	})
	reg := elementalv1.Registration{URL: url, Auth: "tpm", EmulateTPM: true, EmulatedTPMSeed: 515151, NoSMBIOS: true,
		Labels: map[string]string{"rack": "r7"}}
	e2Client := register.NewClient(register.WithAnnotations(map[string]string{"installer": "elemental2"}))
	e3Client := register.NewClient(register.WithAnnotations(map[string]string{"installer": "elemental3"}))

	// An Elemental 2 machine: nothing is listed as ignored.
	_, err := e2Client.Register(reg, nil, &register.State{})
	assert.NilError(t, err)
	e2inv := onlyInventory(t, ctx, cl)
	assert.Equal(t, e2inv.Annotations["elemental.cattle.io/installer"], "elemental2")
	_, listed := e2inv.Annotations["elemental.cattle.io/ignored-settings"]
	assert.Assert(t, !listed)
	assert.Equal(t, e2inv.Annotations[elementalv1.MachineInventoryResettableAnnotation], "true")
	assert.Equal(t, e2inv.Labels["site"], "lab-a")
	assert.Equal(t, e2inv.Labels["elemental.cattle.io/rack"], "r7", "client-side labels, with the label prefix")
	assert.Assert(t, len(e2inv.Labels["batch"]) == len("b-")+4, "templated label: %q", e2inv.Labels["batch"])
	assert.Equal(t, e2inv.Annotations["owner"], "edge-team")
	assert.Assert(t, len(e2inv.Annotations["serial"]) == len("s-")+8, "templated annotation: %q", e2inv.Annotations["serial"])

	e2inv.CreationTimestamp = metav1.Now()
	e2inv.Labels["role"] = "worker"
	assert.NilError(t, cl.Update(ctx, &e2inv))

	// The same machine reinstalled with Elemental 3 (reset into the Elemental 3 installer): empty state, same TPM.
	data, err := e3Client.Register(reg, nil, &register.State{})
	assert.NilError(t, err)
	e3inv := onlyInventory(t, ctx, cl)
	assert.Equal(t, e3inv.Name, e2inv.Name, "the name, and so the hostname, is kept")
	assert.Equal(t, e3inv.Spec.TPMHash, e2inv.Spec.TPMHash)
	assert.Equal(t, e3inv.Labels["role"], "worker", "labels added in between are kept")
	assert.Equal(t, e3inv.Labels["batch"], e2inv.Labels["batch"], "random templated labels are not rendered again")
	assert.Equal(t, e3inv.Annotations["serial"], e2inv.Annotations["serial"], "random templated annotations are not rendered again")
	assert.Equal(t, e3inv.Annotations["elemental.cattle.io/installer"], "elemental3")
	assert.Equal(t, e3inv.Annotations["elemental.cattle.io/ignored-settings"], "cloud-config, install.iso",
		"what the Elemental 3 machine ignores is listed; reset.enabled applies")
	conf := elementalv1.Config{}
	assert.NilError(t, yaml.Unmarshal(data, &conf))
	assert.Equal(t, conf.Elemental.SystemAgent.SecretName, e3inv.Name, "the hostname rule's input")

	// Back to Elemental 2 (or a registration without such settings): the list goes away.
	_, err = e2Client.Register(reg, nil, &register.State{})
	assert.NilError(t, err)
	_, listed = onlyInventory(t, ctx, cl).Annotations["elemental.cattle.io/ignored-settings"]
	assert.Assert(t, !listed)
	_, err = e3Client.Register(reg, nil, &register.State{})
	assert.NilError(t, err)

	// The deletion of the MachineInventory resets the machine (reset plan, then the recovery system registers with
	// an empty state): a new MachineInventory for the same TPM identity.
	e3inv = onlyInventory(t, ctx, cl)
	assert.NilError(t, cl.Delete(ctx, &e3inv))
	_, err = e3Client.Register(reg, nil, &register.State{})
	assert.NilError(t, err)
	fresh := onlyInventory(t, ctx, cl)
	assert.Equal(t, fresh.Spec.TPMHash, e2inv.Spec.TPMHash)
	assert.Equal(t, fresh.Annotations["elemental.cattle.io/installer"], "elemental3")
	assert.Equal(t, fresh.Annotations[elementalv1.MachineInventoryResettableAnnotation], "true", "a reset machine can be reset again")
	_, hasRole := fresh.Labels["role"]
	assert.Assert(t, !hasRole, "labels set by hand on the deleted MachineInventory are gone, as with Elemental 2")
}
