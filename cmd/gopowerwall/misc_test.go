package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
)

// TestTrivialCommands exercises the commands whose Run method has no branch
// logic: they print version/help text to stdout and always succeed.
func TestTrivialCommands(t *testing.T) {
	t.Parallel()

	type testCase struct {
		run  func(t *testing.T) error
		name string
	}

	for _, tc := range []testCase{
		{
			name: "version command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := VersionCmd{}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "setup command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := SetupCmd{}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "authtoken command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := AuthTokenCmd{}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "cloudcheck command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := CloudCheckCmd{}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "tedapi command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := TedapiCmd{Host: "127.0.0.1"}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "register command",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := RegisterCmd{}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
		{
			name: "register command with authpath",
			run: func(t *testing.T) error {
				t.Helper()
				cmd := RegisterCmd{AuthPath: "/custom/path"}

				return cmd.Run(&Context{Context: t.Context()})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, tc.run(t))
		})
	}
}

func TestRenderNetworkStatus(t *testing.T) {
	t.Parallel()

	type testCase struct {
		status       *models.NetworkStatus
		name         string
		wantExact    string
		wantContains []string
	}

	ssid := "HomeNet"
	mac := "aa:bb:cc:dd:ee:ff"

	for _, tc := range []testCase{
		{
			name:      "nil status renders unavailable message",
			status:    nil,
			wantExact: "unavailable (no network status from gateway)",
		},
		{
			name: "summary status renders wifi eth gsm without wifi_config",
			status: (&models.NetworkStatus{
				Wifi: &models.NetworkInterfaceStatus{
					Enabled:           true,
					DeviceState:       "NETWORK_DEVICE_STATE_READY",
					DeviceStateReason: "NETWORK_DEVICE_STATE_REASON_NONE",
					MACAddress:        &mac,
				},
				WifiConfig: &models.NetworkWifiConfig{
					SSID:         &ssid,
					SecurityType: "WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL",
				},
			}).Clone(false),
			wantContains: []string{`"wifi"`, `"eth": null`, `"gsm": null`, `"NETWORK_DEVICE_STATE_READY"`},
		},
		{
			name: "detailed status renders mac_address and wifi_config",
			status: (&models.NetworkStatus{
				Wifi: &models.NetworkInterfaceStatus{
					Enabled:           true,
					DeviceState:       "NETWORK_DEVICE_STATE_READY",
					DeviceStateReason: "NETWORK_DEVICE_STATE_REASON_NONE",
					MACAddress:        &mac,
				},
				WifiConfig: &models.NetworkWifiConfig{
					SSID:         &ssid,
					SecurityType: "WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL",
				},
			}).Clone(true),
			wantContains: []string{`"wifi_config"`, `"HomeNet"`, `"aa:bb:cc:dd:ee:ff"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := renderNetworkStatus(tc.status)
			if tc.wantExact != "" {
				assert.Equal(t, tc.wantExact, got)

				return
			}
			for _, sub := range tc.wantContains {
				assert.Contains(t, got, sub)
			}
		})
	}
}

func TestTedapiCmdNetworkFlag(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name    string
		details bool
	}

	for _, tc := range []testCase{
		{name: "network summary", details: false},
		{name: "network with details", details: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/tedapi/v1" {
					w.WriteHeader(http.StatusNotFound)

					return
				}
				b, err := proto.Marshal(&combined.Message{
					Message: &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Common{
							Common: &combined.CommonMessages{
								Message: &combined.CommonMessages_GetNetworkingStatusResponse{
									GetNetworkingStatusResponse: &combined.CommonAPIGetNetworkingStatusResponse{
										WifiConfig: &combined.WifiConfig{
											Ssid:         "CliSSID",
											SecurityType: combined.WifiNetworkSecurityType_WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL,
										},
										Wifi: &combined.NetworkInterface{
											Enabled:     true,
											MacAddress:  []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
											DeviceState: combined.NetworkDeviceState_NETWORK_DEVICE_STATE_READY,
										},
									},
								},
							},
						},
					},
					Tail: &combined.Tail{Value: 1},
				})
				assert.NoError(t, err)
				_, _ = w.Write(b)
			}))
			t.Cleanup(srv.Close)

			var out bytes.Buffer
			cmd := TedapiCmd{
				Host:    srv.Listener.Addr().String(),
				GwPwd:   "gwpwd",
				Network: true,
				Details: tc.details,
			}
			require.NoError(t, cmd.Run(&Context{Context: t.Context(), Out: &out}))

			var parsed map[string]any
			// Strip leading header lines to decode JSON block.
			idx := bytes.IndexByte(out.Bytes(), '{')
			require.NotEqual(t, -1, idx)
			require.NoError(t, json.Unmarshal(out.Bytes()[idx:], &parsed))
			if tc.details {
				assert.Contains(t, parsed, "wifi_config")
			} else {
				assert.NotContains(t, parsed, "wifi_config")
			}
		})
	}
}
