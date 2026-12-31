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

package dmidecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// What dmidecode -t 1 and -t 3 print on a KVM guest, and the sysfs files the kernel exports for the same tables.
const kvmDmidecode = `# dmidecode 3.6
Handle 0x0100, DMI type 1, 27 bytes
System Information
	Manufacturer: KubeVirt
	Product Name: None
	Version: pc-q35-9.2
	Serial Number: s-123
	UUID: 2b0e9a46-61d1-5e4c-9d5a-7b8e7b3a9c11
	SKU Number: Not Specified
	Family: KubeVirt

Handle 0x0300, DMI type 3, 22 bytes
Chassis Information
	Manufacturer: QEMU
	Type: Other
	Version: pc-q35-9.2
	Serial Number: Not Specified
	Asset Tag: Not Specified
`

var kvmSysfs = map[string]string{
	"sys_vendor": "KubeVirt\n", "product_name": "None\n", "product_version": "pc-q35-9.2\n",
	"product_serial": "s-123\n", "product_uuid": "2b0e9a46-61d1-5e4c-9d5a-7b8e7b3a9c11\n",
	"product_sku": "Not Specified\n", "product_family": "KubeVirt\n",
	"chassis_vendor": "QEMU\n", "chassis_type": "1\n", "chassis_version": "pc-q35-9.2\n",
	"chassis_serial": "Not Specified\n", "chassis_asset_tag": "Not Specified\n",
}

func writeSysfs(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, content := range files {
		assert.NilError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0644))
	}
	return dir
}

// TestSysfsMatchesDmidecode: without dmidecode the same sections and keys come from sysfs, so the registration's
// templates (${System Information/UUID} and the like) render the same (L85 D8).
func TestSysfsMatchesDmidecode(t *testing.T) {
	got, err := decodeSysfs(writeSysfs(t, kvmSysfs))
	assert.NilError(t, err)
	want := dmiOutputToMap(strings.NewReader(kvmDmidecode))
	assert.DeepEqual(t, got, want)
}

func TestSysfsLeavesOutWhatItCannotRead(t *testing.T) {
	files := map[string]string{"sys_vendor": "Acme\n", "chassis_type": "0x97"}
	dir := writeSysfs(t, files)
	got, err := decodeSysfs(dir)
	assert.NilError(t, err)
	assert.DeepEqual(t, got, map[string]interface{}{
		"System Information":  map[string]interface{}{"Manufacturer": "Acme"},
		"Chassis Information": map[string]interface{}{"Type": "0x97"},
	})
	assert.Equal(t, chassisTypeName("151"), "Rack Mount Chassis", "the lock bit is not part of the type")
	assert.Equal(t, chassisTypeName("99"), "<OUT OF SPEC> (99)")

	_, err = decodeSysfs(t.TempDir())
	assert.ErrorContains(t, err, "no SMBIOS strings found")
	_, err = decodeSysfs(filepath.Join(t.TempDir(), "missing"))
	assert.ErrorContains(t, err, "no such file")
}

// TestDecodeWithoutDmidecode: Decode no longer fails on a system without dmidecode.
func TestDecodeWithoutDmidecode(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	saved := sysfsDMIDir
	t.Cleanup(func() { sysfsDMIDir = saved })

	sysfsDMIDir = writeSysfs(t, kvmSysfs)
	got, err := Decode()
	assert.NilError(t, err)
	assert.Equal(t, got["System Information"].(map[string]interface{})["UUID"], "2b0e9a46-61d1-5e4c-9d5a-7b8e7b3a9c11")

	sysfsDMIDir = filepath.Join(t.TempDir(), "missing")
	_, err = Decode()
	assert.ErrorContains(t, err, "no dmidecode")
}
