package models_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/gopowerwall/models"
)

func sampleNetworkStatus() *models.NetworkStatus {
	return &models.NetworkStatus{
		Wifi: &models.NetworkInterfaceStatus{
			Enabled:               true,
			ActiveRoute:           true,
			ConnectedPhysical:     true,
			ConnectedInternet:     true,
			ConnectedTesla:        true,
			SignalStrengthPercent: new(uint32(58)),
			DeviceState:           "NETWORK_DEVICE_STATE_READY",
			DeviceStateReason:     "NETWORK_DEVICE_STATE_REASON_NONE",
			MACAddress:            new("aa:bb:cc:dd:ee:ff"),
			IPv4: &models.NetworkIPv4Config{
				DHCPEnabled: true,
				Address:     new("192.168.1.50"),
				SubnetMask:  new("255.255.255.0"),
				Gateway:     new("192.168.1.1"),
				DNS:         []string{"1.1.1.1", "8.8.8.8"},
			},
		},
		Eth: &models.NetworkInterfaceStatus{
			Enabled:           true,
			DeviceState:       "NETWORK_DEVICE_STATE_INVALID",
			DeviceStateReason: "NETWORK_DEVICE_STATE_REASON_INVALID",
		},
		WifiConfig: &models.NetworkWifiConfig{
			SSID:         new("SecretHomeSSID"),
			SecurityType: "WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL",
		},
	}
}

func TestNetworkStatusJSON(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name           string
		details        bool
		wantWifiConfig bool
		wantMAC        bool
	}

	for _, tc := range []testCase{
		{
			name:           "summary omits identifying fields",
			details:        false,
			wantWifiConfig: false,
			wantMAC:        false,
		},
		{
			name:           "details includes mac ipv4 and wifi_config",
			details:        true,
			wantWifiConfig: true,
			wantMAC:        true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cloned := sampleNetworkStatus().Clone(tc.details)
			b, err := json.Marshal(cloned)
			require.NoError(t, err)

			var decoded map[string]any
			require.NoError(t, json.Unmarshal(b, &decoded))

			assert.Contains(t, decoded, "wifi")
			assert.Contains(t, decoded, "eth")
			assert.Contains(t, decoded, "gsm")
			assert.Nil(t, decoded["gsm"])

			if tc.wantWifiConfig {
				assert.Contains(t, decoded, "wifi_config")
				wc, ok := decoded["wifi_config"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "SecretHomeSSID", wc["ssid"])
				assert.Equal(t, "WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL", wc["security_type"])
			} else {
				assert.NotContains(t, decoded, "wifi_config")
			}

			wifi, ok := decoded["wifi"].(map[string]any)
			require.True(t, ok)
			assert.InEpsilon(t, 58.0, wifi["signal_strength_percent"], 0)
			assert.Nil(t, wifi["rssi"])
			assert.Nil(t, wifi["snr"])

			if tc.wantMAC {
				assert.Equal(t, "aa:bb:cc:dd:ee:ff", wifi["mac_address"])
				ipv4, ipOK := wifi["ipv4"].(map[string]any)
				require.True(t, ipOK)
				assert.Equal(t, "192.168.1.50", ipv4["address"])
			} else {
				assert.NotContains(t, wifi, "mac_address")
				assert.NotContains(t, wifi, "ipv4")
			}
		})
	}
}

func TestNetworkStatusCloneIsolation(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name string
	}

	for _, tc := range []testCase{{name: "mutating clone does not mutate source"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			orig := sampleNetworkStatus()
			copyDetailed := orig.Clone(true)
			copyDetailed.Wifi.IPv4.DNS[0] = "9.9.9.9"
			*copyDetailed.Wifi.MACAddress = "00:00:00:00:00:00"
			*copyDetailed.WifiConfig.SSID = "Mutated"

			assert.Equal(t, "1.1.1.1", orig.Wifi.IPv4.DNS[0])
			assert.Equal(t, "aa:bb:cc:dd:ee:ff", *orig.Wifi.MACAddress)
			assert.Equal(t, "SecretHomeSSID", *orig.WifiConfig.SSID)
		})
	}
}

func TestNetworkStatusRedactionAndInterfaces(t *testing.T) {
	t.Parallel()

	type testCase struct {
		status     *models.NetworkStatus
		name       string
		wantIfaces []string
	}

	full := sampleNetworkStatus()
	full.GSM = &models.NetworkInterfaceStatus{RSSI: new(int32(-70))}

	for _, tc := range []testCase{
		{
			name:       "nil status",
			status:     nil,
			wantIfaces: nil,
		},
		{
			name:       "wifi and eth only",
			status:     sampleNetworkStatus(),
			wantIfaces: []string{"wifi", "eth"},
		},
		{
			name:       "all three interfaces",
			status:     full,
			wantIfaces: []string{"wifi", "eth", "gsm"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.wantIfaces, tc.status.Interfaces())
			str := tc.status.String()
			assert.NotContains(t, str, "aa:bb:cc:dd:ee:ff")
			assert.NotContains(t, str, "192.168.1.50")
			assert.NotContains(t, str, "SecretHomeSSID")

			lv := tc.status.LogValue().String()
			assert.NotContains(t, lv, "aa:bb:cc:dd:ee:ff")
			assert.NotContains(t, lv, "192.168.1.50")
			assert.NotContains(t, lv, "SecretHomeSSID")
		})
	}
}
