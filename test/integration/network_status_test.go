//go:build integration

package integration_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/blackbirdworks/gopowerwall/powerwall"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
)

func writeIntegrationRSAKey(t *testing.T) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	der := x509.MarshalPKCS1PrivateKey(key)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der})
	path := filepath.Join(t.TempDir(), "tedapi_rsa_private.pem")
	require.NoError(t, os.WriteFile(path, pemBytes, 0o600))

	return path
}

// TestGatewayNetworkStatusFakeGateway exercises Powerwall.NetworkStatus end to end
// against a fake TLS gateway over both WiFi TEDAPI and signed v1r LAN modes.
func TestGatewayNetworkStatusFakeGateway(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name   string
		useV1r bool
	}

	netResp := &combined.CommonAPIGetNetworkingStatusResponse{
		WifiConfig: &combined.WifiConfig{
			Ssid:         "IntegrationSSID",
			SecurityType: combined.WifiNetworkSecurityType_WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL,
		},
		Wifi: &combined.NetworkInterface{
			MacAddress:        []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF},
			Enabled:           true,
			ActiveRoute:       true,
			DeviceState:       combined.NetworkDeviceState_NETWORK_DEVICE_STATE_READY,
			DeviceStateReason: combined.NetworkDeviceStateReason_NETWORK_DEVICE_STATE_REASON_NONE,
			ConnectivityStatus: &combined.NetworkConnectivityStatus{
				ConnectedPhysical: true,
				ConnectedInternet: true,
				ConnectedTesla:    true,
				Rssi: &combined.Rssi{
					SignalStrengthPercent: wrapperspb.UInt32(72),
				},
			},
		},
	}

	for _, tc := range []testCase{
		{name: "WiFi TEDAPI mode", useV1r: false},
		{name: "signed v1r LAN mode", useV1r: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("DIN-INTEG-1"))
				case "/tedapi/v1":
					b, err := proto.Marshal(&combined.Message{
						Message: &combined.MessageEnvelope{
							Payload: &combined.MessageEnvelope_Common{
								Common: &combined.CommonMessages{
									Message: &combined.CommonMessages_GetNetworkingStatusResponse{
										GetNetworkingStatusResponse: netResp,
									},
								},
							},
						},
						Tail: &combined.Tail{Value: 1},
					})
					assert.NoError(t, err)
					_, _ = w.Write(b)
				case "/tedapi/v1r":
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					var req combined.RoutableMessage
					assert.NoError(t, proto.Unmarshal(body, &req))

					envBytes, err := proto.Marshal(&combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Common{
							Common: &combined.CommonMessages{
								Message: &combined.CommonMessages_GetNetworkingStatusResponse{
									GetNetworkingStatusResponse: netResp,
								},
							},
						},
					})
					assert.NoError(t, err)
					respBytes, err := proto.Marshal(&combined.RoutableMessage{
						Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
							ProtobufMessageAsBytes: envBytes,
						},
					})
					assert.NoError(t, err)
					_, _ = w.Write(respBytes)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			opts := []powerwall.Option{
				powerwall.WithHost(srv.Listener.Addr().String()),
				powerwall.WithGwPwd("gwpwd"),
				powerwall.WithCloudMode(false),
				powerwall.WithCacheFile(filepath.Join(t.TempDir(), ".powerwall")),
			}
			if tc.useV1r {
				opts = append(opts, powerwall.WithRSAKeyPath(writeIntegrationRSAKey(t)))
			}

			pw, err := powerwall.New(t.Context(), opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = pw.Close(t.Context()) })

			summary, err := pw.NetworkStatus(t.Context(), false, false)
			require.NoError(t, err)
			require.NotNil(t, summary.Wifi)
			assert.Nil(t, summary.WifiConfig)
			assert.Equal(t, uint32(72), *summary.Wifi.SignalStrengthPercent)

			detailed, err := pw.NetworkStatus(t.Context(), true, false)
			require.NoError(t, err)
			require.NotNil(t, detailed.WifiConfig)
			assert.Equal(t, "IntegrationSSID", *detailed.WifiConfig.SSID)
			assert.Equal(t, "aa:bb:cc:dd:ee:ff", *detailed.Wifi.MACAddress)
		})
	}
}
