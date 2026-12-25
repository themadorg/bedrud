package install

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"bedrud/internal/clioutput"
	"bedrud/internal/livekit"
	"bedrud/internal/utils"

	"gopkg.in/yaml.v3"
)

const (
	loopbackIPv4 = "127.0.0.1"
	loopbackIPv6 = "::1"
	allIPv4      = "0.0.0.0"
)

type installConfigYAML struct {
	Server struct {
		Port           string           `yaml:"port"`
		Host           string           `yaml:"host"`
		EnableTLS      bool             `yaml:"enableTLS"`
		CertFile       string           `yaml:"certFile"`
		KeyFile        string           `yaml:"keyFile"`
		Domain         string           `yaml:"domain"`
		Email          string           `yaml:"email"`
		UseACME        bool             `yaml:"useACME"`
		ACME           *installACMEYAML `yaml:"acme,omitempty"`
		BehindProxy    bool             `yaml:"behindProxy,omitempty"`
		TrustedProxies []string         `yaml:"trustedProxies,omitempty"`
		ProxyHeader    string           `yaml:"proxyHeader,omitempty"`
	} `yaml:"server"`
	Database struct {
		Type string `yaml:"type"`
		Path string `yaml:"path"`
	} `yaml:"database"`
	LiveKit struct {
		Host          string `yaml:"host"`
		InternalHost  string `yaml:"internalHost"`
		APIKey        string `yaml:"apiKey"`
		APISecret     string `yaml:"apiSecret"`
		ConfigPath    string `yaml:"configPath,omitempty"`
		SkipTLSVerify bool   `yaml:"skipTLSVerify"`
		External      bool   `yaml:"external"`
	} `yaml:"livekit"`
	Auth struct {
		JWTSecret     string `yaml:"jwtSecret"`
		SessionSecret string `yaml:"sessionSecret"`
		TokenDuration int    `yaml:"tokenDuration"`
		FrontendURL   string `yaml:"frontendURL,omitempty"`
	} `yaml:"auth"`
	Logger struct {
		Level      string `yaml:"level"`
		OutputPath string `yaml:"outputPath"`
	} `yaml:"logger"`
	CORS struct {
		AllowedOrigins   string `yaml:"allowedOrigins"`
		AllowCredentials bool   `yaml:"allowCredentials"`
	} `yaml:"cors"`
	Webxdc struct {
		Enabled      bool   `yaml:"enabled"`
		BaseDomain   string `yaml:"baseDomain,omitempty"`
		UploadPolicy string `yaml:"uploadPolicy,omitempty"`
	} `yaml:"webxdc"`
}

// installACMEYAML is written when Cloudflare DNS-01 is selected at install time.
type installACMEYAML struct {
	Challenge          string `yaml:"challenge"`
	DNSProvider        string `yaml:"dnsProvider"`
	CloudflareAPIToken string `yaml:"cloudflareAPIToken"`
}

// publicEndpoints holds the bind address and public URLs written to config.yaml.
type publicEndpoints struct {
	ServerHost  string
	LiveKitHost string
	CORSOrigins string
	FrontendURL string
}

// behindProxy reports whether config.yaml gets behindProxy: a domain without TLS implies a proxy.
func (c *InstallConfig) behindProxy() bool {
	return c.BehindProxy || (!c.EnableTLS && c.Domain != "")
}

// derivePublicEndpoints computes the URLs clients reach and the address the server binds.
func derivePublicEndpoints(cfg *InstallConfig) publicEndpoints {
	protocol := "http"
	if cfg.EnableTLS {
		protocol = "https"
	}

	hostForLK := cfg.OverrideIP
	if cfg.Domain != "" {
		hostForLK = cfg.Domain
	}

	endpoints := publicEndpoints{
		ServerHost:  cfg.OverrideIP,
		LiveKitHost: fmt.Sprintf("%s://%s:%s/livekit", protocol, hostForLK, cfg.Port),
		CORSOrigins: "*",
	}
	if cfg.Port == "443" {
		endpoints.LiveKitHost = fmt.Sprintf("https://%s/livekit", hostForLK)
	}
	if cfg.Domain != "" {
		endpoints.CORSOrigins = fmt.Sprintf("%s://%s", protocol, cfg.Domain)
		scheme := "https"
		if cfg.DisableTLS {
			scheme = "http"
		}
		endpoints.FrontendURL = scheme + "://" + cfg.Domain
	}
	// The proxy terminates TLS on the public domain and reaches the server over loopback or the LAN.
	if cfg.behindProxy() {
		endpoints.ServerHost = allIPv4
		endpoints.LiveKitHost = fmt.Sprintf("https://%s/livekit", hostForLK)
		if cfg.Domain != "" {
			endpoints.CORSOrigins = "https://" + cfg.Domain
			endpoints.FrontendURL = "https://" + cfg.Domain
		}
	}

	if cfg.ExternalLKURL != "" {
		endpoints.LiveKitHost = cfg.ExternalLKURL
	} else if cfg.LKDomain != "" {
		endpoints.LiveKitHost = fmt.Sprintf("https://%s", cfg.LKDomain)
	}
	return endpoints
}

func LinuxInstall(cfg *InstallConfig) error {
	if cfg.Fresh {
		clioutput.Println("➜ Fresh install: removing previous deployment...")
		if err := LinuxUninstall(); err != nil {
			return fmt.Errorf("failed to uninstall previous deployment: %w", err)
		}
		clioutput.Println()
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("only linux is supported")
	}

	existingConfig, err := fileExists(etcConfigPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", etcConfigPath, err)
	}

	isTerm := true
	if stat, err := os.Stdin.Stat(); err != nil {
		isTerm = false
	} else if (stat.Mode() & os.ModeCharDevice) == 0 {
		isTerm = false
	}

	// Re-run without --fresh: keep existing config; do not re-prompt TLS/domain.
	if isTerm && !existingConfig {
		promptConfig(os.Stdin, os.Stdout, cfg)
	}

	cfg.SetDefaults()
	if cfg.OverrideIP == "" || cfg.OverrideIP == "0.0.0.0" {
		cfg.OverrideIP = utils.OutboundIP().String()
	}

	clioutput.Println("➜ Preparing Bedrud installation...")
	clioutput.Println("➜ Using IP:", cfg.OverrideIP)
	if cfg.Domain != "" {
		clioutput.Println("➜ Using Domain:", cfg.Domain)
	}

	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		return fmt.Errorf("failed to create %s: %w", etcDir, err)
	}
	if err := os.MkdirAll(varLibDir, 0o755); err != nil {
		return fmt.Errorf("failed to create %s: %w", varLibDir, err)
	}
	if err := os.MkdirAll(varLibDir+"/certs", 0o750); err != nil {
		return fmt.Errorf("failed to create %s/certs: %w", varLibDir, err)
	}
	if err := os.MkdirAll(varLogDir, 0o755); err != nil {
		return fmt.Errorf("failed to create %s: %w", varLogDir, err)
	}

	if err := createBedrudUser(); err != nil {
		clioutput.Printf("⚠ Warning: could not create 'bedrud' user: %v\n", err)
	}

	// 1. Stop existing services and remove standalone binary to avoid ETXTBSY
	clioutput.Println("➜ Stopping existing services...")
	stopAllInitSystems([]string{"bedrud", "livekit"})
	_ = os.Remove(binaryLocalPath)

	// Chown directories to bedrud:bedrud
	for _, dir := range []string{etcDir, varLibDir, varLogDir} {
		if err := runChownR("bedrud:bedrud", dir); err != nil {
			return err
		}
	}

	// 2. Install Bedrud Binary
	// Prefer package path (/usr/bin) when dpkg/rpm already placed the binary there
	// so apt/dnf upgrades keep working and we don't maintain a second copy.
	bedrudBin := binaryLocalPath
	if _, err := os.Stat(binaryPackagePath); err == nil {
		bedrudBin = binaryPackagePath
		clioutput.Println("➜ Using package binary at", bedrudBin)
	} else {
		if err := installSelfBinary(bedrudBin); err != nil {
			return err
		}
		clioutput.Println("➜ Installed binary to", bedrudBin)
	}

	apiKey := generateSecret(32)
	apiSecret := generateSecret(48)
	jwtSecret := generateSecret(32)
	sessionSecret := generateSecret(32)

	protocol := "http"
	if cfg.EnableTLS {
		protocol = "https"
	}

	certFile := cfg.CertPath
	if certFile == "" {
		certFile = etcDir + "/cert.pem"
	}
	keyFile := cfg.KeyPath
	if keyFile == "" {
		keyFile = etcDir + "/key.pem"
	}

	hostForLK := cfg.OverrideIP
	if cfg.Domain != "" {
		hostForLK = cfg.Domain
	}

	endpoints := derivePublicEndpoints(cfg)
	livekitPublicHost := endpoints.LiveKitHost
	corsCredentials := cfg.Domain != ""

	isExternalLK := cfg.ExternalLKURL != ""
	hasSeparateLKDomain := cfg.LKDomain != "" && !isExternalLK

	lkNodeIP := cfg.OverrideIP
	if cfg.LKIP != "" {
		lkNodeIP = cfg.LKIP
	}

	// Build config.yaml
	var configYAML installConfigYAML
	configYAML.Server.Port = cfg.Port
	configYAML.Server.Host = endpoints.ServerHost
	configYAML.Server.EnableTLS = cfg.EnableTLS
	configYAML.Server.Domain = cfg.Domain
	configYAML.Server.Email = cfg.Email
	// ACME only when not providing your own cert files. Explicit --cert/--key always wins.
	manualCerts := cfg.CertPath != "" && cfg.KeyPath != ""
	useACME := !manualCerts && cfg.Email != "" && !cfg.DisableTLS && cfg.Domain != ""
	if !manualCerts && cfg.PreferCloudflareACME && strings.TrimSpace(cfg.CloudflareAPIToken) != "" {
		useACME = true
		cfg.EnableTLS = true
		configYAML.Server.EnableTLS = true
	}
	if manualCerts {
		useACME = false // never leave useACME true when operator supplies cert files
		configYAML.Server.EnableTLS = true
	}
	configYAML.Server.UseACME = useACME
	// Write cert paths only for file-based TLS. Leaving them empty for ACME is
	// required so TLSMode selects ACME (any set certFile/keyFile forces manual).
	if useACME {
		configYAML.Server.CertFile = ""
		configYAML.Server.KeyFile = ""
	} else {
		configYAML.Server.CertFile = certFile
		configYAML.Server.KeyFile = keyFile
	}
	if useACME && cfg.PreferCloudflareACME && strings.TrimSpace(cfg.CloudflareAPIToken) != "" {
		configYAML.Server.ACME = &installACMEYAML{
			Challenge:          "dns-01",
			DNSProvider:        "cloudflare",
			CloudflareAPIToken: strings.TrimSpace(cfg.CloudflareAPIToken),
		}
	}

	if cfg.behindProxy() {
		configYAML.Server.BehindProxy = true
		configYAML.Server.TrustedProxies = []string{loopbackIPv4, loopbackIPv6}
		configYAML.Server.ProxyHeader = "X-Forwarded-For"
		if !cfg.BehindProxy {
			clioutput.Println("⚠ Warning: behindProxy enabled because domain is set without TLS. Defaulting trustedProxies to localhost.")
		}
	}

	configYAML.Database.Type = "sqlite"
	configYAML.Database.Path = varLibDir + "/bedrud.db"

	configYAML.LiveKit.Host = livekitPublicHost
	configYAML.LiveKit.InternalHost = fmt.Sprintf("http://%s:%s", loopbackIPv4, cfg.LKPort)
	if isExternalLK {
		configYAML.LiveKit.InternalHost = livekitPublicHost
	}
	configYAML.LiveKit.APIKey = apiKey
	configYAML.LiveKit.APISecret = apiSecret
	if !isExternalLK {
		configYAML.LiveKit.ConfigPath = etcLivekitPath
	}
	configYAML.LiveKit.SkipTLSVerify = true
	configYAML.LiveKit.External = isExternalLK || hasSeparateLKDomain

	configYAML.Auth.JWTSecret = jwtSecret
	configYAML.Auth.SessionSecret = sessionSecret
	configYAML.Auth.TokenDuration = 24
	// SPA origin for WebXDC CSP frame-ancestors (and OAuth redirects).
	configYAML.Auth.FrontendURL = endpoints.FrontendURL

	configYAML.Logger.Level = "debug"
	configYAML.Logger.OutputPath = varLogDir + "/bedrud.log"

	configYAML.CORS.AllowedOrigins = endpoints.CORSOrigins
	configYAML.CORS.AllowCredentials = corsCredentials

	if cfg.EnableWebxdc && cfg.Domain != "" && cfg.WebxdcBaseDomain != "" && cfg.WebxdcDNSAck {
		configYAML.Webxdc.Enabled = true
		configYAML.Webxdc.BaseDomain = cfg.WebxdcBaseDomain
		configYAML.Webxdc.UploadPolicy = "owner_mod"
	} else {
		configYAML.Webxdc.Enabled = false
	}

	if existingConfig {
		clioutput.Println("➜ Existing", etcConfigPath, "found — leaving it unchanged")
		clioutput.Println("  Use --fresh to replace config, secrets, and data.")
		clioutput.Println("  Use `bedrud update --self` to upgrade the binary in place.")
		cfg.PreservedConfig = true
	} else {
		configData, err := yaml.Marshal(&configYAML)
		if err != nil {
			return fmt.Errorf("failed to marshal config.yaml: %w", err)
		}
		wrote, err := writeFileUnlessExists(etcConfigPath, configData, 0o600)
		if err != nil {
			return fmt.Errorf("failed to write config.yaml: %w", err)
		}
		if wrote {
			_ = runChown("bedrud:bedrud", etcConfigPath)
		} else {
			cfg.PreservedConfig = true
		}
	}

	// 3. Create LiveKit Config
	if !isExternalLK {
		turnDomain := hostForLK
		if hasSeparateLKDomain {
			turnDomain = cfg.LKDomain
		}

		lkBindAddr := loopbackIPv4
		if hasSeparateLKDomain {
			lkBindAddr = "0.0.0.0"
		}

		var lkYAML livekit.ConfigYAML
		lkPort, err := strconv.Atoi(cfg.LKPort)
		if err != nil || lkPort < 1 || lkPort > 65535 {
			return fmt.Errorf("invalid livekit port %q: must be 1-65535", cfg.LKPort)
		}
		lkYAML.Port = lkPort
		lkYAML.BindAddresses = []string{lkBindAddr}
		lkYAML.Keys = map[string]string{apiKey: apiSecret}
		lkTcpPort, err := strconv.Atoi(cfg.LKTcpPort)
		if err != nil || lkTcpPort < 1 || lkTcpPort > 65535 {
			return fmt.Errorf("invalid livekit TCP port %q: must be 1-65535", cfg.LKTcpPort)
		}
		lkYAML.RTC.TCPPort = lkTcpPort
		lkYAML.RTC.UseExternalIP = false
		lkYAML.RTC.NodeIP = lkNodeIP

		if cfg.LKUDPPortRangeStart != "" && cfg.LKUDPPortRangeEnd != "" {
			prStart, err := strconv.Atoi(cfg.LKUDPPortRangeStart)
			if err != nil || prStart < 1 || prStart > 65535 {
				return fmt.Errorf("invalid livekit UDP port range start %q: must be 1-65535", cfg.LKUDPPortRangeStart)
			}
			prEnd, err := strconv.Atoi(cfg.LKUDPPortRangeEnd)
			if err != nil || prEnd < 1 || prEnd > 65535 {
				return fmt.Errorf("invalid livekit UDP port range end %q: must be 1-65535", cfg.LKUDPPortRangeEnd)
			}
			lkYAML.RTC.PortRangeStart = prStart
			lkYAML.RTC.PortRangeEnd = prEnd
		} else {
			lkUdpPort, err := strconv.Atoi(cfg.LKUdpPort)
			if err != nil || lkUdpPort < 1 || lkUdpPort > 65535 {
				return fmt.Errorf("invalid livekit UDP port %q: must be 1-65535", cfg.LKUdpPort)
			}
			lkYAML.RTC.UDPPort = lkUdpPort
		}
		lkYAML.TURN.Enabled = true
		lkYAML.TURN.Domain = turnDomain
		lkYAML.TURN.UDPPort = 3478
		if cfg.EnableTLS {
			lkYAML.TURN.TLSPort = 5349
			lkYAML.TURN.CertFile = certFile
			lkYAML.TURN.KeyFile = keyFile
		}
		lkYAML.Logging.JSON = true
		lkYAML.Logging.Level = "debug"

		lkExists, err := fileExists(etcLivekitPath)
		if err != nil {
			return fmt.Errorf("stat %s: %w", etcLivekitPath, err)
		}
		if lkExists {
			clioutput.Println("➜ Existing", etcLivekitPath, "found — leaving it unchanged")
			cfg.PreservedLiveKit = true
		} else if existingConfig {
			// New livekit.yaml would get freshly generated keys that do not
			// match the preserved config.yaml — skip rather than desync.
			clioutput.Println("➜ Skipping", etcLivekitPath, "(would not match preserved config secrets)")
			cfg.PreservedLiveKit = true
		} else {
			lkData, err := yaml.Marshal(&lkYAML)
			if err != nil {
				return fmt.Errorf("failed to marshal livekit.yaml: %w", err)
			}
			wrote, err := writeFileUnlessExists(etcLivekitPath, lkData, 0o600)
			if err != nil {
				return fmt.Errorf("failed to write livekit.yaml: %w", err)
			}
			if wrote {
				_ = runChown("bedrud:bedrud", etcLivekitPath)
			} else {
				cfg.PreservedLiveKit = true
			}
		}
	}

	// Self-signed only when not using ACME (HTTP-01 or Cloudflare DNS-01 obtain certs at runtime).
	if cfg.EnableTLS && cfg.CertPath == "" && cfg.KeyPath == "" && !configYAML.Server.UseACME {
		cp, kp := etcDir+"/cert.pem", etcDir+"/key.pem"
		if _, err := os.Stat(cp); os.IsNotExist(err) {
			hosts := []string{"localhost", loopbackIPv4, loopbackIPv6}
			if cfg.OverrideIP != "" && cfg.OverrideIP != loopbackIPv4 && cfg.OverrideIP != "localhost" {
				hosts = append(hosts, cfg.OverrideIP)
			}
			if cfg.Domain != "" {
				hosts = append(hosts, cfg.Domain)
			}
			algo := utils.KeyAlgorithm(cfg.CertAlgorithm)
			if algo == "" {
				algo = utils.KeyEd25519
			}
			if err := utils.GenerateSelfSignedCertWithAlgo(cp, kp, algo, hosts...); err != nil {
				return fmt.Errorf("failed to generate self-signed cert: %w", err)
			}
		}
	}

	// 4. Detect init system and install services
	if err := refreshServices(bedrudBin, isExternalLK); err != nil {
		return err
	}

	// Record installed version when known (CLI may set InstallConfig.Version).
	if cfg.Version != "" {
		if err := writeInstalledVersion(cfg.Version); err != nil {
			clioutput.Printf("⚠ Warning: could not write version file: %v\n", err)
		}
	}

	if err := installDocExamples(); err != nil {
		clioutput.Printf("⚠ Warning: could not write doc examples: %v\n", err)
	} else {
		clioutput.Println("➜ Doc examples:", docExamplesDir)
	}

	if err := installCLIDocs(); err != nil {
		clioutput.Printf("⚠ Warning: could not install man page / shell completions: %v\n", err)
	} else {
		clioutput.Println("➜ Man page and shell completions installed (bash, zsh, fish)")
		clioutput.Println("  man", binaryNameFromArgv())
	}

	clioutput.Println("\n✓ Installation complete!")
	clioutput.Println("--------------------------------------------------")
	if cfg.PreservedConfig {
		clioutput.Println("Existing configuration was left unchanged.")
		clioutput.Println("  Config:  ", etcConfigPath, "(preserved)")
		if !isExternalLK {
			if cfg.PreservedLiveKit {
				clioutput.Println("  LiveKit: ", etcLivekitPath, "(preserved)")
			}
		}
		clioutput.Println("Replace everything with: sudo bedrud install --fresh")
		clioutput.Println("Upgrade in place with:   sudo bedrud update --self")
	} else {
		clioutput.Println("Sensitive credentials were generated and written to configuration files.")
		clioutput.Println("For security, secrets are not displayed in console output.")
	}
	clioutput.Println("--------------------------------------------------")

	accessURL := fmt.Sprintf("%s://%s:%s", protocol, cfg.OverrideIP, cfg.Port)
	if cfg.Port == "443" || cfg.Port == "80" {
		accessURL = fmt.Sprintf("%s://%s", protocol, cfg.OverrideIP)
	}
	clioutput.Println("  Access URL: ", accessURL)
	if cfg.Domain != "" {
		clioutput.Println("  Domain URL: ", endpoints.FrontendURL)
	}
	if cfg.EnableWebxdc && configYAML.Webxdc.Enabled {
		clioutput.Println("  WebXDC:          enabled (experimental)")
		clioutput.Println("  WebXDC base:     ", cfg.WebxdcBaseDomain)
		clioutput.Println("  WebXDC DNS:      *."+cfg.WebxdcBaseDomain, "→ MUST point to this server / reverse proxy")
		clioutput.Println("  WebXDC TLS:      cert MUST cover *." + cfg.WebxdcBaseDomain)
	} else {
		clioutput.Println("  WebXDC:          disabled")
	}
	clioutput.Println("  LiveKit Host:", livekitPublicHost)
	if !isExternalLK {
		displayNodeIP := lkNodeIP
		if displayNodeIP == "" {
			displayNodeIP = cfg.OverrideIP
		}
		if displayNodeIP != cfg.OverrideIP {
			clioutput.Println("  LiveKit NodeIP:", displayNodeIP, "(different from server — set via --lk-ip)")
		}
		if cfg.LKUDPPortRangeStart != "" && cfg.LKUDPPortRangeEnd != "" {
			clioutput.Println("  LiveKit UDP range:", cfg.LKUDPPortRangeStart+"-"+cfg.LKUDPPortRangeEnd)
		}
	}
	return nil
}

func promptConfig(r io.Reader, w io.Writer, cfg *InstallConfig) {
	fmt.Fprintln(w, "\n--- Bedrud Configuration ---")

	if cfg.OverrideIP == "" {
		detectedIP := getLocalIP()
		fmt.Fprintf(w, "➜ Detect IP address [%s]: ", detectedIP)
		var inputIP string
		_, _ = fmt.Fscanln(r, &inputIP)

		if inputIP != "" {
			cfg.OverrideIP = inputIP
		} else {
			cfg.OverrideIP = detectedIP
		}
	}

	if cfg.Domain == "" {
		fmt.Fprintf(w, "➜ Enter Domain (leave empty for IP-only): ")
		_, _ = fmt.Fscanln(r, &cfg.Domain)
	}

	if cfg.Domain != "" {
		if cfg.Email == "" {
			fmt.Fprintf(w, "➜ Enter Email for Let's Encrypt: ")
			_, _ = fmt.Fscanln(r, &cfg.Email)
		}
		if cfg.Email != "" && !cfg.DisableTLS {
			cfg.EnableTLS = true
		}
	}

	if cfg.CertPath != "" && cfg.KeyPath != "" && !cfg.DisableTLS {
		cfg.EnableTLS = true
	}

	if cfg.SelfSigned && !cfg.DisableTLS {
		cfg.EnableTLS = true
	}

	if !cfg.EnableTLS && cfg.Email == "" && !cfg.DisableTLS && !cfg.SelfSigned {
		fmt.Fprintf(w, "➜ Enable Self-Signed TLS? [Y/n]: ")
		var secure string
		_, _ = fmt.Fscanln(r, &secure)
		if secure == "" || secure == "y" || secure == "Y" {
			cfg.EnableTLS = true
		}
	}

	// Experimental WebXDC — domain required (not IP-only)
	if cfg.Domain == "" {
		fmt.Fprintln(w, "  WebXDC: skipped (requires a domain name; not available on IP-only installs)")
		cfg.EnableWebxdc = false
	} else if !cfg.EnableWebxdc {
		fmt.Fprintf(w, "➜ Enable experimental WebXDC mini-apps in meetings? [y/N]:\n")
		fmt.Fprintf(w, "  (Requires DNS *.<baseDomain> → this server/proxy, and a wildcard TLS cert)\n  ")
		var yn string
		_, _ = fmt.Fscanln(r, &yn)
		if yn == "y" || yn == "Y" || yn == "yes" {
			cfg.EnableWebxdc = true
		}
	}
	if cfg.EnableWebxdc && cfg.Domain != "" {
		if cfg.WebxdcBaseDomain == "" {
			cfg.WebxdcBaseDomain = "wx." + cfg.Domain
			fmt.Fprintf(w, "➜ WebXDC base domain [%s]: ", cfg.WebxdcBaseDomain)
			var bd string
			_, _ = fmt.Fscanln(r, &bd)
			if strings.TrimSpace(bd) != "" {
				cfg.WebxdcBaseDomain = strings.TrimSpace(bd)
			}
		}
		fmt.Fprintln(w, "")
		fmt.Fprintln(w, "╔══════════════════════════════════════════════════════════════════╗")
		fmt.Fprintln(w, "║  WebXDC — REQUIRED DNS (do this now)                             ║")
		fmt.Fprintln(w, "╠══════════════════════════════════════════════════════════════════╣")
		fmt.Fprintf(w, "║  Add wildcard DNS:  *.%s\n", cfg.WebxdcBaseDomain)
		fmt.Fprintln(w, "║  → same IP / target as your main Bedrud domain                   ║")
		fmt.Fprintf(w, "║  TLS must cover:    *.%s\n", cfg.WebxdcBaseDomain)
		fmt.Fprintln(w, "║  Without this, mini-apps will not load.                          ║")
		fmt.Fprintln(w, "╚══════════════════════════════════════════════════════════════════╝")
		if !cfg.WebxdcDNSAck {
			fmt.Fprintf(w, "➜ Confirm: I will (or already did) point *.%s at this server/proxy [y/N]: ", cfg.WebxdcBaseDomain)
			var ack string
			_, _ = fmt.Fscanln(r, &ack)
			if ack != "y" && ack != "Y" && ack != "yes" {
				fmt.Fprintln(w, "  WebXDC left disabled (DNS not acknowledged).")
				cfg.EnableWebxdc = false
			} else {
				cfg.WebxdcDNSAck = true
			}
		}
		// Wildcard TLS: free via Cloudflare DNS-01 (Let's Encrypt)
		if cfg.EnableWebxdc && cfg.WebxdcDNSAck {
			promptCloudflareACME(r, w, cfg)
		}
	}
}

// promptCloudflareACME asks whether to use Cloudflare DNS-01 for free
// wildcard certificates (*.baseDomain and apex). Token needs Zone:DNS:Edit.
func promptCloudflareACME(r io.Reader, w io.Writer, cfg *InstallConfig) {
	if cfg.CloudflareAPIToken != "" {
		cfg.PreferCloudflareACME = true
		return
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "╔══════════════════════════════════════════════════════════════════╗")
	fmt.Fprintln(w, "║  WebXDC TLS — free wildcard cert (Let's Encrypt DNS-01)          ║")
	fmt.Fprintln(w, "╠══════════════════════════════════════════════════════════════════╣")
	fmt.Fprintln(w, "║  HTTP-01 cannot issue *.domain. Cloudflare DNS-01 can.           ║")
	fmt.Fprintln(w, "║  Create a token: Cloudflare → My Profile → API Tokens            ║")
	fmt.Fprintln(w, "║  Permissions: Zone → DNS → Edit  (+ Zone → Zone → Read)          ║")
	fmt.Fprintln(w, "║  Zone Resources: Include → Specific zone → your domain           ║")
	fmt.Fprintln(w, "╚══════════════════════════════════════════════════════════════════╝")
	fmt.Fprintf(w, "➜ Use Cloudflare for automatic wildcard TLS (*.%s)? [Y/n]: ", cfg.WebxdcBaseDomain)
	var yn string
	_, _ = fmt.Fscanln(r, &yn)
	if yn == "n" || yn == "N" || yn == "no" {
		fmt.Fprintln(w, "  Skipping Cloudflare DNS-01. HTTPS for mini-apps will use per-host")
		fmt.Fprintln(w, "  ACME HTTP-01 certs on first visit (or provide certs yourself).")
		return
	}
	// default yes
	if cfg.Email == "" {
		fmt.Fprintf(w, "➜ Email for Let's Encrypt account: ")
		_, _ = fmt.Fscanln(r, &cfg.Email)
	}
	fmt.Fprintf(w, "➜ Cloudflare API token: ")
	var token string
	_, _ = fmt.Fscanln(r, &token)
	token = strings.TrimSpace(token)
	if token == "" {
		fmt.Fprintln(w, "  Empty token — Cloudflare DNS-01 not configured.")
		return
	}
	cfg.CloudflareAPIToken = token
	cfg.PreferCloudflareACME = true
	cfg.EnableTLS = true
	fmt.Fprintln(w, "  Cloudflare DNS-01 will issue certs for:")
	fmt.Fprintf(w, "    %s  and  *.%s\n", cfg.Domain, cfg.Domain)
	if cfg.WebxdcBaseDomain != "" && cfg.WebxdcBaseDomain != cfg.Domain {
		fmt.Fprintf(w, "    %s  and  *.%s\n", cfg.WebxdcBaseDomain, cfg.WebxdcBaseDomain)
	}
}

func createBedrudUser() error {
	// Check if user exists
	if _, err := exec.Command("getent", "passwd", "bedrud").Output(); err == nil {
		return nil // Already exists
	}

	// Create system user: no-login, home at /var/lib/bedrud
	cmd := exec.Command("useradd", "-r", "-s", "/usr/sbin/nologin", "-d", varLibDir, "bedrud")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to create bedrud user: %s %w", string(out), err)
	}
	return nil
}

func getLocalIP() string {
	// 1. Try to get public IP first
	client := &http.Client{
		Timeout: 3 * time.Second,
	}
	resp, err := client.Get("https://ifconfig.me")
	if err == nil {
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err == nil {
			ip := strings.TrimSpace(string(body))
			if net.ParseIP(ip) != nil {
				return ip
			}
		}
	}

	// 2. Fallback to local interface
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return loopbackIPv4
}

func LinuxUninstall() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("only linux is supported")
	}

	clioutput.Println("\n--- Bedrud Uninstallation ---")
	clioutput.Println("➜ Stopping and disabling services...")

	svcs := []string{"bedrud", "livekit"}

	stopAllInitSystems(svcs)
	disableAllInitSystems(svcs)

	clioutput.Println("➜ Removing service files...")
	cleanupAllServiceFiles()

	// Remove binaries
	clioutput.Println("➜ Removing binaries...")
	var errs []error
	if err := os.Remove(binaryLocalPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("failed to remove %s: %w", binaryLocalPath, err))
	}
	if err := os.Remove("/tmp/bedrud"); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("failed to remove /tmp/bedrud: %w", err))
	}
	if err := os.Remove("/tmp/bedrud-livekit-server"); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("failed to remove /tmp/bedrud-livekit-server: %w", err))
	}

	// Remove PID files
	for _, svc := range svcs {
		pidFile := fmt.Sprintf("/var/run/%s.pid", svc)
		if err := os.Remove(pidFile); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("failed to remove %s: %w", pidFile, err))
		}
	}

	// Remove config and data
	clioutput.Println("➜ Removing configurations and data...")
	if err := os.RemoveAll(etcDir); err != nil {
		errs = append(errs, fmt.Errorf("failed to remove %s: %w", etcDir, err))
	}
	if err := os.RemoveAll(varLibDir); err != nil {
		errs = append(errs, fmt.Errorf("failed to remove %s: %w", varLibDir, err))
	}
	if err := os.RemoveAll(varLogDir); err != nil {
		errs = append(errs, fmt.Errorf("failed to remove %s: %w", varLogDir, err))
	}
	if err := removeDocTree(); err != nil {
		errs = append(errs, err)
	}
	if err := removeCLIDocs(); err != nil {
		errs = append(errs, err)
	}

	if _, err := exec.Command("getent", "passwd", "bedrud").Output(); err == nil {
		clioutput.Println("➜ Removing bedrud system user...")
		if out, err := exec.Command("userdel", "-r", "bedrud").CombinedOutput(); err != nil {
			clioutput.Printf("⚠ Warning: failed to remove bedrud user: %s %v\n", string(out), err)
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	clioutput.Println("✓ Uninstallation complete!")
	return nil
}
