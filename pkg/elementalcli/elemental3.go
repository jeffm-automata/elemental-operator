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

package elementalcli

import (
	"os"
	"os/exec"
	"strings"

	"github.com/rancher/elemental-operator/pkg/log"
)

// Elemental3Command is the installer of Elemental 3 systems, shipped in every Elemental 3 installer medium.
const Elemental3Command = "elemental3ctl"

// Elemental3Install holds what the registration decides about an Elemental 3 installation. Everything else
// (OS image, partitions, bootloader, kernel command line) comes from the installer medium's own description.
type Elemental3Install struct {
	// Target is the disk to install to, e.g. /dev/sda.
	Target string
	// ConfigScript is the installation's configuration hook, run by the installer inside the new system.
	ConfigScript string
	// Description is an installation description to use instead of the medium's own (elemental3ctl install or
	// reset --description); empty: the medium's /Install/install.yaml.
	Description string
	// Debug enables the installer's debug output.
	Debug bool
}

// Elemental3Runner runs the Elemental 3 installer.
type Elemental3Runner interface {
	Install(Elemental3Install) error
	// Reset reinstalls the system from the recovery system it runs in (elemental3ctl reset). Target is not used:
	// the installer resets the disk the recovery system was booted from.
	Reset(Elemental3Install) error
}

func NewElemental3Runner() Elemental3Runner {
	return &elemental3Runner{}
}

var _ Elemental3Runner = (*elemental3Runner)(nil)

type elemental3Runner struct{}

// Elemental3InstallArgs returns the command line of an Elemental 3 installation.
func Elemental3InstallArgs(conf Elemental3Install) []string {
	args := []string{Elemental3Command}
	if conf.Debug {
		args = append(args, "--debug")
	}
	args = append(args, "install")
	if conf.Description != "" {
		args = append(args, "--description", conf.Description)
	}
	if conf.Target != "" {
		args = append(args, "--target", conf.Target)
	}
	if conf.ConfigScript != "" {
		args = append(args, "--config", conf.ConfigScript)
	}
	return args
}

// Elemental3ResetArgs returns the command line of an Elemental 3 reset from the recovery system.
func Elemental3ResetArgs(conf Elemental3Install) []string {
	args := []string{Elemental3Command}
	if conf.Debug {
		args = append(args, "--debug")
	}
	args = append(args, "reset")
	if conf.Description != "" {
		args = append(args, "--description", conf.Description)
	}
	if conf.ConfigScript != "" {
		args = append(args, "--config", conf.ConfigScript)
	}
	return args
}

func (r *elemental3Runner) Install(conf Elemental3Install) error {
	return run(Elemental3InstallArgs(conf))
}

func (r *elemental3Runner) Reset(conf Elemental3Install) error {
	return run(Elemental3ResetArgs(conf))
}

func run(args []string) error {
	cmd := exec.Command(Elemental3Command)
	cmd.Args = args
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	log.Debugf("running: %s", strings.Join(args, " "))
	return cmd.Run()
}
