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
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaypipes/ghw"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/twpayne/go-vfs"
	"github.com/twpayne/go-vfsafero"
	"go.yaml.in/yaml/v3"

	elementalv1 "github.com/rancher/elemental-operator/api/v1beta1"
	"github.com/rancher/elemental-operator/pkg/install"
	"github.com/rancher/elemental-operator/pkg/log"
	"github.com/rancher/elemental-operator/pkg/network"
	"github.com/rancher/elemental-operator/pkg/register"
	"github.com/rancher/elemental-operator/pkg/version"
)

const (
	defaultStatePath                = "/oem/registration/state.yaml"
	defaultLiveStatePath            = "/tmp/registration/state.yaml"
	defaultConfigPath               = "/oem/registration/config.yaml"
	defaultLiveConfigPath           = "/run/initramfs/live/livecd-cloud-config.yaml"
	defaultLocalLabelsFile          = "/etc/elemental/labels.yaml"
	registrationUpdateSuppressTimer = 24 * time.Hour

	// Installers: elemental2 installs with elemental-toolkit (the default), elemental3 with the installer of an
	// Elemental 3 medium.
	installerElemental2 = "elemental2"
	installerElemental3 = "elemental3"

	// Paths on an Elemental 3 installer medium: the registration the seed medium carries, and the state of the
	// registration while installing.
	defaultElemental3LiveConfigPath = "/run/initramfs/live/elemental/registration.yaml"
	defaultElemental3LiveStatePath  = "/run/elemental/registration/state.yaml"

	// InstallerAnnotation is sent by the client and stored by the operator on the MachineInventory with its label
	// prefix (elemental.cattle.io/installer by default). Its value names the OS the machine was installed with, so
	// that Elemental 2 selectors and the Elemental 3 inventory provider can tell the machines apart.
	installerAnnotation = "installer"
)

var (
	cfg              elementalv1.Config
	debug            bool
	reset            bool
	resetNetwork     bool
	installation     bool
	disableBootEntry bool
	configPath       string
	statePath        string
	localLabelsFile  string
	labels           map[string]string
	installerName    string
)

var (
	errEmptyRegistrationURL = errors.New("registration URL is empty")
)

func main() {
	fs := vfs.OSFS
	blockInfo, err := ghw.Block(ghw.WithDisableWarnings())
	if err != nil {
		log.Warningf("error probing disks: %s", err)
	}

	var disks []*ghw.Disk
	if blockInfo != nil {
		disks = blockInfo.Disks
	}
	networkConfigurator := network.NewConfigurator(fs)
	installers := map[string]install.Installer{
		installerElemental2: install.NewInstaller(fs, disks, networkConfigurator),
		installerElemental3: install.NewElemental3Installer(fs, disks),
	}
	stateHandler := register.NewFileStateHandler(fs)
	newClient := func(name string) register.Client {
		return register.NewClient(register.WithAnnotations(map[string]string{installerAnnotation: name}))
	}
	cmd := newCommandWith(fs, newClient, stateHandler, installers)
	cmd.AddCommand(
		newVersionCommand(),
		newDumpDataCommand(),
	)
	if err := cmd.Execute(); err != nil {
		log.Fatalf("FATAL: %s", err)
	}
}

// newCommandWith builds the command with one Installer per installer name; newClient returns the registration
// client for the chosen installer name.
func newCommandWith(fs vfs.FS, newClient func(installerName string) register.Client, stateHandler register.StateHandler, installers map[string]install.Installer) *cobra.Command { //nolint: gocyclo
	var client register.Client
	var installer install.Installer
	// Reset config and viper cache
	cfg = elementalv1.Config{}
	netCfg := elementalv1.NetworkConfig{}
	viper.Reset()
	// Define command (using closures)
	cmd := &cobra.Command{
		Use:   "elemental-register",
		Short: "Elemental register command",
		Long:  "elemental-register registers a node with the elemental-operator via a config file or flags",
		RunE: func(c *cobra.Command, _ []string) error {
			// Version subcommand
			if viper.GetBool("version") {
				log.Infof("Register version %s, commit %s, commit date %s", version.Version, version.Commit, version.CommitDate)
				return nil
			}
			var err error
			if installer, err = selectInstaller(c, installers); err != nil {
				return err
			}
			client = newClient(installerName)
			// Initialize Config
			if err := initConfig(fs); err != nil {
				return fmt.Errorf("initializing configuration: %w", err)
			}
			// Merge labels from local file into config
			if err := mergeLocalLabelsFile(fs); err != nil {
				return fmt.Errorf("loading local labels file: %w", err)
			}
			// Merge CLI labels into config (overrides file labels)
			for k, v := range labels {
				if cfg.Elemental.Registration.Labels == nil {
					cfg.Elemental.Registration.Labels = map[string]string{}
				}
				cfg.Elemental.Registration.Labels[k] = v
			}
			// Load Registration State
			if err := stateHandler.Init(statePath); err != nil {
				return fmt.Errorf("initializing state handler on path '%s': %w", statePath, err)
			}
			registrationState, err := getRegistrationState(stateHandler, reset)
			if err != nil {
				return fmt.Errorf("getting registration state: %w", err)
			}
			// Validate CA
			caCert, err := getRegistrationCA(fs, cfg)
			if err != nil {
				return fmt.Errorf("validating CA: %w", err)
			}
			// Register (and fetch the remote MachineRegistration)
			data, err := client.Register(cfg.Elemental.Registration, caCert, &registrationState)
			if err != nil {
				return fmt.Errorf("registering machine: %w", err)
			}
			if err := stateHandler.Save(registrationState); err != nil {
				return fmt.Errorf("saving registration state: %w", err)
			}
			// Validate remote config
			log.Debugf("Fetched configuration from manager cluster:\n%s\n\n", redactedConfig(data))
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return fmt.Errorf("parsing returned configuration: %w", err)
			}
			// Validate remote network config
			if err := yaml.Unmarshal(data, &netCfg); err != nil {
				return fmt.Errorf("parsing returned network configuration: %w", err)
			}
			// Install
			if installation {
				// Optionally install agent config to local filesystem (no install)
				if cfg.Elemental.Registration.NoToolkit {
					log.Info("Installing local agent config")
					if err := installer.WriteLocalSystemAgentConfig(cfg.Elemental); err != nil {
						return fmt.Errorf("installing local agent config %w", err)
					}
				} else {
					log.Info("Installing elemental")
					if err := installer.InstallElemental(cfg, registrationState, netCfg); err != nil {
						return fmt.Errorf("installing elemental: %w", err)
					}
				}
				return nil
			}
			if resetNetwork {
				log.Info("Resetting Elemental Network configuration")
				return installer.ResetElementalNetwork()
			}
			// Reset
			if reset {
				if cfg.Elemental.Registration.NoToolkit {
					log.Warning("Reset not supported for no-toolkit hosts")
				} else {
					log.Info("Resetting Elemental")
					if err := installer.ResetElemental(cfg, registrationState, netCfg); err != nil {
						return fmt.Errorf("resetting elemental: %w", err)
					}
				}
				return nil
			}

			return nil
		},
	}
	//Define and bind flags
	cmd.Flags().StringVar(&cfg.Elemental.Registration.URL, "registration-url", "", "Registration url to get the machine config from")
	_ = viper.BindPFlag("elemental.registration.url", cmd.Flags().Lookup("registration-url"))
	cmd.Flags().StringVar(&cfg.Elemental.Registration.CACert, "registration-ca-cert", "", "File with the custom CA certificate to use against he registration url")
	_ = viper.BindPFlag("elemental.registration.ca-cert", cmd.Flags().Lookup("registration-ca-cert"))
	cmd.Flags().BoolVar(&cfg.Elemental.Registration.EmulateTPM, "emulate-tpm", false, "Emulate /dev/tpm")
	_ = viper.BindPFlag("elemental.registration.emulate-tpm", cmd.Flags().Lookup("emulate-tpm"))
	cmd.Flags().Int64Var(&cfg.Elemental.Registration.EmulatedTPMSeed, "emulated-tpm-seed", 1, "Seed for /dev/tpm emulation")
	_ = viper.BindPFlag("elemental.registration.emulated-tpm-seed", cmd.Flags().Lookup("emulated-tpm-seed"))
	cmd.Flags().BoolVar(&cfg.Elemental.Registration.NoSMBIOS, "no-smbios", false, "Disable the use of dmidecode to get SMBIOS")
	_ = viper.BindPFlag("elemental.registration.no-smbios", cmd.Flags().Lookup("no-smbios"))
	cmd.Flags().StringVar(&cfg.Elemental.Registration.Auth, "auth", "tpm", "Registration authentication method")
	_ = viper.BindPFlag("elemental.registration.auth", cmd.Flags().Lookup("auth"))
	cmd.Flags().BoolVarP(&debug, "debug", "d", false, "Enable debug logging")
	cmd.Flags().StringVar(&configPath, "config-path", defaultConfigPath, "The full path of the elemental-register config")
	cmd.Flags().StringVar(&statePath, "state-path", defaultStatePath, "The full path of the elemental-register config")
	cmd.PersistentFlags().BoolP("version", "v", false, "print version and exit")
	_ = viper.BindPFlag("version", cmd.PersistentFlags().Lookup("version"))
	cmd.Flags().BoolVar(&reset, "reset", false, "Reset the machine to its original post-installation state")
	cmd.Flags().BoolVar(&resetNetwork, "reset-network", false, "Reset the machine network to the first boot state")
	cmd.Flags().BoolVar(&installation, "install", false, "Install a new machine")
	cmd.Flags().BoolVar(&cfg.Elemental.Registration.NoToolkit, "no-toolkit", false, "No OS management via elemental-toolkit, only Install agent config files to local filesystem (for pre-installed hosts)")
	cmd.Flags().BoolVar(&disableBootEntry, "disable-boot-entry", false, "Don't create an EFI entry for the system during install/reset")
	cmd.Flags().StringToStringVar(&labels, "label", nil, "Client-side labels to add to the MachineInventory (key=value pairs)")
	cmd.Flags().StringVar(&localLabelsFile, "local-labels-file", defaultLocalLabelsFile, "Path to a YAML file containing labels to add to the MachineInventory")
	cmd.Flags().StringVar(&installerName, "installer", installerElemental2, "OS installer of this machine: elemental2 (elemental-toolkit) or elemental3 (Elemental 3 installer medium)")
	return cmd
}

// selectInstaller returns the Installer named by --installer. For elemental3 it also sets the default paths of an
// Elemental 3 system, unless they were given: the registration of the seed medium and a state in /run when
// installing, the installed system's registration under /var otherwise.
func selectInstaller(c *cobra.Command, installers map[string]install.Installer) (install.Installer, error) {
	inst, ok := installers[installerName]
	if !ok {
		return nil, fmt.Errorf("unknown installer '%s' (known: %s, %s)", installerName, installerElemental2, installerElemental3)
	}
	if installerName != installerElemental3 {
		return inst, nil
	}
	if cfg.Elemental.Registration.NoToolkit {
		return nil, errors.New("--no-toolkit is for pre-installed systems and cannot be used with --installer elemental3")
	}
	if resetNetwork {
		return nil, errors.New("--reset-network is not supported with --installer elemental3: the network configuration comes from the installer medium")
	}
	// A reset runs in the recovery system, which is the installer medium the machine was installed from (kept on
	// its recovery partition with the seed medium's files): it uses the paths of an installation.
	config, state := install.Elemental3RegistrationConfig, install.Elemental3RegistrationState
	if installation || reset {
		config, state = defaultElemental3LiveConfigPath, defaultElemental3LiveStatePath
	}
	if !c.Flags().Changed("config-path") {
		configPath = config
	}
	if !c.Flags().Changed("state-path") {
		statePath = state
	}
	return inst, nil
}

func getRegistrationState(stateHandler register.StateHandler, reset bool) (register.State, error) {
	// If we are resetting, we create an empty state to perform an initial registration.
	if reset {
		return register.State{}, nil
	}
	registrationState, err := stateHandler.Load()
	if err != nil {
		return register.State{}, fmt.Errorf("loading registration state: %w", err)
	}
	return registrationState, nil
}

func initConfig(fs vfs.FS) error {
	log.Infof("Register version %s, commit %s, commit date %s", version.Version, version.Commit, version.CommitDate)
	if installation && reset {
		return errors.New("--install and --reset flags are mutually exclusive")
	}
	if debug {
		log.EnableDebugLogging()
	}
	// If we are installing from a live environment, the default config path must be updated
	// (the Elemental 3 paths are set by selectInstaller)
	if installation && !cfg.Elemental.Registration.NoToolkit && installerName != installerElemental3 {
		configPath = defaultLiveConfigPath
		statePath = defaultLiveStatePath
	}

	if disableBootEntry {
		cfg.Elemental.Install.DisableBootEntry = true
		cfg.Elemental.Reset.DisableBootEntry = true
	}

	// Use go-vfs afero compatibility layer (required by Viper)
	afs := vfsafero.NewAferoFS(fs)
	viper.SetFs(afs)
	// Set final config path
	log.Infof("Using base configuration file: %s", configPath)
	viper.SetConfigFile(configPath)
	viper.SetConfigType(strings.TrimLeft(filepath.Ext(configPath), "."))
	// Merge config (considering bound flags)
	if err := viper.MergeInConfig(); err != nil {
		return fmt.Errorf("merging config: %w", err)
	}
	if err := viper.Unmarshal(&cfg); err != nil {
		return fmt.Errorf("decoding configuration: %w", err)
	}
	return nil
}

func mergeLocalLabelsFile(fs vfs.FS) error {
	if _, err := fs.Stat(localLabelsFile); err != nil {
		log.Debugf("Local labels file '%s' not found, skipping", localLabelsFile)
		return nil
	}
	data, err := fs.ReadFile(localLabelsFile)
	if err != nil {
		return fmt.Errorf("reading local labels file '%s': %w", localLabelsFile, err)
	}
	fileLabels := map[string]string{}
	if err := yaml.Unmarshal(data, &fileLabels); err != nil {
		return fmt.Errorf("parsing local labels file '%s': %w", localLabelsFile, err)
	}
	log.Infof("Loaded %d labels from '%s'", len(fileLabels), localLabelsFile)
	for k, v := range fileLabels {
		if cfg.Elemental.Registration.Labels == nil {
			cfg.Elemental.Registration.Labels = map[string]string{}
		}
		cfg.Elemental.Registration.Labels[k] = v
	}
	return nil
}

func getRegistrationCA(fs vfs.FS, config elementalv1.Config) ([]byte, error) {
	registration := config.Elemental.Registration

	if registration.URL == "" {
		return nil, errEmptyRegistrationURL
	}
	/* Here we can have a file path or the cert data itself */
	if _, err := fs.Stat(registration.CACert); err == nil {
		log.Info("CACert passed as a file")
		return fs.ReadFile(registration.CACert)
	}
	if registration.CACert == "" {
		log.Warning("CACert is empty")
	}
	return []byte(registration.CACert), nil
}

// redactedConfig returns the configuration the registration server returned, for the debug log, without its
// secrets: the system agent token (it lets anyone act as this machine's agent) and the cloud-config (it may hold
// passwords and keys) are replaced by a note. The journal of a machine can be read by more than root (group
// systemd-journal, adm), so no secret may reach it (L85, D5).
func redactedConfig(data []byte) string {
	conf := map[string]interface{}{}
	if err := yaml.Unmarshal(data, &conf); err != nil {
		return fmt.Sprintf("(%d bytes, not shown: %s)", len(data), err)
	}
	if elemental, ok := conf["elemental"].(map[string]interface{}); ok {
		if agent, ok := elemental["system-agent"].(map[string]interface{}); ok {
			if _, ok := agent["token"]; ok {
				agent["token"] = redactedNote
			}
		}
	}
	if _, ok := conf["cloud-config"]; ok {
		conf["cloud-config"] = redactedNote
	}
	out, err := yaml.Marshal(conf)
	if err != nil {
		return fmt.Sprintf("(%d bytes, not shown: %s)", len(data), err)
	}
	return string(out)
}

const redactedNote = "(not logged)"
