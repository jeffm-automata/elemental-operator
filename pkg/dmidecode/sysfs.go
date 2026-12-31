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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sysfsDMIDir is where the kernel exports the main SMBIOS strings (CONFIG_DMIID); a variable for tests.
var sysfsDMIDir = "/sys/class/dmi/id"

// sysfsField is one key of a dmidecode section and the sysfs file it comes from.
type sysfsField struct {
	key, file string
}

// sysfsSections maps the dmidecode sections the registration uses (types 0 to 3) to the sysfs files.
var sysfsSections = []struct {
	name   string
	fields []sysfsField
}{
	{"BIOS Information", []sysfsField{
		{"Vendor", "bios_vendor"}, {"Version", "bios_version"}, {"Release Date", "bios_date"},
		{"BIOS Revision", "bios_release"}, {"Firmware Revision", "ec_firmware_release"},
	}},
	{"System Information", []sysfsField{
		{"Manufacturer", "sys_vendor"}, {"Product Name", "product_name"}, {"Version", "product_version"},
		{"Serial Number", "product_serial"}, {"UUID", "product_uuid"}, {"SKU Number", "product_sku"},
		{"Family", "product_family"},
	}},
	{"Base Board Information", []sysfsField{
		{"Manufacturer", "board_vendor"}, {"Product Name", "board_name"}, {"Version", "board_version"},
		{"Serial Number", "board_serial"}, {"Asset Tag", "board_asset_tag"},
	}},
	{"Chassis Information", []sysfsField{
		{"Manufacturer", "chassis_vendor"}, {"Type", "chassis_type"}, {"Version", "chassis_version"},
		{"Serial Number", "chassis_serial"}, {"Asset Tag", "chassis_asset_tag"},
	}},
}

// chassisTypes are the names dmidecode prints for the SMBIOS chassis types (SMBIOS 3.x, table 17).
var chassisTypes = []string{"", "Other", "Unknown", "Desktop", "Low Profile Desktop", "Pizza Box", "Mini Tower",
	"Tower", "Portable", "Laptop", "Notebook", "Hand Held", "Docking Station", "All In One", "Sub Notebook",
	"Space-saving", "Lunch Box", "Main Server Chassis", "Expansion Chassis", "Sub Chassis", "Bus Expansion Chassis",
	"Peripheral Chassis", "RAID Chassis", "Rack Mount Chassis", "Sealed-case PC", "Multi-system", "CompactPCI",
	"AdvancedTCA", "Blade", "Blade Enclosing", "Tablet", "Convertible", "Detachable", "IoT Gateway",
	"Embedded PC", "Mini PC", "Stick PC"}

// decodeSysfs reads the SMBIOS strings the kernel exports in dir, in the layout of dmiOutputToMap. A file that
// is missing or unreadable (serial numbers and the UUID are root only) leaves its key out, as dmidecode leaves out
// what a table does not have; no file at all is an error.
func decodeSysfs(dir string) (map[string]interface{}, error) {
	result := map[string]interface{}{}
	found := 0
	for _, section := range sysfsSections {
		values := map[string]interface{}{}
		for _, f := range section.fields {
			data, err := os.ReadFile(filepath.Join(dir, f.file))
			if err != nil {
				continue
			}
			found++
			value := strings.TrimSpace(string(data))
			if f.file == "chassis_type" {
				value = chassisTypeName(value)
			}
			values[f.key] = value
		}
		if len(values) > 0 {
			result[section.name] = values
		}
	}
	if found == 0 {
		if _, err := os.Stat(dir); err != nil {
			return nil, err
		}
		return nil, errors.New("no SMBIOS strings found")
	}
	return result, nil
}

func chassisTypeName(value string) string {
	n, err := strconv.Atoi(value)
	if err != nil {
		return value
	}
	// The top bit is the chassis lock flag.
	n &= 0x7f
	if n > 0 && n < len(chassisTypes) {
		return chassisTypes[n]
	}
	return fmt.Sprintf("<OUT OF SPEC> (%d)", n)
}
