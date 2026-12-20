package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"
	"unifi-port-forward/cmd/cleaner"
	"unifi-port-forward/pkg/api/v1alpha1"
	"unifi-port-forward/pkg/config"
	"unifi-port-forward/pkg/controller"
	"unifi-port-forward/pkg/helpers"
	"unifi-port-forward/pkg/ports"
	"unifi-port-forward/pkg/routers"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var (
	cfg = config.Config{}
)

var rootCmd = &cobra.Command{
	Use:           "unifi-port-forward [command]",
	Short:         "Kubernetes controller for automatic router port forwarding",
	Long:          `Automatically configures router port forwarding for Kubernetes LoadBalancer services`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Default to controller when no command is specified
		return runController(cmd, args)
	},
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// Load configuration (env vars first, then defaults)
		cfg.Load()

		// Override with CLI flags if they were explicitly set
		if cmd.Flags().Changed("router-ip") {
			cfg.RouterIP, _ = cmd.Flags().GetString("router-ip")
		}
		if cmd.Flags().Changed("username") {
			cfg.Username, _ = cmd.Flags().GetString("username")
		}
		if cmd.Flags().Changed("password") {
			cfg.Password, _ = cmd.Flags().GetString("password")
		}
		if cmd.Flags().Changed("site") {
			cfg.Site, _ = cmd.Flags().GetString("site")
		}
		if cmd.Flags().Changed("api-key") {
			cfg.APIKey, _ = cmd.Flags().GetString("api-key")
		}
		if cmd.Flags().Changed("debug") {
			cfg.Debug, _ = cmd.Flags().GetBool("debug")
		}

		// Re-derive Host now that the flags have been applied. cfg.Load() already
		// derived it from the environment, so without this a --router-ip flag
		// updates RouterIP but the controller still connects to the old address.
		cfg.SetDerivedValues()

		// Validate final configuration
		return cfg.Validate()
	},
}

func init() {
	// Global flags.
	//
	// These deliberately have their own storage rather than binding to cfg
	// fields with StringVarP. A bound flag shares memory with the field, so
	// cfg.Load() reading the environment would overwrite the parsed flag value
	// and the "override with CLI flags" step below would read the environment
	// value straight back - making every flag here silently lose to its env var.
	rootCmd.PersistentFlags().StringP("router-ip", "r", "192.168.1.1", "UniFi router IP address (env: UNIFI_ROUTER_IP, default: 192.168.1.1)")
	rootCmd.PersistentFlags().StringP("username", "u", "admin", "UniFi username (env: UNIFI_USERNAME, default: admin)")
	rootCmd.PersistentFlags().StringP("password", "p", "", "UniFi password (env: UNIFI_PASSWORD, required unless --api-key is set)")
	rootCmd.PersistentFlags().StringP("site", "s", "default", "UniFi site name (env: UNIFI_SITE, default: default)")
	rootCmd.PersistentFlags().StringP("api-key", "k", "", "UniFi API key (env: UNIFI_API_KEY, alternative to username/password)")
	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Enable debug logging (env: DEBUG)")

	// Add subcommands
	rootCmd.AddCommand(controllerCmd)
	rootCmd.AddCommand(cleanCmd)

	// Set default command to controller when no command is specified
	rootCmd.SetHelpCommand(&cobra.Command{Hidden: true})
}

func main() {
	if err := Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// controllerCmd runs the port forwarding controller
var controllerCmd = &cobra.Command{
	Use:   "controller",
	Short: "Run the port forwarding controller",
	Long:  `Start the Kubernetes controller that monitors LoadBalancer services and configures router port forwarding rules`,
	RunE:  runController,
}

func init() {
	// Add clean-specific flags
	cleanCmd.Flags().StringP("port-mappings", "m", "", "Port mappings to clean (format: 'external-port:dest-ip', comma-separated) [REQUIRED]")
	cleanCmd.Flags().StringP("port-mappings-file", "f", "", "Path to port mappings configuration file (YAML/JSON)")
}

// cleanCmd runs the port forwarding rule cleaner
var cleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Run the port forwarding rule cleaner",
	Long:  `Clean up stale port forwarding rules from the router`,
	RunE:  runClean,
}

func runController(cmd *cobra.Command, args []string) error {
	logger := logr.FromSlogHandler(slog.Default().Handler())
	ctrllog.SetLogger(logger)

	router, err := routers.CreateUnifiRouter(cfg.Host, cfg.Username, cfg.Password, cfg.Site, cfg.APIKey)
	if err != nil {
		return fmt.Errorf("failed to create router: %w", err)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: runtime.NewScheme(),
		Metrics: server.Options{
			BindAddress: "0", // Disable metrics to avoid port conflicts
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create manager: %w", err)
	}

	if err := corev1.AddToScheme(mgr.GetScheme()); err != nil {
		return fmt.Errorf("failed to add corev1 to scheme: %w", err)
	}
	if err := apiextensionsv1.AddToScheme(mgr.GetScheme()); err != nil {
		return fmt.Errorf("failed to add apiextensionsv1 to scheme: %w", err)
	}
	if err := v1alpha1.AddToScheme(mgr.GetScheme()); err != nil {
		return fmt.Errorf("failed to add v1alpha1 to scheme: %w", err)
	}
	if err := gatewayv1.Install(mgr.GetScheme()); err != nil {
		return fmt.Errorf("failed to add gateway/v1 to scheme: %w", err)
	}

	routerMutations := controller.NewRouterMutationLock()
	portforwardReconciler := &controller.PortForwardReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Router:          router,
		Config:          &cfg,
		RouterMutations: routerMutations,
	}

	if err := portforwardReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to setup controller: %w", err)
	}

	if err := portforwardReconciler.PerformInitialReconciliationSync(context.Background()); err != nil {
		logger.Error(err, "Initial reconciliation sync failed, controller will use per-reconciliation syncs")
		return fmt.Errorf("failed to perform initial sync: %w", err)
	}

	if helpers.IsPortForwardRuleCRDAvailable(context.Background(), ctrl.GetConfigOrDie(), mgr.GetScheme()) {
		logger.Info("PortForwardRule CRD controller enabled")

		ruleReconciler := &controller.PortForwardRuleReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Router:          router,
			Config:          &cfg,
			Recorder:        mgr.GetEventRecorderFor("portforwardrule-controller"),
			RouterMutations: routerMutations,
		}

		if err := ruleReconciler.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("failed to setup PortForwardRule controller: %w", err)
		}
	} else {
		logger.Info("PortForwardRule CRD not found, PortForwardRule controller disabled (annotation-based mode only)")
	}

	if helpers.IsNATPolicyRuleCRDAvailable(context.Background(), ctrl.GetConfigOrDie(), mgr.GetScheme()) {
		logger.Info("NATPolicyRule CRD controller enabled")
		natReconciler := &controller.NATPolicyRuleReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Router:          router,
			Config:          &cfg,
			Recorder:        mgr.GetEventRecorderFor("natpolicyrule-controller"),
			RouterMutations: routerMutations,
		}
		if err := natReconciler.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("failed to setup NATPolicyRule controller: %w", err)
		}
	} else {
		logger.Info("NATPolicyRule CRD not found, NATPolicyRule controller disabled")
	}

	gatewayReconciler := &controller.GatewayReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Router:          router,
		Config:          &cfg,
		Recorder:        mgr.GetEventRecorderFor("gateway-controller"),
		RouterMutations: routerMutations,
	}

	if err := gatewayReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to setup Gateway controller: %w", err)
	}
	logger.Info("Gateway controller enabled")

	portforwardReconciler.PeriodicReconciler = controller.NewPeriodicReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
		router,
		&cfg,
		portforwardReconciler.EventPublisher,
		routerMutations,
	)

	go func() {
		logger := logr.FromSlogHandler(slog.Default().Handler()).WithValues("component", "periodic-reconciler-main")
		if err := portforwardReconciler.PeriodicReconciler.Start(context.Background()); err != nil {
			logger.Error(err, "Periodic reconciler failed")
		}
	}()

	setupGracefulShutdown()

	// Override shutdown function to also stop periodic reconciler
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		fmt.Println("Shutting down gracefully")

		// Stop periodic reconciler
		if portforwardReconciler.PeriodicReconciler != nil {
			if err := portforwardReconciler.PeriodicReconciler.Stop(); err != nil {
				logger.Error(err, "Failed to stop periodic reconciler")
			}
		}

		os.Exit(0)
	}()

	return mgr.Start(ctrl.SetupSignalHandler())
}

func runClean(cmd *cobra.Command, args []string) error {
	// Get CLI flags
	portMappingsStr, _ := cmd.Flags().GetString("port-mappings")
	portMappingsFile, _ := cmd.Flags().GetString("port-mappings-file")

	var portMaps map[string]string
	var err error

	if portMappingsFile != "" {
		// Load from file
		portMaps, err = loadPortMappingsFromFile(portMappingsFile)
	} else if portMappingsStr != "" {
		// Parse CLI string
		portMaps, err = parsePortMappingsString(portMappingsStr)
	} else {
		return fmt.Errorf("--port-mappings or --port-mappings-file is required")
	}

	if err != nil {
		return fmt.Errorf("failed to parse port mappings: %w", err)
	}

	// Create cleaner config from global config
	cleanConfig := cleaner.Config{
		Host:     cfg.Host,
		Username: cfg.Username,
		Password: cfg.Password,
		Site:     cfg.Site,
		APIKey:   cfg.APIKey,
	}

	return cleaner.Run(cleanConfig, portMaps)
}

// parsePortMappingsString parses CLI string format: "83:192.168.27.130,8080:192.168.27.131"
func parsePortMappingsString(mappingsStr string) (map[string]string, error) {
	if mappingsStr == "" {
		return nil, fmt.Errorf("port mappings cannot be empty")
	}

	portMaps := make(map[string]string)
	pairs := strings.Split(mappingsStr, ",")

	for _, pair := range pairs {
		parts := strings.Split(strings.TrimSpace(pair), ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid mapping format: %s (expected format: 'port:ip')", pair)
		}

		port := strings.TrimSpace(parts[0])
		ip := strings.TrimSpace(parts[1])

		// Validate the port spec - a single port or a range such as "8000-8100".
		// Commas already separate mappings, so a list cannot be written here.
		portSpec, err := ports.Parse(port)
		if err != nil {
			return nil, fmt.Errorf("invalid port number: %s", port)
		}

		// Validate IP format
		if net.ParseIP(ip) == nil {
			return nil, fmt.Errorf("invalid IP address: %s", ip)
		}

		portMaps[portSpec.String()] = ip
	}

	return portMaps, nil
}

// loadPortMappingsFromFile loads port mappings from YAML or JSON file
func loadPortMappingsFromFile(filename string) (map[string]string, error) {
	// Validate filename
	if filename == "" {
		return nil, fmt.Errorf("filename cannot be empty")
	}

	// Security validation - check for path traversal attempts
	cleanPath := filepath.Clean(filename)
	if strings.Contains(cleanPath, "..") {
		return nil, fmt.Errorf("path traversal not allowed: %s", filename)
	}

	// Get current working directory to restrict file access
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed to get current directory: %w", err)
	}

	// Resolve to absolute path
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("invalid filename path: %w", err)
	}

	// Ensure the file is within current directory or allowed subdirectories
	if !strings.HasPrefix(absPath, cwd) {
		return nil, fmt.Errorf("access denied - file outside current directory: %s", filename)
	}

	// Additional check: ensure file exists and is readable
	fileInfo, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("file not accessible: %w", err)
	}

	// Ensure it's a regular file, not a directory or special file
	if !fileInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", filename)
	}

	data, err := os.ReadFile(absPath) // #nosec G304 - validated above for security
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	var config struct {
		Mappings []struct {
			ExternalPort  string `yaml:"external-port" json:"external-port"`
			DestinationIP string `yaml:"destination-ip" json:"destination-ip"`
		} `yaml:"mappings" json:"mappings"`
	}

	if strings.HasSuffix(strings.ToLower(filename), ".json") {
		err = json.Unmarshal(data, &config)
	} else {
		// Default to YAML
		err = yaml.Unmarshal(data, &config)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to parse file: %w", err)
	}

	portMaps := make(map[string]string)
	for _, mapping := range config.Mappings {
		// Validate the port spec - a single port, a range, or a list
		portSpec, err := ports.Parse(mapping.ExternalPort)
		if err != nil {
			return nil, fmt.Errorf("invalid port number: %s", mapping.ExternalPort)
		}

		// Validate IP
		if net.ParseIP(mapping.DestinationIP) == nil {
			return nil, fmt.Errorf("invalid IP address: %s", mapping.DestinationIP)
		}

		portMaps[portSpec.String()] = mapping.DestinationIP
	}

	return portMaps, nil
}

func setupGracefulShutdown() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		fmt.Println("Shutting down gracefully")
		os.Exit(0)
	}()
}

func Execute() error {
	return rootCmd.Execute()
}
