package tedapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
	"github.com/blackbirdworks/gopowerwall/powerwall/tedapi"
)

func TestFormatIPv4(t *testing.T) {
	t.Parallel()

	type testCase struct {
		want  *string
		name  string
		value uint32
	}

	ipStr := "192.168.1.2"
	gwStr := "10.0.0.1"

	for _, tc := range []testCase{
		{name: "zero returns nil", value: 0, want: nil},
		{name: "192.168.1.2", value: 0xC0A80102, want: &ipStr},
		{name: "10.0.0.1", value: 0x0A000001, want: &gwStr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tedapi.FormatIPv4(tc.value)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFormatMAC(t *testing.T) {
	t.Parallel()

	type testCase struct {
		want  *string
		name  string
		value []byte
	}

	macStr := "aa:bb:cc:01:02:ff"

	for _, tc := range []testCase{
		{name: "nil returns nil", value: nil, want: nil},
		{name: "empty returns nil", value: []byte{}, want: nil},
		{name: "six octets formatted lowercase hex", value: []byte{0xAA, 0xBB, 0xCC, 0x01, 0x02, 0xFF}, want: &macStr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tedapi.FormatMAC(tc.value)
			assert.Equal(t, tc.want, got)
		})
	}
}

func sampleNetworkingStatusProto() *combined.CommonAPIGetNetworkingStatusResponse {
	return &combined.CommonAPIGetNetworkingStatusResponse{
		WifiConfig: &combined.WifiConfig{
			Ssid:         "MyHomeWifi",
			SecurityType: combined.WifiNetworkSecurityType_WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL,
		},
		Wifi: &combined.NetworkInterface{
			MacAddress:        []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0x01},
			Enabled:           true,
			ActiveRoute:       true,
			DeviceState:       combined.NetworkDeviceState_NETWORK_DEVICE_STATE_READY,
			DeviceStateReason: combined.NetworkDeviceStateReason_NETWORK_DEVICE_STATE_REASON_NONE,
			Ipv4Config: &combined.NetworkInterfaceIPv4Config{
				DhcpEnabled: true,
				Address:     0xC0A80132,
				SubnetMask:  0xFFFFFF00,
				Gateway:     0xC0A80101,
				Dns:         []uint32{0x01010101, 0, 0x08080808},
			},
			ConnectivityStatus: &combined.NetworkConnectivityStatus{
				ConnectedPhysical: true,
				ConnectedInternet: true,
				ConnectedTesla:    true,
				Rssi: &combined.Rssi{
					Value:                 0,
					SignalStrengthPercent: wrapperspb.UInt32(58),
				},
			},
		},
		Eth: &combined.NetworkInterface{
			Enabled:           true,
			ActiveRoute:       false,
			DeviceState:       combined.NetworkDeviceState(99),
			DeviceStateReason: combined.NetworkDeviceStateReason(77),
			ConnectivityStatus: &combined.NetworkConnectivityStatus{
				Rssi: &combined.Rssi{
					Value:                 -55,
					SignalStrengthPercent: wrapperspb.UInt32(0),
				},
				Snr: wrapperspb.Int32(0),
			},
		},
	}
}

func TestNetworkStatusFromProto(t *testing.T) {
	t.Parallel()

	type testCase struct {
		resp   *combined.CommonAPIGetNetworkingStatusResponse
		verify func(t *testing.T, got *models.NetworkStatus)
		name   string
	}

	for _, tc := range []testCase{
		{
			name: "nil response returns nil",
			resp: nil,
			verify: func(t *testing.T, got *models.NetworkStatus) {
				t.Helper()
				assert.Nil(t, got)
			},
		},
		{
			name: "normalizes interfaces, unknown enums, zero wrappers, and filters zero DNS",
			resp: sampleNetworkingStatusProto(),
			verify: func(t *testing.T, got *models.NetworkStatus) {
				t.Helper()
				require.NotNil(t, got)
				assert.Equal(t, []string{"wifi", "eth"}, got.Interfaces())

				require.NotNil(t, got.Wifi)
				assert.True(t, got.Wifi.Enabled)
				assert.True(t, got.Wifi.ActiveRoute)
				require.NotNil(t, got.Wifi.SignalStrengthPercent)
				assert.Equal(t, uint32(58), *got.Wifi.SignalStrengthPercent)
				assert.Nil(t, got.Wifi.RSSI)
				assert.Nil(t, got.Wifi.SNR)
				assert.Equal(t, "NETWORK_DEVICE_STATE_READY", got.Wifi.DeviceState)
				assert.Equal(t, "NETWORK_DEVICE_STATE_REASON_NONE", got.Wifi.DeviceStateReason)
				require.NotNil(t, got.Wifi.MACAddress)
				assert.Equal(t, "aa:bb:cc:dd:ee:01", *got.Wifi.MACAddress)
				require.NotNil(t, got.Wifi.IPv4)
				assert.Equal(t, []string{"1.1.1.1", "8.8.8.8"}, got.Wifi.IPv4.DNS)

				require.NotNil(t, got.Eth)
				assert.Equal(t, "UNKNOWN (99)", got.Eth.DeviceState)
				assert.Equal(t, "UNKNOWN (77)", got.Eth.DeviceStateReason)
				require.NotNil(t, got.Eth.SignalStrengthPercent)
				assert.Equal(t, uint32(0), *got.Eth.SignalStrengthPercent)
				require.NotNil(t, got.Eth.RSSI)
				assert.Equal(t, int32(-55), *got.Eth.RSSI)
				require.NotNil(t, got.Eth.SNR)
				assert.Equal(t, int32(0), *got.Eth.SNR)

				assert.Nil(t, got.GSM)
				require.NotNil(t, got.WifiConfig)
				require.NotNil(t, got.WifiConfig.SSID)
				assert.Equal(t, "MyHomeWifi", *got.WifiConfig.SSID)
			},
		},
		{
			name: "reserved wifi password wire field 2 is never parsed or serialized",
			resp: func() *combined.CommonAPIGetNetworkingStatusResponse {
				rawCfg := protowire.AppendTag(nil, 1, protowire.BytesType)
				rawCfg = protowire.AppendString(rawCfg, "TestSSID")
				rawCfg = protowire.AppendTag(rawCfg, 2, protowire.BytesType)
				rawCfg = protowire.AppendString(rawCfg, "SuperSecretPassword123")
				rawCfg = protowire.AppendTag(rawCfg, 3, protowire.VarintType)
				rawCfg = protowire.AppendVarint(rawCfg, 3)

				rawResp := protowire.AppendTag(nil, 1, protowire.BytesType)
				rawResp = protowire.AppendBytes(rawResp, rawCfg)

				var parsed combined.CommonAPIGetNetworkingStatusResponse
				require.NoError(t, proto.Unmarshal(rawResp, &parsed))

				return &parsed
			}(),
			verify: func(t *testing.T, got *models.NetworkStatus) {
				t.Helper()
				require.NotNil(t, got)
				detailed := got.Clone(true)
				b, err := json.Marshal(detailed)
				require.NoError(t, err)
				assert.Contains(t, string(b), "TestSSID")
				assert.NotContains(t, string(b), "SuperSecretPassword123")
				assert.NotContains(t, got.String(), "SuperSecretPassword123")
				assert.NotContains(t, got.LogValue().String(), "SuperSecretPassword123")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tedapi.NetworkStatusFromProto(tc.resp)
			tc.verify(t, got)
		})
	}
}

func TestGetNetworkStatusTransportsAndCache(t *testing.T) {
	t.Parallel()

	type testCase struct {
		run  func(t *testing.T)
		name string
	}

	statusEnv := &combined.MessageEnvelope{
		Payload: &combined.MessageEnvelope_Common{
			Common: &combined.CommonMessages{
				Message: &combined.CommonMessages_GetNetworkingStatusResponse{
					GetNetworkingStatusResponse: sampleNetworkingStatusProto(),
				},
			},
		},
	}

	for _, tc := range []testCase{
		{
			name: "WiFi basic auth transport caches and serves both summary and details",
			run: func(t *testing.T) {
				t.Helper()

				var calls atomic.Int32
				handler := func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var req combined.Message
					body := readAllRequest(t, r)
					assert.NoError(t, proto.Unmarshal(body, &req))
					assert.NotNil(t, req.GetMessage().GetCommon().GetGetNetworkingStatusRequest())

					respBytes, err := proto.Marshal(&combined.Message{
						Message: statusEnv,
						Tail:    &combined.Tail{Value: 1},
					})
					assert.NoError(t, err)
					_, _ = w.Write(respBytes)
				}

				srv := newTLSServer(t, handler)
				c := newLegacyClient(hostOf(srv))
				t.Cleanup(c.Close)

				summary, err := c.GetNetworkStatus(t.Context(), false, false)
				require.NoError(t, err)
				assert.Nil(t, summary.WifiConfig)
				assert.Nil(t, summary.Wifi.MACAddress)
				assert.Equal(t, int32(1), calls.Load())

				// Cache hit serves details without another gateway call.
				detailed, err := c.GetNetworkStatus(t.Context(), false, true)
				require.NoError(t, err)
				require.NotNil(t, detailed.WifiConfig)
				assert.Equal(t, "MyHomeWifi", *detailed.WifiConfig.SSID)
				require.NotNil(t, detailed.Wifi.MACAddress)
				assert.Equal(t, int32(1), calls.Load())

				// Force bypasses cache.
				_, err = c.GetNetworkStatus(t.Context(), true, false)
				require.NoError(t, err)
				assert.Equal(t, int32(2), calls.Load())
			},
		},
		{
			name: "v1r transport succeeds with bare MessageEnvelope",
			run: func(t *testing.T) {
				t.Helper()

				handler := func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/login/Basic":
						_, _ = w.Write([]byte(`{"token":"tok"}`))
					case "/tedapi/din":
						_, _ = w.Write([]byte("din-pw3"))
					case "/tedapi/v1r":
						readRoutableEnvelope(t, r)
						writeRoutableEnvelope(t, w, statusEnv)
					}
				}
				srv := newTLSServer(t, handler)
				host := hostOf(srv)
				v1r := newV1r(t, host)
				c := newLegacyClient(host)
				c.SetV1rTransport(v1r)
				t.Cleanup(c.Close)

				backend := tedapi.NewBackend(c, v1r)
				ns, err := backend.GetNetworkStatus(t.Context(), false, true)
				require.NoError(t, err)
				require.NotNil(t, ns)
				require.NotNil(t, ns.Wifi)
				assert.Equal(t, "NETWORK_DEVICE_STATE_READY", ns.Wifi.DeviceState)
			},
		},
		{
			name: "gateway error response returns ErrUnexpectedResponse",
			run: func(t *testing.T) {
				t.Helper()

				errEnv := &combined.MessageEnvelope{
					Payload: &combined.MessageEnvelope_Common{
						Common: &combined.CommonMessages{
							Message: &combined.CommonMessages_ErrorResponse{
								ErrorResponse: &combined.CommonAPIErrorResponse{
									Status: &combined.CommandStatus{
										Code:    12,
										Message: "unimplemented",
									},
								},
							},
						},
					},
				}

				handler := func(w http.ResponseWriter, _ *http.Request) {
					b, err := proto.Marshal(&combined.Message{Message: errEnv, Tail: &combined.Tail{Value: 1}})
					assert.NoError(t, err)
					_, _ = w.Write(b)
				}
				srv := newTLSServer(t, handler)
				c := newLegacyClient(hostOf(srv))
				t.Cleanup(c.Close)

				_, err := c.GetNetworkStatus(t.Context(), true, false)
				require.ErrorIs(t, err, models.ErrUnexpectedResponse)
			},
		},
		{
			name: "missing common payload returns ErrUnexpectedResponse",
			run: func(t *testing.T) {
				t.Helper()

				handler := func(w http.ResponseWriter, _ *http.Request) {
					b, err := proto.Marshal(&combined.Message{
						Message: &combined.MessageEnvelope{},
						Tail:    &combined.Tail{Value: 1},
					})
					assert.NoError(t, err)
					_, _ = w.Write(b)
				}
				srv := newTLSServer(t, handler)
				c := newLegacyClient(hostOf(srv))
				t.Cleanup(c.Close)

				_, err := c.GetNetworkStatus(t.Context(), true, false)
				require.ErrorIs(t, err, models.ErrUnexpectedResponse)
			},
		},
		{
			name: "v1r PW2 timeout request fault does not trip LAN failover",
			run: func(t *testing.T) {
				t.Helper()

				handler := func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/login/Basic":
						_, _ = w.Write([]byte(`{"token":"tok"}`))
					case "/tedapi/din":
						_, _ = w.Write([]byte("din-pw2"))
					case "/tedapi/v1r":
						writeRoutableFault(t, w, combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT)
					}
				}
				srv := newTLSServer(t, handler)
				host := hostOf(srv)
				v1r := newV1r(t, host)
				wifiV1r := newV1r(t, host)
				c := newLegacyClient(host)
				c.SetV1rTransport(v1r)
				c.SetWiFiV1rTransport(wifiV1r)
				c.SetFailover(true, true)
				t.Cleanup(c.Close)

				for range 5 {
					_, err := c.GetNetworkStatus(t.Context(), true, false)
					require.ErrorIs(t, err, models.ErrRequestFault)
				}
				assert.False(t, c.IsLANFailed())
				assert.Equal(t, 0, c.LANFailCount())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.run(t)
		})
	}
}

func readAllRequest(t *testing.T, r *http.Request) []byte {
	t.Helper()

	out, err := io.ReadAll(r.Body)
	require.NoError(t, err)

	return out
}
