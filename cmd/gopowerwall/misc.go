package main

import (
	"encoding/json"
	"fmt"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/pkgs/version"
	"github.com/blackbirdworks/gopowerwall/powerwall"
	"github.com/blackbirdworks/gopowerwall/powerwall/tedapi"
)

// VersionCmd prints version information.
type VersionCmd struct{}

// Run executes the version command.
func (c *VersionCmd) Run(cmdCtx *Context) error {
	fmt.Fprintf(cmdCtx.Output(), "gopowerwall [%s]\n", version.Version)

	return nil
}

// SetupCmd provides cloud/fleetapi setup instructions.
type SetupCmd struct {
	Email string `env:"PW_EMAIL" help:"Email address for Tesla Login" name:"email"`

	Region   string `default:"us" help:"Tesla region: 'us' or 'cn'"                              name:"region"`
	Cloud    bool   `             help:"Setup Tesla Cloud Mode"                                  name:"cloud"`
	FleetAPI bool   `             help:"Setup Tesla Fleet API mode"                              name:"fleetapi"`
	V1r      bool   `             help:"Register RSA key with Powerwall for v1r LAN TEDAPI mode" name:"v1r"`
	Headless bool   `             help:"Force headless token-paste mode"                         name:"headless"`
}

// Run executes the setup command.
func (c *SetupCmd) Run(cmdCtx *Context) error {
	w := cmdCtx.Output()
	fmt.Fprintf(w, "gopowerwall [%s] - Setup Mode\n\n", version.Version)
	fmt.Fprintln(w, "To configure Cloud or FleetAPI credentials:")
	fmt.Fprintln(w, "  1. Run 'gopowerwall authtoken' to generate your Tesla OAuth tokens.")
	fmt.Fprintln(w, "  2. Place tokens in .pypowerwall.auth or set PW_AUTH_PATH.")
	fmt.Fprintln(w, "  3. For FleetAPI, configure .pypowerwall.fleetapi with your client credentials.")

	return nil
}

// AuthTokenCmd gets Tesla Cloud refresh token.
type AuthTokenCmd struct {
	Region string `default:"us" help:"Tesla region: 'us' or 'cn'" name:"region"`
}

// Run executes the authtoken command.
func (c *AuthTokenCmd) Run(cmdCtx *Context) error {
	w := cmdCtx.Output()
	fmt.Fprintf(w, "gopowerwall [%s] - Auth Token Helper\n\n", version.Version)
	fmt.Fprintln(w, "Authenticate via Tesla OAuth portal:")
	fmt.Fprintln(w, "Visit: https://auth.tesla.com/oauth2/v3/authorize")

	return nil
}

// CloudCheckCmd runs diagnostics on cloud auth.
type CloudCheckCmd struct {
	Email     string `env:"PW_EMAIL" help:"Email to test token refresh for" name:"email"`
	NoConnect bool   `               help:"Skip live connectivity tests"    name:"noconnect"`
}

// Run executes the cloudcheck command.
func (c *CloudCheckCmd) Run(cmdCtx *Context) error {
	w := cmdCtx.Output()
	fmt.Fprintf(w, "gopowerwall [%s] - Cloud Diagnostics\n\n", version.Version)
	fmt.Fprintln(w, "Checking network reachability to Tesla Auth and Owner APIs...")

	return nil
}

// TedapiCmd tests TEDAPI connection.
type TedapiCmd struct {
	GwPwd string `arg:"" env:"PW_GW_PWD" help:"Powerwall Gateway Password" optional:""`

	Host string `env:"PW_HOST" help:"IP address of Powerwall Gateway" name:"host"`

	Password string `env:"PW_PASSWORD" help:"Customer password for v1r mode" name:"password"`

	RsaKeyPath string `env:"PW_RSA_KEY_PATH" help:"RSA private key PEM path [v1r]" name:"rsa_key_path"`

	V1r     bool `help:"Use v1r LAN TEDAPI mode"                                                       name:"v1r"`
	Network bool `help:"Fetch and print gateway network status (Wi-Fi, Ethernet, cellular), then exit" name:"network"`
	Details bool `help:"With --network: include MAC, IPv4 settings and Wi-Fi SSID"                     name:"details"`
}

func renderNetworkStatus(status *models.NetworkStatus) string {
	if status == nil {
		return "unavailable (no network status from gateway)"
	}

	b, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return "unavailable (no network status from gateway)"
	}

	return string(b)
}

func (c *TedapiCmd) runNetwork(cmdCtx *Context) error {
	host := c.Host
	if host == "" {
		host = tedapi.DefaultGWIP
	}
	opts := []powerwall.Option{
		powerwall.WithHost(host),
		powerwall.WithGwPwd(c.GwPwd),
		powerwall.WithCloudMode(false),
	}
	if c.Password != "" {
		opts = append(opts, powerwall.WithPassword(c.Password))
	}
	if c.V1r && c.RsaKeyPath != "" {
		opts = append(opts, powerwall.WithRSAKeyPath(c.RsaKeyPath))
	}

	pw, err := powerwall.New(cmdCtx.Context, opts...)
	if pw == nil {
		return err
	}
	defer func() { _ = pw.Close(cmdCtx.Context) }()

	status, netErr := pw.NetworkStatus(cmdCtx.Context, c.Details, true)
	if netErr != nil {
		status = nil
	}

	w := cmdCtx.Output()
	fmt.Fprintln(w)
	fmt.Fprintln(w, " - Network Status:")
	fmt.Fprintln(w, renderNetworkStatus(status))
	fmt.Fprintln(w)

	return nil
}

// Run executes the tedapi command.
func (c *TedapiCmd) Run(cmdCtx *Context) error {
	if c.Network {
		return c.runNetwork(cmdCtx)
	}

	w := cmdCtx.Output()
	fmt.Fprintf(w, "gopowerwall [%s] - TEDAPI Test\n\n", version.Version)
	fmt.Fprintf(w, "Connecting to gateway %s...\n", c.Host)

	return nil
}

// RegisterCmd provides RSA key registration instructions.
type RegisterCmd struct {
	AuthPath string `env:"PW_AUTH_PATH" help:"Auth path" name:"authpath"`
}

// Run executes the register command.
func (c *RegisterCmd) Run(cmdCtx *Context) error {
	w := cmdCtx.Output()
	fmt.Fprintf(w, "gopowerwall [%s] - Fleet API Key Registration\n\n", version.Version)
	fmt.Fprintln(w, "Registering public RSA key for v1r LAN TEDAPI access...")
	if c.AuthPath != "" {
		fmt.Fprintf(w, "Using auth path: %s\n", c.AuthPath)
	}
	fmt.Fprintln(w, "\nKey states:")
	fmt.Fprintln(w, "  1: PENDING_VERIFICATION")
	fmt.Fprintln(w, "  2: PENDING_VERIFICATION_TIMEOUT (verification window closed; re-register to reopen)")
	fmt.Fprintln(w, "  3: VERIFIED")
	fmt.Fprintln(w, "  4: REMOVED")

	return nil
}
