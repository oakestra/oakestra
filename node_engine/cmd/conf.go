package cmd

import (
	"errors"
	"fmt"
	"go_node_engine/config"
	"go_node_engine/credentialprovider"
	"go_node_engine/logger"
	"go_node_engine/model"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(configCmd)
	configCmd.AddCommand(addClusterCmd)
	configCmd.AddCommand(logsConfCommand)
	configCmd.AddCommand(setVirtualizationCmd)
	configCmd.AddCommand(defaultConfigCmd)
	configCmd.AddCommand(setCni)
	configCmd.AddCommand(visibility)
	configCmd.AddCommand(setAuth)
	setAuth.Flags().StringVarP(&certFile, "certFile", "c", "", "Path to certificate for TLS support")
	setAuth.Flags().StringVarP(&keyFile, "keyFile", "k", "", "Path to key for TLS support")
	setVirtualizationCmd.AddCommand(enableUnikernel)
	setVirtualizationCmd.AddCommand(enableCrosvm)
	setCni.AddCommand(explainNetManager)
	setCni.AddCommand(enableNetwork)
	setCni.AddCommand(disableNetwork)
	setCni.AddCommand(enableManualNetwork)
	visibility.AddCommand(publicIP)
	visibility.AddCommand(privateIP)
	visibility.AddCommand(predefinedPublicIP)
	addClusterCmd.Flags().IntVarP(&clusterPort, "clusterPort", "p", 10100, "Custom port of the cluster orchestrator")
	addClusterCmd.Flags().BoolVarP(&clusterSSL, "clusterSSL", "s", false, "Perform cluster orchestrator handshake over HTTPS")
	configCmd.AddCommand(setAddonCmd)
	setAddonCmd.AddCommand(enableBuilder)
	setAddonCmd.AddCommand(enableFlops)

	configCmd.AddCommand(setCsiCmd)
	setCsiCmd.AddCommand(addCsiDriverCmd)
	setCsiCmd.AddCommand(removeCsiDriverCmd)

	configCmd.AddCommand(credentialProviderCmd)
	credentialProviderCmd.AddCommand(addCredentialProviderCmd)
	credentialProviderCmd.AddCommand(removeCredentialProviderCmd)
	credentialProviderCmd.AddCommand(listCredentialProvidersCmd)
	addCredentialProviderCmd.Flags().StringArrayVarP(&providerMatchImages, "match-image", "m", nil,
		"Image pattern the provider is asked for (repeatable, required), e.g. registry.example.com or *.registry.example.com:5000/team")
	addCredentialProviderCmd.Flags().StringVar(&providerAPIVersion, "api-version", credentialprovider.OakestraAPIVersion,
		"Provider protocol: "+credentialprovider.OakestraAPIVersion+" or "+credentialprovider.KubeletAPIVersion)
	_ = addCredentialProviderCmd.MarkFlagRequired("match-image")
}

var (
	configCmd = &cobra.Command{
		Use:   "config",
		Short: "configure the node engine",
	}
	defaultConfigCmd = &cobra.Command{
		Use:   "default",
		Short: "generates the default configuration file",
		RunE: func(cmd *cobra.Command, args []string) error {
			return defaultConfig()
		},
	}
	addClusterCmd = &cobra.Command{
		Use:   "cluster [url]",
		Short: "set the cluster address (and port)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("cluster command needs exactly one parameter: [url]")
			}
			return configCluster(args[0])
		},
	}
	logsConfCommand = &cobra.Command{
		Use:   "applogs [path]",
		Short: "Configure the log directory for the applications",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("applogs command needs exactly one parameter: [path]")
			}
			return configLogs(args[0])
		},
	}

	// --- VIRTUALIZATION SUPPORT
	setVirtualizationCmd = &cobra.Command{
		Use:   "virtualization",
		Short: "Enable/Disable a virtualization runtime support",
		RunE: func(cmd *cobra.Command, args []string) error {
			return showVirtualization()
		},
	}
	enableUnikernel = &cobra.Command{
		Use:   "unikernel [on/off]",
		Short: "[on/off] Enable/Disable unikernel support",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("unikernel command needs exactly one parameter: [on/off]")
			}
			return setUnikernel(args[0])
		},
	}
	enableCrosvm = &cobra.Command{
		Use:   "crosvm [on/off]",
		Short: "[on/off] Enable/Disable crosvm VM support",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("crosvm command needs exactly one parameter: [on/off]")
			}
			return setCrosvm(args[0])
		},
	}

	// --- ADDONS
	setAddonCmd = &cobra.Command{
		Use:   "addon",
		Short: "Enable/Disable addons",
		RunE: func(cmd *cobra.Command, args []string) error {
			return showAddons()
		},
	}
	enableBuilder = &cobra.Command{
		Use:   "imageBuilder [on/off]",
		Short: "[on/off] Enable/Disable imageBuilder support",
		Long:  "Checks if the host has QEMU (apt's qemu-user-static) installed for building multi-platform images.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("imageBuilder needs exactly one parameter: [on/off]")
			}
			return setBuilder(args[0])
		},
	}
	enableFlops = &cobra.Command{
		Use:   "FLOps [on/off]",
		Short: "[on/off] Enable/Disable FLOps support",
		Long:  "Enables the ML-data-server sidecar for data collection for FLOps learners.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return errors.New("FLOps needs exactly one parameter: [on/off]")
			}
			return setFLOps(args[0])
		},
	}

	// --- NETWORKING
	setCni = &cobra.Command{
		Use:   "network [auto/custom/off]",
		Short: "Configure networking support",
	}
	explainNetManager = &cobra.Command{
		Use:   "[auto/custom/off]",
		Short: "Enable/disable automatic networking support",
	}
	enableNetwork = &cobra.Command{
		Use:   "auto",
		Short: "Enable auto overlay network startup",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setNetwork(config.AutoOakNetwork)
		},
	}
	enableManualNetwork = &cobra.Command{
		Use:   "manual [socket path]",
		Short: "Manually pre-configured overlay network client. Default socket: /etc/netmanager/netmanager.sock (useful for debug and testing of custom overlay networks)",
		RunE: func(cmd *cobra.Command, args []string) error {
			socketPath := "custom:/etc/netmanager/netmanager.sock"
			if len(args) == 1 {
				socketPath = "custom:" + args[0]
			}
			return setNetwork(socketPath)
		},
	}
	disableNetwork = &cobra.Command{
		Use:   "off",
		Short: "Disable overlay network support",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setNetwork("")
		},
	}

	// --- VISIBILITY
	visibility = &cobra.Command{
		Use:   "visibility [false/auto/<public-ip>]",
		Short: "Configure node IP visibility mode",
	}
	publicIP = &cobra.Command{
		Use:   "public",
		Short: "Use automatic public IP detection",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setPublicIp(config.PublicIPAuto)
		},
	}
	privateIP = &cobra.Command{
		Use:   "private",
		Short: "Disable public IP visibility",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setPublicIp(config.PublicIPFalse)
		},
	}
	predefinedPublicIP = &cobra.Command{
		Use:   "set [public-ip]",
		Short: "Set a predefined public IP value",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return setPublicIp(config.ParsePublicIPMode(args[0]))
		},
	}

	// --- CSI DRIVERS
	setCsiCmd = &cobra.Command{
		Use:   "csi",
		Short: "Manage CSI driver registrations",
		RunE: func(cmd *cobra.Command, args []string) error {
			return showCsiDrivers()
		},
	}
	addCsiDriverCmd = &cobra.Command{
		Use:   "add <name> <endpoint>",
		Short: "Register a CSI driver (adds or updates the entry by name)",
		Long: "Register a CSI Node plugin. <name> is the driver identifier" +
			" (e.g. csi.oakestra.io/hostpath) and <endpoint> is the UNIX" +
			" socket path (e.g. unix:///var/lib/oakestra/csi/hostpath.sock).",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addCsiDriver(args[0], args[1])
		},
	}
	removeCsiDriverCmd = &cobra.Command{
		Use:   "remove <name>",
		Short: "Unregister a CSI driver by name",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return removeCsiDriver(args[0])
		},
	}

	// --- IMAGE CREDENTIAL PROVIDERS
	providerMatchImages   []string
	providerAPIVersion    string
	credentialProviderCmd = &cobra.Command{
		Use:   "credential-provider",
		Short: "Manage image credential providers",
		RunE: func(cmd *cobra.Command, args []string) error {
			return showCredentialProviders()
		},
	}
	addCredentialProviderCmd = &cobra.Command{
		Use:   "add <name> <path> [-- args...]",
		Short: "Register an image credential provider (adds or updates the entry by name)",
		Long: "Register an exec image credential provider. <name> identifies the entry," +
			" <path> is the absolute path of the provider executable, and everything after" +
			" \"--\" is passed to it as arguments, so its own flags are not read as flags" +
			" of this command. The provider is run before a job with an image_pull_secret" +
			" pulls an image that one of the --match-image patterns covers.",
		Example: "  NodeEngine config credential-provider add ocm /usr/local/bin/ocm-agent \\\n" +
			"    --match-image registry.example.com -- image-credential --state-dir /etc/oakestra/credentials-manager",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addCredentialProvider(config.ImageCredentialProvider{
				Name:        args[0],
				Path:        args[1],
				Args:        args[2:],
				APIVersion:  providerAPIVersion,
				MatchImages: providerMatchImages,
			})
		},
	}
	removeCredentialProviderCmd = &cobra.Command{
		Use:   "remove <name>",
		Short: "Unregister an image credential provider by name",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return removeCredentialProvider(args[0])
		},
	}
	listCredentialProvidersCmd = &cobra.Command{
		Use:     "list",
		Aliases: []string{"show"},
		Short:   "Show the configured image credential providers",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return showCredentialProviders()
		},
	}

	// --- MQTT AUTH
	certFile string
	keyFile  string
	setAuth  = &cobra.Command{
		Use:   "auth",
		Short: "Set Mqtt Authentication",
		RunE: func(cmd *cobra.Command, args []string) error {
			return setMqttAuth()
		},
	}
)

func defaultConfig() error {
	clusterConf := config.Default()
	return config.Write(clusterConf)
}

func configCluster(address string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	clusterConf.ClusterAddress = address
	clusterConf.ClusterPort = clusterPort
	clusterConf.ClusterSSL = clusterSSL

	return config.Write(clusterConf)
}

func configAddress(address string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}
	clusterConf.ClusterAddress = address
	return config.Write(clusterConf)
}

func configPort(port int) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}
	clusterConf.ClusterPort = port
	return config.Write(clusterConf)
}

func configSSL(encrypt bool) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}
	clusterConf.ClusterSSL = encrypt
	return config.Write(clusterConf)
}

func configLogs(path string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	clusterConf.AppLogs = path

	return config.Write(clusterConf)
}

func showVirtualization() error {

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	virts := []string{}

	for _, virt := range clusterConf.Virtualizations {
		status := "❌ Disabled"
		if virt.Active {
			status = "🟢 Active"
		}
		virts = append(virts, fmt.Sprintf("\t - %s: %s", virt.Name, status))
	}

	fmt.Printf("Virtualization Runtimes:\n")
	for _, v := range virts {
		fmt.Println(v)
	}
	if len(virts) == 0 {
		fmt.Println("No Virtualization Runtime Configured.")
	}

	return nil
}

func setUnikernel(trigger string) error {
	active := trigger == "on" || trigger == "enable" || trigger == "true"

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	updated := false
	for i, add := range clusterConf.Virtualizations {
		if add.Runtime == string(model.UNIKERNEL_RUNTIME) {
			updated = true
			add.Active = active
			clusterConf.Virtualizations[i] = add
		}
	}

	if !updated {
		UnikernelVirt := config.Virtualization{
			Name:    "unikraft",
			Runtime: string(model.UNIKERNEL_RUNTIME),
			Active:  active,
			Config:  []string{},
		}
		clusterConf.Virtualizations = append(clusterConf.Virtualizations, UnikernelVirt)
	}

	return config.Write(clusterConf)
}

func setCrosvm(trigger string) error {
	active := trigger == "on" || trigger == "enable" || trigger == "true"

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	updated := false
	for i, virt := range clusterConf.Virtualizations {
		if virt.Runtime == string(model.CROSVM_RUNTIME) {
			updated = true
			virt.Active = active
			clusterConf.Virtualizations[i] = virt
		}
	}

	if !updated {
		clusterConf.Virtualizations = append(clusterConf.Virtualizations, config.Virtualization{
			Name:    "crosvm",
			Runtime: string(model.CROSVM_RUNTIME),
			Active:  active,
			Config:  []string{},
		})
	}

	return config.Write(clusterConf)
}

func showAddons() error {

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	addons := []string{}

	for _, add := range clusterConf.Addons {
		status := "❌ Disabled"
		if add.Active {
			status = "🟢 Active"
		}
		addons = append(addons, fmt.Sprintf("\t - %s: %s", add.Name, status))
	}

	fmt.Printf("Configured Addons:\n")
	for _, v := range addons {
		fmt.Println(v)
	}
	if len(addons) == 0 {
		fmt.Println("No Addons Configured.")
	}

	return nil
}

func setBuilder(trigger string) error {
	cmd := exec.Command("dpkg", "-s", "qemu-user-static")
	output, err := cmd.Output()
	if err != nil || !strings.Contains(string(output), "ok installed") {
		logger.FatalErrorLogger("Unable to find qemu-user-static apt package for multi-platform image-builder: %v\n", err)
	}

	active := trigger == "on" || trigger == "enable" || trigger == "true"

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	updated := false
	for i, add := range clusterConf.Addons {
		if add.Name == string(model.IMAGE_BUILDER) {
			updated = true
			add.Active = active
			clusterConf.Addons[i] = add
		}
	}

	if !updated {
		BuilderAddon := config.Addon{
			Name:   string(model.IMAGE_BUILDER),
			Active: active,
			Config: []string{},
		}
		clusterConf.Addons = append(clusterConf.Addons, BuilderAddon)
	}

	return config.Write(clusterConf)
}

func setFLOps(trigger string) error {
	active := trigger == "on" || trigger == "enable" || trigger == "true"

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	updated := false
	for i, add := range clusterConf.Addons {
		if add.Name == string(model.FLOPS_LEARNER) {
			updated = true
			add.Active = active
			clusterConf.Addons[i] = add
		}
	}

	if !updated {
		FlopsLearnerAddon := config.Addon{
			Name:   string(model.FLOPS_LEARNER),
			Active: active,
			Config: []string{},
		}
		clusterConf.Addons = append(clusterConf.Addons, FlopsLearnerAddon)
	}

	return config.Write(clusterConf)
}

func setNetwork(cniName string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	clusterConf.OverlayNetwork = cniName

	return config.Write(clusterConf)
}

func setPublicIp(mode config.PublicIPMode) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}
	clusterConf.PublicIp = mode

	return config.Write(clusterConf)
}

func setMqttAuth() error {

	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	if certFile != "" {
		clusterConf.CertFile = certFile
	}
	if keyFile != "" {
		clusterConf.KeyFile = keyFile
	}

	return config.Write(clusterConf)
}

func showCsiDrivers() error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	fmt.Println("Registered CSI Drivers:")
	if len(clusterConf.CSIDrivers) == 0 {
		fmt.Println("  No CSI drivers configured.")
		return nil
	}
	for _, d := range clusterConf.CSIDrivers {
		fmt.Printf("  - %s\n      endpoint: %s\n", d.Name, d.Endpoint)
	}
	return nil
}

func addCsiDriver(name, endpoint string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	// Update existing entry if the name is already present.
	for i, d := range clusterConf.CSIDrivers {
		if d.Name == name {
			clusterConf.CSIDrivers[i].Endpoint = endpoint
			if err := config.Write(clusterConf); err != nil {
				return err
			}
			fmt.Printf("CSI driver %q updated (endpoint: %s)\n", name, endpoint)
			return nil
		}
	}

	clusterConf.CSIDrivers = append(clusterConf.CSIDrivers, config.CSIDriverType{
		Name:     name,
		Endpoint: endpoint,
	})
	if err := config.Write(clusterConf); err != nil {
		return err
	}
	fmt.Printf("CSI driver %q added (endpoint: %s)\n", name, endpoint)
	return nil
}

func removeCsiDriver(name string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	filtered := clusterConf.CSIDrivers[:0]
	found := false
	for _, d := range clusterConf.CSIDrivers {
		if d.Name == name {
			found = true
			continue
		}
		filtered = append(filtered, d)
	}

	if !found {
		return fmt.Errorf("CSI driver %q not found in configuration", name)
	}

	clusterConf.CSIDrivers = filtered
	if err := config.Write(clusterConf); err != nil {
		return err
	}
	fmt.Printf("CSI driver %q removed\n", name)
	return nil
}

func showCredentialProviders() error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	fmt.Println("Image Credential Providers:")
	if len(clusterConf.ImageCredentialProviders) == 0 {
		fmt.Println("  No image credential providers configured.")
		return nil
	}
	for _, p := range clusterConf.ImageCredentialProviders {
		fmt.Printf("  - %s\n      path: %s\n      args: %q\n      apiVersion: %s\n      matchImages: %q\n",
			p.Name, p.Path, p.Args, p.APIVersion, p.MatchImages)
		if err := credentialprovider.ValidateProvider(p); err != nil {
			fmt.Printf("      invalid, ignored by the NodeEngine: %v\n", err)
		}
	}
	return nil
}

func addCredentialProvider(provider config.ImageCredentialProvider) error {
	if err := credentialprovider.ValidateProvider(provider); err != nil {
		return err
	}
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	action := "added"
	replaced := false
	for i, p := range clusterConf.ImageCredentialProviders {
		if p.Name == provider.Name {
			clusterConf.ImageCredentialProviders[i] = provider
			replaced = true
			action = "updated"
			break
		}
	}
	if !replaced {
		clusterConf.ImageCredentialProviders = append(clusterConf.ImageCredentialProviders, provider)
	}
	if err := config.Write(clusterConf); err != nil {
		return err
	}
	fmt.Printf("Image credential provider %q %s (restart the NodeEngine to apply)\n", provider.Name, action)
	return nil
}

func removeCredentialProvider(name string) error {
	clusterConf, err := config.Read()
	if err != nil {
		return err
	}

	filtered := clusterConf.ImageCredentialProviders[:0]
	found := false
	for _, p := range clusterConf.ImageCredentialProviders {
		if p.Name == name {
			found = true
			continue
		}
		filtered = append(filtered, p)
	}
	if !found {
		return fmt.Errorf("image credential provider %q not found in configuration", name)
	}

	clusterConf.ImageCredentialProviders = filtered
	if len(filtered) == 0 {
		clusterConf.ImageCredentialProviders = nil
	}
	if err := config.Write(clusterConf); err != nil {
		return err
	}
	fmt.Printf("Image credential provider %q removed (restart the NodeEngine to apply)\n", name)
	return nil
}
