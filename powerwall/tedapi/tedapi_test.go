package tedapi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/blackbirdworks/gopowerwall/models"
	tedapipb "github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/teslapower"
	"github.com/blackbirdworks/gopowerwall/powerwall/tedapi"
)

const (
	clientTimeout  = 5 * time.Second
	clientCacheTTL = time.Minute
	clientPoolSize = 2
	testGWPassword = "gwpwd"
)

func newLegacyClient(host string) *tedapi.Client {
	return tedapi.NewClient(
		host, testGWPassword, clientTimeout, clientCacheTTL, clientPoolSize,
		models.TEDAPIVersion2024_06, models.AuthModeCookie,
	)
}

// buildLegacyConfigResponse marshals a legacy WiFi TEDAPI Message carrying a
// config.json payload in its Config.Recv.File.Text field.
func buildLegacyConfigResponse(t *testing.T, configJSON string) []byte {
	t.Helper()

	msg := &tedapipb.Message{
		Message: &tedapipb.MessageEnvelope{
			Config: &tedapipb.ConfigType{
				Config: &tedapipb.ConfigType_Recv{
					Recv: &tedapipb.PayloadConfigRecv{
						File: &tedapipb.ConfigString{Text: configJSON},
					},
				},
			},
		},
	}
	data, err := proto.Marshal(msg)
	require.NoError(t, err)

	return data
}

// buildLegacyQueryResponse marshals a legacy WiFi TEDAPI Message carrying a
// GraphQL query result in its Payload.Recv.Text field.
func buildLegacyQueryResponse(t *testing.T, jsonText string) []byte {
	t.Helper()

	msg := &tedapipb.Message{
		Message: &tedapipb.MessageEnvelope{
			Payload: &tedapipb.QueryType{
				Recv: &tedapipb.PayloadString{Text: jsonText},
			},
		},
	}
	data, err := proto.Marshal(msg)
	require.NoError(t, err)

	return data
}

// newLegacyTEDAPIServer serves both config.json reads and GraphQL query
// requests over the legacy /tedapi/v1 WiFi protocol.
// readLegacyMessage decodes the request body as a legacy WiFi TEDAPI Message
// and returns its envelope. Kept out of handler literals since testifylint
// forbids calling require inside an http.HandlerFunc body directly.
func readLegacyMessage(t *testing.T, r *http.Request) *tedapipb.MessageEnvelope {
	t.Helper()

	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)

	var msg tedapipb.Message
	require.NoError(t, proto.Unmarshal(body, &msg))

	return msg.GetMessage()
}

func newLegacyTEDAPIServer(t *testing.T, configJSON, queryJSON string) (string, *int) {
	t.Helper()

	count := 0
	handler := func(w http.ResponseWriter, r *http.Request) {
		count++
		env := readLegacyMessage(t, r)

		switch {
		case env.GetConfig() != nil:
			_, _ = w.Write(buildLegacyConfigResponse(t, configJSON))
		case env.GetPayload() != nil:
			_, _ = w.Write(buildLegacyQueryResponse(t, queryJSON))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	srv := newTLSServer(t, handler)

	return hostOf(srv), &count
}

func TestNewClientDefaultsHost(t *testing.T) {
	t.Parallel()

	const shortTimeout = 300 * time.Millisecond
	c := tedapi.NewClient(
		"", testGWPassword, shortTimeout, clientCacheTTL, clientPoolSize,
		models.TEDAPIVersion2024_06, models.AuthModeCookie,
	)
	require.NotNil(t, c)
	assert.False(t, c.Connect(t.Context()), "an unreachable default host should fail to connect")
}

func TestClientConnectLegacy(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"vin":"abc"}`, `{}`)
		c := newLegacyClient(host)
		assert.True(t, c.Connect(t.Context()))
	})

	t.Run("failure when unreachable", func(t *testing.T) {
		t.Parallel()

		c := newLegacyClient("127.0.0.1:1")
		assert.False(t, c.Connect(t.Context()))
	})
}

func TestClientConnectV1r(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		assert.True(t, c.Connect(t.Context()))
	})

	t.Run("login failure", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		assert.False(t, c.Connect(t.Context()))
	})

	t.Run("get_din failure", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				w.WriteHeader(http.StatusInternalServerError)
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		assert.False(t, c.Connect(t.Context()))
	})
}

func TestPostTEDAPI(t *testing.T) {
	t.Parallel()

	t.Run("plain body is returned as-is", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("plain-response"))
		}
		host := hostOf(newTLSServer(t, handler))
		c := newLegacyClient(host)

		out, err := c.PostTEDAPI(t.Context(), []byte("req"))
		require.NoError(t, err)
		assert.Equal(t, []byte("plain-response"), out)
	})

	t.Run("gzipped body is transparently decompressed", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, err := gz.Write([]byte("decompressed-content"))
		require.NoError(t, err)
		require.NoError(t, gz.Close())

		handler := func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(buf.Bytes())
		}
		host := hostOf(newTLSServer(t, handler))
		c := newLegacyClient(host)

		out, err := c.PostTEDAPI(t.Context(), []byte("req"))
		require.NoError(t, err)
		assert.Equal(t, []byte("decompressed-content"), out)
	})

	t.Run("non-200 status returns ErrUnexpectedStatus", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}
		host := hostOf(newTLSServer(t, handler))
		c := newLegacyClient(host)

		_, err := c.PostTEDAPI(t.Context(), []byte("req"))
		require.ErrorIs(t, err, models.ErrUnexpectedStatus)
	})

	t.Run("context cancellation aborts the request", func(t *testing.T) {
		t.Parallel()

		c := newLegacyClient("127.0.0.1:1")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := c.PostTEDAPI(ctx, []byte("req"))
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestClientGetConfigLegacy(t *testing.T) {
	t.Parallel()

	t.Run("success caches the parsed config", func(t *testing.T) {
		t.Parallel()

		host, calls := newLegacyTEDAPIServer(t, `{"vin":"VIN123","site_info":{"real_mode":"backup"}}`, `{}`)
		c := newLegacyClient(host)

		cfg := c.GetConfig(t.Context(), false)
		require.NotNil(t, cfg)
		assert.Equal(t, "VIN123", cfg["vin"])

		cfg2 := c.GetConfig(t.Context(), false)
		assert.Equal(t, cfg, cfg2)
		assert.Equal(t, 1, *calls, "the second call should be served from cache")

		cfg3 := c.GetConfig(t.Context(), true)
		require.NotNil(t, cfg3)
		assert.Equal(t, 2, *calls, "force=true should bypass the cache")
	})

	t.Run("malformed config JSON returns nil and is not cached", func(t *testing.T) {
		t.Parallel()

		host, calls := newLegacyTEDAPIServer(t, `not-json`, `{}`)
		c := newLegacyClient(host)

		assert.Nil(t, c.GetConfig(t.Context(), false))
		assert.Nil(t, c.GetConfig(t.Context(), false))
		assert.Equal(t, 2, *calls, "failures should never populate the cache")
	})

	t.Run("unreachable host returns nil", func(t *testing.T) {
		t.Parallel()

		c := newLegacyClient("127.0.0.1:1")
		assert.Nil(t, c.GetConfig(t.Context(), false))
	})
}

func TestClientGetConfigV1r(t *testing.T) {
	t.Parallel()

	t.Run("success reads config via the FileStore API", func(t *testing.T) {
		t.Parallel()

		configJSON := []byte(`{"vin":"V1RVIN","site_info":{"real_mode":"self_consumption"}}`)
		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/tedapi/v1r":
				env := readRoutableEnvelope(t, r)
				assert.NotNil(t, env.GetFilestore().GetReadFileRequest())
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
					Payload: &combined.MessageEnvelope_Filestore{
						Filestore: &combined.FileStoreMessages{
							Message: &combined.FileStoreMessages_ReadFileResponse{
								ReadFileResponse: &combined.FileStoreAPIReadFileResponse{
									File: &combined.FileStoreAPIFile{
										Content: &combined.FileStoreAPIFile_Blob{Blob: configJSON},
									},
									Hash: []byte{0x01, 0x02},
								},
							},
						},
					},
				})
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		cfg := c.GetConfig(t.Context(), false)
		require.NotNil(t, cfg)
		assert.Equal(t, "V1RVIN", cfg["vin"])
	})

	t.Run("get_din failure falls back to the legacy WiFi path", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				w.WriteHeader(http.StatusInternalServerError)
			case "/tedapi/v1":
				if readLegacyMessage(t, r).GetConfig() != nil {
					_, _ = w.Write(buildLegacyConfigResponse(t, `{"vin":"LEGACY"}`))
				}
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		cfg := c.GetConfig(t.Context(), false)
		require.NotNil(t, cfg)
		assert.Equal(t, "LEGACY", cfg["vin"])
	})

	t.Run("malformed FileStore response falls back to the legacy WiFi path", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{})
			case "/tedapi/v1":
				if readLegacyMessage(t, r).GetConfig() != nil {
					_, _ = w.Write(buildLegacyConfigResponse(t, `{"vin":"FALLBACK"}`))
				}
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)

		cfg := c.GetConfig(t.Context(), false)
		require.NotNil(t, cfg)
		assert.Equal(t, "FALLBACK", cfg["vin"])
	})
}

func TestClientGetStatus(t *testing.T) {
	t.Parallel()

	t.Run("legacy GraphQL query is cached", func(t *testing.T) {
		t.Parallel()

		host, calls := newLegacyTEDAPIServer(t, `{}`, `{"control":{"soe":42.5}}`)
		c := newLegacyClient(host)

		status := c.GetStatus(t.Context(), false)
		require.NotNil(t, status)
		control, ok := status["control"].(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 42.5, control["soe"], 0.001)

		status2 := c.GetStatus(t.Context(), false)
		assert.Equal(t, status, status2)
		assert.Equal(t, 1, *calls)

		status3 := c.GetStatus(t.Context(), true)
		require.NotNil(t, status3)
		assert.Equal(t, 2, *calls)
	})

	t.Run("v1r path delegates to APIGet", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/system_status":
				_, _ = w.Write([]byte(`{"running":true}`))
			}
		}
		srv := newTLSServer(t, handler)
		v1r := newV1r(t, hostOf(srv))
		c := newLegacyClient(hostOf(srv))
		c.SetV1rTransport(v1r)
		require.True(t, c.Connect(t.Context()), "Connect must resolve the DIN before execGraphQL can use the v1r path")

		status := c.GetStatus(t.Context(), false)
		require.NotNil(t, status)
		assert.Equal(t, true, status["running"])
	})

	t.Run("unreachable host returns nil", func(t *testing.T) {
		t.Parallel()

		c := newLegacyClient("127.0.0.1:1")
		assert.Nil(t, c.GetStatus(t.Context(), false))
	})
}

func TestClientGetFirmwareVersion(t *testing.T) {
	t.Parallel()

	t.Run("returns the version from config", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"version":"24.4.0"}`, `{}`)
		c := newLegacyClient(host)

		assert.Equal(t, "24.4.0", c.GetFirmwareVersion(t.Context(), false))
	})

	t.Run("returns unknown when config is unreachable", func(t *testing.T) {
		t.Parallel()

		c := newLegacyClient("127.0.0.1:1")
		assert.Equal(t, "unknown", c.GetFirmwareVersion(t.Context(), false))
	})

	t.Run("returns unknown when version field is absent", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"vin":"x"}`, `{}`)
		c := newLegacyClient(host)

		assert.Equal(t, "unknown", c.GetFirmwareVersion(t.Context(), false))
	})
}

func newLegacyBackend(host string) *tedapi.PyPowerwallTEDAPI {
	client := newLegacyClient(host)

	return tedapi.NewBackend(client, nil)
}

func newV1rBackend(t *testing.T, host string) *tedapi.PyPowerwallTEDAPI {
	t.Helper()

	v1r := newV1r(t, host)
	client := newLegacyClient(host)
	client.SetV1rTransport(v1r)

	return tedapi.NewBackend(client, v1r)
}

func TestBackendAuthenticate(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"vin":"abc"}`, `{}`)
		p := newLegacyBackend(host)
		require.NoError(t, p.Authenticate(t.Context()))
	})

	t.Run("failure returns ErrLogin", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")
		require.ErrorIs(t, p.Authenticate(t.Context()), models.ErrLogin)
	})
}

func TestBackendClose(t *testing.T) {
	t.Parallel()

	p := newLegacyBackend("127.0.0.1:1")
	assert.NoError(t, p.Close(t.Context()))
}

func TestBackendUnknownAPIDispatch(t *testing.T) {
	t.Parallel()

	p := newLegacyBackend("127.0.0.1:1")

	pollRes, err := p.Poll(t.Context(), "/api/does-not-exist", false, false, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ERROR": "Unknown API: /api/does-not-exist"}, pollRes)

	postRes, err := p.Post(t.Context(), "/api/does-not-exist", nil, "", false, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ERROR": "Unknown API: /api/does-not-exist"}, postRes)
}

func TestBackendKnownStubEndpoints(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name string
		api  string
	}

	cases := []testCase{
		{name: "login", api: "/api/login/Basic"},
		{name: "logout", api: "/api/logout"},
		{name: "powerwalls", api: "/api/powerwalls"},
		{name: "meters site", api: "/api/meters/site"},
		{name: "meters", api: "/api/meters"},
		{name: "customer", api: "/api/customer"},
		{name: "installer", api: "/api/installer"},
		{name: "networks", api: "/api/networks"},
		{name: "auth toggle supported", api: "/api/auth/toggle/supported"},
		{name: "system update status", api: "/api/system/update/status"},
		{name: "solars", api: "/api/solars"},
	}

	p := newLegacyBackend("127.0.0.1:1")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res, err := p.Poll(t.Context(), tc.api, false, false, false)
			require.NoError(t, err)
			assert.NotNil(t, res)
		})
	}
}

func TestBackendGetAPIMetersAggregates(t *testing.T) {
	t.Parallel()

	t.Run("v1r path returns the native response directly", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/meters/aggregates":
				_, _ = w.Write([]byte(`{"site":{"instant_power":123}}`))
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		res, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		site, ok := m["site"].(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 123.0, site["instant_power"], 0.001)
	})

	t.Run("v1r failure falls back to the status-derived stub", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/meters/aggregates":
				w.WriteHeader(http.StatusInternalServerError)
			case "/tedapi/v1":
				if readLegacyMessage(t, r).GetPayload() != nil {
					_, _ = w.Write(buildLegacyQueryResponse(
						t, `{"meters":{"site":{"instant_power":55},"solar":{"instant_power":10},`+
							`"battery":{"instant_power":-5},"load":{"instant_power":60}}}`,
					))
				}
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		res, err := p.Poll(t.Context(), "/api/meters/aggregates", true, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		site, ok := m["site"].(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 55.0, site["instant_power"], 0.001)
	})

	t.Run("no v1r computes from the legacy GraphQL status", func(t *testing.T) {
		t.Parallel()

		queryJSON := `{"meters":{"site":{"instant_power":1},"solar":{"instant_power":2},` +
			`"battery":{"instant_power":3},"load":{"instant_power":4}}}`
		host, _ := newLegacyTEDAPIServer(t, `{}`, queryJSON)
		p := newLegacyBackend(host)

		res, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		load, ok := m["load"].(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 4.0, load["instant_power"], 0.001)
	})

	t.Run("no status available returns the zeroed stub", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		res, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		site, ok := m["site"].(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 0.0, site["instant_power"], 0.001)
	})
}

func TestBackendOperation(t *testing.T) {
	t.Parallel()

	t.Run("reads backup reserve and mode from config", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(
			t, `{"site_info":{"backup_reserve_percent":42,"real_mode":"backup"}}`, `{}`,
		)
		p := newLegacyBackend(host)

		res, err := p.Poll(t.Context(), "/api/operation", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 42.0, m["backup_reserve_percent"], 0.001)
		assert.Equal(t, "backup", m["real_mode"])
	})

	t.Run("defaults are used when config is unavailable", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		res, err := p.Poll(t.Context(), "/api/operation", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 20.0, m["backup_reserve_percent"], 0.001)
		assert.Equal(t, "self_consumption", m["real_mode"])
	})

	t.Run("post succeeds and invalidates the cache", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		res, err := p.Post(t.Context(), "/api/operation", map[string]any{"real_mode": "backup"}, "", false, false)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"status": "success"}, res)
	})
}

func TestBackendSiteInfo(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantSiteName any
		wantTimezone any
		wantEnergy   any
		wantGridCode any
		name         string
		configJSON   string
		isNilConfig  bool
	}

	cases := []testCase{
		{
			name: "returns mapped site_info from config",
			configJSON: `{"site_info":{"site_name":"MyHouse","timezone":"America/Chicago",` +
				`"nominal_system_energy_ac":13.5,"grid_code":"UL1741"}}`,
			wantSiteName: "MyHouse",
			wantTimezone: "America/Chicago",
			wantEnergy:   13.5,
			wantGridCode: "UL1741",
		},
		{
			name:         "falls back to defaults when config is unavailable",
			isNilConfig:  true,
			wantSiteName: "Powerwall",
			wantTimezone: "America/Los_Angeles",
		},
		{
			name:         "site name reads nested site_info.site_name",
			configJSON:   `{"site_info":{"site_name":"NestedName"}}`,
			wantSiteName: "NestedName",
		},
		{
			name:         "site name falls back to top-level site_name field",
			configJSON:   `{"site_name":"TopLevelName"}`,
			wantSiteName: "TopLevelName",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var p *tedapi.Driver
			if tc.isNilConfig {
				p = newLegacyBackend("127.0.0.1:1")
			} else {
				host, _ := newLegacyTEDAPIServer(t, tc.configJSON, `{}`)
				p = newLegacyBackend(host)
			}

			res, err := p.Poll(t.Context(), "/api/site_info", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)

			if tc.wantSiteName != nil {
				assert.Equal(t, tc.wantSiteName, m["site_name"])
			}
			if tc.wantTimezone != nil {
				assert.Equal(t, tc.wantTimezone, m["timezone"])
			}
			if tc.wantEnergy != nil {
				assert.Equal(t, tc.wantEnergy, m["max_system_energy_kWh"])
			}
			if tc.wantGridCode != nil {
				gc, okGC := m["grid_code"].(map[string]any)
				require.True(t, okGC)
				assert.Equal(t, tc.wantGridCode, gc["grid_code"])
			}

			nameRes, err := p.Poll(t.Context(), "/api/site_info/site_name", false, false, false)
			require.NoError(t, err)
			nameMap, okName := nameRes.(map[string]any)
			require.True(t, okName)
			if tc.wantSiteName != nil {
				assert.Equal(t, tc.wantSiteName, nameMap["site_name"])
			}
		})
	}
}

func TestBackendSiteMaster(t *testing.T) {
	t.Parallel()

	t.Run("v1r path returns the native response", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/sitemaster":
				_, _ = w.Write([]byte(`{"status":"StatusUp","running":true}`))
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		res, err := p.Poll(t.Context(), "/api/sitemaster", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "StatusUp", m["status"])
	})

	t.Run("legacy status reports running state", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{}`, `{"running":true}`)
		p := newLegacyBackend(host)

		res, err := p.Poll(t.Context(), "/api/sitemaster", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, m["running"])
		assert.Equal(t, "success", m["status"])
	})

	t.Run("falls back to the canned stub when status is unavailable", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		res, err := p.Poll(t.Context(), "/api/sitemaster", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "StatusUp", m["status"])
	})
}

func TestBackendStatus(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantComm   any
		wantStart  any
		wantUptime any
		name       string
		configJSON string
		queryJSON  string
		wantDIN    string
		wantVer    string
	}

	cases := []testCase{
		{
			name:       "din falls back to config vin when client din is unset",
			configJSON: `{"vin":"VIN-1","version":"24.4.0"}`,
			wantDIN:    "VIN-1",
			wantVer:    "24.4.0",
		},
		{
			name:       "battery commission date extracted from site_info",
			configJSON: `{"vin":"VIN-2","version":"24.4.1","site_info":{"battery_commission_date":"2023-01-01T00:00:00Z"}}`,
			wantDIN:    "VIN-2",
			wantVer:    "24.4.1",
			wantComm:   "2023-01-01T00:00:00Z",
		},
		{
			name:       "gateway start_time and up_time_seconds computed from SYNC_Uptime",
			configJSON: `{"vin":"VIN-3","version":"24.4.2"}`,
			queryJSON: `{"esCan":{"bus":{"SYNC":{"packageSerialNumber":"SN-SYNC-1"}}},` +
				`"components":{"msa":[{"serialNumber":"SN-SYNC-1","signals":[{"name":"SYNC_Uptime","value":3600000}]}]},` +
				`"system":{"time":"2026-09-24T21:28:16-07:00"}}`,
			wantDIN:    "VIN-3",
			wantVer:    "24.4.2",
			wantStart:  "2026-09-24 20:28:16 -0700",
			wantUptime: "1h0m0s",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			qJSON := tc.queryJSON
			if qJSON == "" {
				qJSON = "{}"
			}
			host, _ := newLegacyTEDAPIServer(t, tc.configJSON, qJSON)
			p := newLegacyBackend(host)

			res, err := p.Poll(t.Context(), "/api/status", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tc.wantDIN, m["din"])
			assert.Equal(t, tc.wantVer, m["version"])
			if tc.wantComm != nil {
				assert.Equal(t, tc.wantComm, m["battery_commission_date"])
			}
			if tc.wantStart != nil {
				assert.Equal(t, tc.wantStart, m["start_time"])
			}
			if tc.wantUptime != nil {
				assert.Equal(t, tc.wantUptime, m["up_time_seconds"])
			}
		})
	}
}

func TestBackendSystemStatus(t *testing.T) {
	t.Parallel()

	type testCase struct {
		check      func(t *testing.T, m map[string]any)
		name       string
		configJSON string
		queryJSON  string
		useV1r     bool
	}

	cases := []testCase{
		{
			name:   "v1r path returns the native response",
			useV1r: true,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.Equal(t, "native", m["command_source"])
			},
		},
		{
			name:       "legacy config vin populates a synthetic battery block",
			configJSON: `{"vin":"VIN-2"}`,
			queryJSON:  `{}`,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				blocks, ok := m["battery_blocks"].([]any)
				require.True(t, ok)
				require.Len(t, blocks, 1)
				block, okB := blocks[0].(map[string]any)
				require.True(t, okB)
				assert.Equal(t, "VIN-2", block["PackageSerialNumber"])
				assert.InDelta(t, 0.0, m["inverter_nominal_usable_power"], 0.001)
				assert.Nil(t, m["max_charge_power"])
			},
		},
		{
			name: "system power limits derived from nameplate and active PINVs",
			configJSON: `{
				"vin": "VIN-3",
				"site_info": {"nominal_system_power_ac": 13.5}
			}`,
			queryJSON: `{
				"esCan": {
					"bus": {
						"PINV": [
							{
								"PINV_PowerCapability": {
									"PINV_Pnom": 5000.0,
									"isMIA": false
								}
							},
							{
								"PINV_PowerCapability": {
									"PINV_Pnom": 5000.0,
									"isMIA": false
								}
							},
							{
								"PINV_PowerCapability": {
									"PINV_Pnom": 5000.0,
									"isMIA": true
								}
							}
						]
					}
				}
			}`,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.InDelta(t, 10000.0, m["inverter_nominal_usable_power"], 0.001)
				maxCharge, ok := m["max_charge_power"].(*float64)
				require.True(t, ok)
				require.NotNil(t, maxCharge)
				assert.InDelta(t, 10000.0, *maxCharge, 0.001)

				maxDischarge, ok := m["max_discharge_power"].(*float64)
				require.True(t, ok)
				require.NotNil(t, maxDischarge)
				assert.InDelta(t, 10000.0, *maxDischarge, 0.001)

				maxApparent, ok := m["max_apparent_power"].(*float64)
				require.True(t, ok)
				require.NotNil(t, maxApparent)
				assert.InDelta(t, 10000.0, *maxApparent, 0.001)
			},
		},
		{
			name: "system power limits use nameplate when smaller than inverter power",
			configJSON: `{
				"vin": "VIN-4",
				"site_info": {"nominal_system_power_ac": 7.0}
			}`,
			queryJSON: `{
				"esCan": {
					"bus": {
						"PINV": [
							{
								"PINV_PowerCapability": {
									"PINV_Pnom": 10000.0,
									"isMIA": false
								}
							}
						]
					}
				}
			}`,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.InDelta(t, 10000.0, m["inverter_nominal_usable_power"], 0.001)
				maxCharge, ok := m["max_charge_power"].(*float64)
				require.True(t, ok)
				require.NotNil(t, maxCharge)
				assert.InDelta(t, 7000.0, *maxCharge, 0.001)
			},
		},
		{
			name:       "instantaneous power calculated from valid TEPOD components",
			configJSON: `{"vin":"VIN-5"}`,
			queryJSON: `{
				"components": {
					"msa": [
						{
							"serialNumber": "MOD-1",
							"signals": [
								{"name": "POD_available_charge_power", "value": 7000.0},
								{"name": "POD_available_dischg_power", "value": 8000.0}
							]
						},
						{
							"serialNumber": "MOD-2",
							"signals": [
								{"name": "POD_available_charge_power", "value": 7000.0},
								{"name": "POD_available_dischg_power", "value": 7570.0}
							]
						}
					]
				}
			}`,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.InDelta(t, 14000.0, m["instantaneous_max_charge_power"], 0.001)
				assert.InDelta(t, 15570.0, m["instantaneous_max_discharge_power"], 0.001)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var p *tedapi.Driver
			if tc.useV1r {
				handler := func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/login/Basic":
						_, _ = w.Write([]byte(`{"token":"tok"}`))
					case "/tedapi/din":
						_, _ = w.Write([]byte("din-1"))
					case "/api/system_status":
						_, _ = w.Write([]byte(`{"command_source":"native"}`))
					}
				}
				srv := newTLSServer(t, handler)
				p = newV1rBackend(t, hostOf(srv))
			} else {
				host, _ := newLegacyTEDAPIServer(t, tc.configJSON, tc.queryJSON)
				p = newLegacyBackend(host)
			}

			res, err := p.Poll(t.Context(), "/api/system_status", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			tc.check(t, m)
		})
	}
}

func TestBackendGridStatus(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name           string
		queryJSON      string
		wantGridStatus string
	}

	cases := []testCase{
		{
			name:           "SystemConnectedToGrid alert forces grid connected",
			queryJSON:      `{"control":{"alerts":{"active":["SystemConnectedToGrid"]}}}`,
			wantGridStatus: "SystemGridConnected",
		},
		{
			name: "ISLAND_GridConnected_Connected state is grid connected",
			queryJSON: `{"esCan":{"bus":{"ISLANDER":{"ISLAND_GridConnection":` +
				`{"ISLAND_GridConnected":"ISLAND_GridConnected_Connected"}}}}}`,
			wantGridStatus: "SystemGridConnected",
		},
		{
			name: "any other island state is islanded",
			queryJSON: `{"esCan":{"bus":{"ISLANDER":{"ISLAND_GridConnection":` +
				`{"ISLAND_GridConnected":"ISLAND_GridConnected_Disconnected"}}}}}`,
			wantGridStatus: "SystemIslandedActive",
		},
		{
			name:           "no status available defaults to grid connected",
			queryJSON:      "",
			wantGridStatus: "SystemGridConnected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var p *tedapi.PyPowerwallTEDAPI
			if tc.queryJSON == "" {
				p = newLegacyBackend("127.0.0.1:1")
			} else {
				host, _ := newLegacyTEDAPIServer(t, `{}`, tc.queryJSON)
				p = newLegacyBackend(host)
			}

			res, err := p.Poll(t.Context(), "/api/system_status/grid_status", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tc.wantGridStatus, m["grid_status"])
		})
	}

	t.Run("v1r path returns the native response", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/system_status/grid_status":
				_, _ = w.Write([]byte(`{"grid_status":"SystemIslandedActive"}`))
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		res, err := p.Poll(t.Context(), "/api/system_status/grid_status", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "SystemIslandedActive", m["grid_status"])
	})
}

func TestBackendSystemStatusSOE(t *testing.T) {
	t.Parallel()

	t.Run("v1r path returns the native response", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"tok"}`))
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/api/system_status/soe":
				_, _ = w.Write([]byte(`{"percentage":77}`))
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		res, err := p.Poll(t.Context(), "/api/system_status/soe", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 77.0, m["percentage"], 0.001)
	})

	t.Run("legacy status reports the SOE percentage", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{}`, `{"control":{"soe":33.5}}`)
		p := newLegacyBackend(host)

		res, err := p.Poll(t.Context(), "/api/system_status/soe", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 33.5, m["percentage"], 0.001)
	})

	t.Run("defaults to 100 when status is unavailable", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		res, err := p.Poll(t.Context(), "/api/system_status/soe", false, false, false)
		require.NoError(t, err)
		m, ok := res.(map[string]any)
		require.True(t, ok)
		assert.InDelta(t, 100.0, m["percentage"], 0.001)
	})
}

func TestBackendVitals(t *testing.T) {
	t.Parallel()

	t.Run("din falls back to config vin", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"vin":"VIN-3"}`, `{}`)
		p := newLegacyBackend(host)

		out, err := p.Vitals(t.Context())
		require.NoError(t, err)
		tesla, ok := out["TESLA--None"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "STSTSM--VIN-3", tesla["componentParentDin"])
		assert.Contains(t, out, "TESYNC--None--None")
	})

	// This is the regression test for the TEDAPI vitals synthesis bug: the
	// PW3Query/ComponentsQuery GraphQL query already requests the raw
	// PCH_PvState_<n>/PCH_PvVoltage<n>/PCH_PvCurrent<n> component signals
	// (powerwall/tedapi/queries/V2024_06.json and V2026_06.json), but nothing
	// in powerwall/tedapi ever parsed the response into the PVAC_PvState_<n>/
	// PVAC_PVMeasuredVoltage_<n>/PVAC_PVCurrent_<n>/PVAC_PVMeasuredPower_<n>
	// field names pypowerwall's facade (and Powerwall.Strings) expect - see
	// pypowerwall/tedapi/__init__.py:1032-1069. Before the fix, Vitals never
	// added a "PVAC--"/"PVS--" device at all in TEDAPI mode, so /strings
	// read all-zero in every mode that went through TEDAPI.
	t.Run("synthesizes PVAC/PVS string vitals from raw PCH component signals", func(t *testing.T) {
		t.Parallel()

		componentsJSON := `{
			"components": {
				"pch": [
					{
						"signals": [
							{"name": "PCH_PvState_A", "textValue": "Pv_Active"},
							{"name": "PCH_PvVoltageA", "value": 385.2},
							{"name": "PCH_PvCurrentA", "value": 12.5},
							{"name": "PCH_PvState_B", "textValue": "Pv_Standby"},
							{"name": "PCH_PvVoltageB", "value": -1.0},
							{"name": "PCH_PvCurrentB", "value": 0.0},
							{"name": "PCH_PvState_F", "textValue": "Pv_Active_Parallel"},
							{"name": "PCH_PvVoltageF", "value": 402.1},
							{"name": "PCH_PvCurrentF", "value": 9.75}
						]
					}
				]
			}
		}`
		host, _ := newLegacyTEDAPIServer(t, `{"vin":"VIN-9"}`, componentsJSON)
		p := newLegacyBackend(host)

		out, err := p.Vitals(t.Context())
		require.NoError(t, err)

		pvac, ok := out["PVAC--VIN-9"].(map[string]any)
		require.True(t, ok, "expected a synthesized PVAC device, got %v", out)
		pvs, ok := out["PVS--VIN-9"].(map[string]any)
		require.True(t, ok, "expected a synthesized PVS device, got %v", out)

		assert.Equal(t, "Pv_Active", pvac["PVAC_PvState_A"])
		assert.InDelta(t, 385.2, pvac["PVAC_PVMeasuredVoltage_A"], 0.001)
		assert.InDelta(t, 12.5, pvac["PVAC_PVCurrent_A"], 0.001)
		assert.InDelta(t, 385.2*12.5, pvac["PVAC_PVMeasuredPower_A"], 0.001)
		assert.Equal(t, true, pvs["PVS_StringA_Connected"])

		// A negative reading is clamped to 0, matching
		// pypowerwall/tedapi/__init__.py:1041-1046's own guard, and a
		// "Standby" state (no "Pv_Active" substring) is not Connected.
		assert.Equal(t, "Pv_Standby", pvac["PVAC_PvState_B"])
		assert.InDelta(t, 0.0, pvac["PVAC_PVMeasuredVoltage_B"], 0.001)
		assert.InDelta(t, 0.0, pvac["PVAC_PVMeasuredPower_B"], 0.001)
		assert.Equal(t, false, pvs["PVS_StringB_Connected"])

		// A letter with no matching signal at all still gets an entry,
		// defaulting to "Unknown"/0/not-connected (PW3 always reports A-F).
		assert.Equal(t, "Unknown", pvac["PVAC_PvState_C"])
		assert.InDelta(t, 0.0, pvac["PVAC_PVMeasuredVoltage_C"], 0.001)
		assert.Equal(t, false, pvs["PVS_StringC_Connected"])

		// The letter range is A-F (PW3's six strings), not A-D.
		assert.Equal(t, "Pv_Active_Parallel", pvac["PVAC_PvState_F"])
		assert.InDelta(t, 402.1, pvac["PVAC_PVMeasuredVoltage_F"], 0.001)
		assert.InDelta(t, 9.75, pvac["PVAC_PVCurrent_F"], 0.001)
		assert.Equal(t, true, pvs["PVS_StringF_Connected"])
	})

	t.Run("no PCH component data means no synthesized PVAC/PVS devices", func(t *testing.T) {
		t.Parallel()

		host, _ := newLegacyTEDAPIServer(t, `{"vin":"VIN-10"}`, `{}`)
		p := newLegacyBackend(host)

		out, err := p.Vitals(t.Context())
		require.NoError(t, err)
		assert.NotContains(t, out, "PVAC--VIN-10")
		assert.NotContains(t, out, "PVS--VIN-10")
	})

	t.Run("synthesizes PW2 vitals from paired THC and PINV components", func(t *testing.T) {
		t.Parallel()

		type vitalsTestCase struct {
			check     func(t *testing.T, out map[string]any)
			name      string
			queryJSON string
		}

		vCases := []vitalsTestCase{
			{
				name: "paired PW2 units synthesize TETHC, TEPOD, TEPINV and TESYNC",
				queryJSON: `{
					"components": {
						"msa": [
							{
								"serialNumber": "SN-SYNC-1",
								"signals": [
									{"name": "SYNC_Uptime", "value": 7200000},
									{"name": "SYNC_ExternallyPowered", "boolValue": true},
									{"name": "SYNC_SiteSwitchEnabled", "boolValue": false}
								]
							},
							{
								"partNumber": "3012170-01-A",
								"serialNumber": "PKG-1",
								"signals": [
									{"name": "THC_AmbientTemp", "value": 24.5},
									{"name": "THC_State", "textValue": "THC_Running"}
								]
							},
							{
								"partNumber": "1112170-01-A",
								"serialNumber": "MOD-1",
								"signals": [
									{"name": "PINV_EnergyCharged", "value": 1500.0},
									{"name": "PINV_EnergyDischarged", "value": 1200.0},
									{"name": "PINV_HeatsinkTemp", "value": 31.0},
									{"name": "PINV_PllFrequency", "value": 60.01},
									{"name": "PINV_PllLocked", "boolValue": true},
									{"name": "PINV_Qout", "value": 50.0},
									{"name": "PINV_ReadyForGridForming", "boolValue": true},
									{"name": "PINV_HardwareEnableLine", "boolValue": true},
									{"name": "PINV_PowerLimiter", "textValue": "None"}
								]
							},
							{
								"partNumber": "2212170-01-A",
								"serialNumber": "MOD-1",
								"signals": [
									{"name": "POD_available_charge_power", "value": 7000.0},
									{"name": "POD_available_dischg_power", "value": 8570.0}
								]
							}
						]
					},
					"esCan": {
						"bus": {
							"THC": [
								{
									"packagePartNumber": "3012170-01-A",
									"packageSerialNumber": "PKG-1",
									"alerts": {"active": ["Alert1"]}
								}
							],
							"POD": [
								{
									"POD_EnergyStatus": {
										"POD_nom_energy_remaining": 10000.0,
										"POD_nom_full_pack_energy": 13500.0
									}
								}
							],
							"PINV": [
								{
									"PINV_Status": {
										"PINV_Fout": 60.0,
										"PINV_Pout": 2500.0,
										"PINV_Vout": 240.0,
										"PINV_State": "Active",
										"PINV_GridState": "GridConnected"
									},
									"PINV_PowerCapability": {
										"PINV_Pnom": 5000.0
									},
									"alerts": {"active": []}
								}
							]
						}
					}
				}`,
				check: func(t *testing.T, out map[string]any) {
					t.Helper()
					// TESYNC signals
					sync, ok := out["TESYNC--None--None"].(map[string]any)
					require.True(t, ok)
					assert.Equal(t, true, sync["SYNC_ExternallyPowered"])
					assert.Equal(t, false, sync["SYNC_SiteSwitchEnabled"])

					// TETHC
					thc, ok := out["TETHC--3012170-01-A--PKG-1"].(map[string]any)
					require.True(t, ok)
					assert.InDelta(t, 24.5, thc["THC_AmbientTemp"], 0.001)
					assert.Equal(t, "THC_Running", thc["THC_State"])
					assert.Equal(t, "STSTSM--VIN-PW2", thc["componentParentDin"])

					// TEPOD
					pod, ok := out["TEPOD--3012170-01-A--PKG-1"].(map[string]any)
					require.True(t, ok)
					assert.InDelta(t, 10000.0, pod["POD_nom_energy_remaining"], 0.001)
					assert.InDelta(t, 13500.0, pod["POD_nom_full_pack_energy"], 0.001)
					assert.InDelta(t, 3500.0, pod["POD_nom_energy_to_be_charged"], 0.001)
					assert.InDelta(t, 7000.0, pod["POD_available_charge_power"], 0.001)
					assert.InDelta(t, 8570.0, pod["POD_available_dischg_power"], 0.001)

					// TEPINV
					pinv, ok := out["TEPINV--3012170-01-A--PKG-1"].(map[string]any)
					require.True(t, ok)
					assert.InDelta(t, 1500.0, pinv["PINV_EnergyCharged"], 0.001)
					assert.InDelta(t, 1200.0, pinv["PINV_EnergyDischarged"], 0.001)
					assert.InDelta(t, 31.0, pinv["PINV_HeatsinkTemp"], 0.001)
					assert.InDelta(t, 60.01, pinv["PINV_PllFrequency"], 0.001)
					assert.Equal(t, true, pinv["PINV_PllLocked"])
					assert.InDelta(t, 50.0, pinv["PINV_Qout"], 0.001)
					assert.Equal(t, true, pinv["PINV_ReadyForGridForming"])
					assert.Equal(t, true, pinv["PINV_HardwareEnableLine"])
					assert.Equal(t, "None", pinv["PINV_PowerLimiter"])
					assert.InDelta(t, 5000.0, pinv["PINV_Pnom"], 0.001)
					assert.InDelta(t, 2500.0, pinv["PINV_Pout"], 0.001)
				},
			},
			{
				name: "unpaired PW2 components leave PINV MSA signals nil",
				queryJSON: `{
					"components": {
						"msa": [
							{
								"partNumber": "3012170-01-A",
								"serialNumber": "PKG-UNKNOWN",
								"signals": [
									{"name": "THC_State", "textValue": "THC_Running"}
								]
							}
						]
					},
					"esCan": {
						"bus": {
							"THC": [
								{
									"packagePartNumber": "3012170-01-A",
									"packageSerialNumber": "PKG-2"
								}
							],
							"PINV": [
								{
									"PINV_Status": {
										"PINV_Pout": 3000.0
									}
								}
							]
						}
					}
				}`,
				check: func(t *testing.T, out map[string]any) {
					t.Helper()
					pinv, ok := out["TEPINV--3012170-01-A--PKG-2"].(map[string]any)
					require.True(t, ok)
					assert.Nil(t, pinv["PINV_EnergyCharged"])
					assert.InDelta(t, 3000.0, pinv["PINV_Pout"], 0.001)
				},
			},
		}

		for _, vc := range vCases {
			t.Run(vc.name, func(t *testing.T) {
				t.Parallel()

				host, _ := newLegacyTEDAPIServer(t, `{"vin":"VIN-PW2"}`, vc.queryJSON)
				p := newLegacyBackend(host)

				out, err := p.Vitals(t.Context())
				require.NoError(t, err)
				vc.check(t, out)
			})
		}
	})
}

func TestBackendGetTimeRemainingUnsupported(t *testing.T) {
	t.Parallel()

	p := newLegacyBackend("127.0.0.1:1")
	_, err := p.GetTimeRemaining(t.Context())
	require.ErrorIs(t, err, models.ErrUnsupported)
}

func TestBackendPowerAndFetchPower(t *testing.T) {
	t.Parallel()

	queryJSON := `{"meters":{"site":{"instant_power":10},"solar":{"instant_power":20},` +
		`"battery":{"instant_power":30},"load":{"instant_power":40}}}`
	host, _ := newLegacyTEDAPIServer(t, `{}`, queryJSON)
	p := newLegacyBackend(host)

	power, err := p.Power(t.Context())
	require.NoError(t, err)
	assert.InDelta(t, 40.0, power["load"], 0.001)

	verbose, err := p.FetchPower(t.Context(), "solar", true)
	require.NoError(t, err)
	m, ok := verbose.(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 20.0, m["instant_power"], 0.001)

	single, err := p.FetchPower(t.Context(), "solar", false)
	require.NoError(t, err)
	assert.InDelta(t, 20.0, single, 0.001)
}

func TestBackendMaxBackupDelegation(t *testing.T) {
	t.Parallel()

	t.Run("no v1r returns ErrUnsupported for all delegated operations", func(t *testing.T) {
		t.Parallel()

		p := newLegacyBackend("127.0.0.1:1")

		_, err := p.ScheduleMaxBackup(t.Context(), 120)
		require.ErrorIs(t, err, models.ErrUnsupported)

		_, err = p.CancelMaxBackup(t.Context())
		require.ErrorIs(t, err, models.ErrUnsupported)

		_, err = p.GetBackupEvents(t.Context())
		require.ErrorIs(t, err, models.ErrUnsupported)
	})

	t.Run("with v1r, operations are delegated and succeed", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din-1"))
			case "/tedapi/v1r":
				env := readRoutableEnvelope(t, r)
				teg := env.GetTeg()
				switch {
				case teg.GetCancelManualBackupEventRequest() != nil:
					writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
							Message: &combined.TEGMessages_CancelManualBackupEventResponse{
								CancelManualBackupEventResponse: &combined.TEGAPICancelManualBackupEventResponse{},
							},
						}},
					})
				case teg.GetScheduleManualBackupEventRequest() != nil:
					writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
							Message: &combined.TEGMessages_ScheduleManualBackupEventResponse{
								ScheduleManualBackupEventResponse: &combined.TEGAPIScheduleManualBackupEventResponse{},
							},
						}},
					})
				case teg.GetGetBackupEventsRequest() != nil:
					writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
							Message: &combined.TEGMessages_GetBackupEventsResponse{
								GetBackupEventsResponse: &combined.TEGAPIGetBackupEventsResponse{},
							},
						}},
					})
				}
			}
		}
		srv := newTLSServer(t, handler)
		p := newV1rBackend(t, hostOf(srv))

		schedRes, err := p.ScheduleMaxBackup(t.Context(), 120)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"success": true}, schedRes)

		cancelRes, err := p.CancelMaxBackup(t.Context())
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"success": true}, cancelRes)

		events, err := p.GetBackupEvents(t.Context())
		require.NoError(t, err)
		assert.Contains(t, events, "backup_events")
	})
}

func TestBackendGoOffGridAndReconnectGrid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		wantErrIs error
		name      string
		action    string
		useV1r    bool
		hasDin    bool
		serverErr bool
		wantErr   bool
	}{
		{
			name:      "off-grid unsupported without v1r",
			action:    "off-grid",
			useV1r:    false,
			wantErr:   true,
			wantErrIs: models.ErrUnsupported,
		},
		{
			name:      "reconnect unsupported without v1r",
			action:    "reconnect",
			useV1r:    false,
			wantErr:   true,
			wantErrIs: models.ErrUnsupported,
		},
		{
			name:      "off-grid fails when din is missing",
			action:    "off-grid",
			useV1r:    true,
			hasDin:    false,
			wantErr:   true,
			wantErrIs: models.ErrNotFound,
		},
		{
			name:      "reconnect fails when din is missing",
			action:    "reconnect",
			useV1r:    true,
			hasDin:    false,
			wantErr:   true,
			wantErrIs: models.ErrNotFound,
		},
		{
			name:    "off-grid success with v1r",
			action:  "off-grid",
			useV1r:  true,
			hasDin:  true,
			wantErr: false,
		},
		{
			name:    "reconnect success with v1r",
			action:  "reconnect",
			useV1r:  true,
			hasDin:  true,
			wantErr: false,
		},
		{
			name:      "off-grid server error returns error",
			action:    "off-grid",
			useV1r:    true,
			hasDin:    true,
			serverErr: true,
			wantErr:   true,
		},
		{
			name:      "reconnect server error returns error",
			action:    "reconnect",
			useV1r:    true,
			hasDin:    true,
			serverErr: true,
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if !tc.useV1r {
				p := newLegacyBackend("127.0.0.1:1")
				var err error
				if tc.action == "off-grid" {
					_, err = p.GoOffGrid(t.Context())
				} else {
					_, err = p.ReconnectGrid(t.Context())
				}
				require.ErrorIs(t, err, tc.wantErrIs)

				return
			}

			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					if tc.hasDin {
						_, _ = w.Write([]byte("din-123"))
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
				case "/tedapi/v1r":
					if tc.serverErr {
						w.WriteHeader(http.StatusInternalServerError)

						return
					}
					readRoutableEnvelope(t, r)
					respEnv := &teslapower.MessageEnvelope{
						DeliveryChannel: 1,
						Sender: &teslapower.Participant{
							Id: &teslapower.Participant_Din{Din: "din-123"},
						},
						Payload: &teslapower.MessageEnvelope_Teg{
							Teg: &teslapower.TEGMessages{
								Message: &teslapower.TEGMessages_SetIslandModeResponse{
									SetIslandModeResponse: &teslapower.TEGAPISetIslandModeResponse{
										Result: 1,
									},
								},
							},
						},
					}
					envBytes, err := proto.Marshal(respEnv)
					assert.NoError(t, err)
					routable := &combined.RoutableMessage{
						Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
							ProtobufMessageAsBytes: envBytes,
						},
					}
					data, err := proto.Marshal(routable)
					assert.NoError(t, err)
					_, _ = w.Write(data)
				}
			}

			srv := newTLSServer(t, handler)
			p := newV1rBackend(t, hostOf(srv))

			var err error
			if tc.action == "off-grid" {
				_, err = p.GoOffGrid(t.Context())
			} else {
				_, err = p.ReconnectGrid(t.Context())
			}

			if tc.wantErr {
				require.Error(t, err)
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)
				}

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestBackendGetConfigWrapper(t *testing.T) {
	t.Parallel()

	host, _ := newLegacyTEDAPIServer(t, `{"vin":"WRAP"}`, `{}`)
	p := newLegacyBackend(host)

	cfg := p.GetConfig(t.Context())
	require.NotNil(t, cfg)
	assert.Equal(t, "WRAP", cfg["vin"])

	cfgForced := p.GetConfig(t.Context(), true)
	require.NotNil(t, cfgForced)
	assert.Equal(t, "WRAP", cfgForced["vin"])
}

func TestBackendFetchPowerVerboseError(t *testing.T) {
	t.Parallel()

	p := newLegacyBackend("127.0.0.1:1")

	// With no reachable status source, the aggregates stub is still returned
	// (never an error), so the verbose branch resolves to nil for an unknown
	// sensor key rather than failing.
	res, err := p.FetchPower(t.Context(), "does-not-exist", true)
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestBackendMaxBackupDelegationErrorPropagation(t *testing.T) {
	t.Parallel()

	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tedapi/din":
			_, _ = w.Write([]byte("din-1"))
		case "/tedapi/v1r":
			w.WriteHeader(http.StatusForbidden)
		}
	}
	srv := newTLSServer(t, handler)
	p := newV1rBackend(t, hostOf(srv))

	_, err := p.ScheduleMaxBackup(t.Context(), 120)
	require.Error(t, err)

	_, err = p.CancelMaxBackup(t.Context())
	require.Error(t, err)
}

// TestExtractFanSpeeds is the regression test for /fans and /fans/pw: no
// fan-speed extraction existed anywhere in this package before this change
// (docs/parity-matrix.md's /fans row - confirmed by grep, zero matches for
// "Fan_Speed" under powerwall/tedapi/*.go). It is a byte-for-byte port of
// pypowerwall's extract_fan_speeds (pypowerwall/tedapi/__init__.py:
// 1879-1903), deliberately including the static ambiguity documented on
// [tedapi.ExtractFanSpeeds]: these cases exercise the function's own
// "components.msa" scanning logic against a synthetic payload, not a claim
// about what a real gateway returns - the last case specifically proves
// that fan-speed signals reported under the sibling
// esCan.bus.PVAC.PVAC_Logging path (where this project's own GraphQL query
// text actually requests them) are *not* found, matching upstream's
// identical gap rather than working around it.
func TestExtractFanSpeeds(t *testing.T) {
	t.Parallel()

	type testCase struct {
		data map[string]any
		want map[string]models.FanSpeedEntry
		name string
	}

	rpm := func(v float64) *float64 { return &v }

	for _, tc := range []testCase{
		{
			name: "nil data yields empty map",
			data: nil,
			want: map[string]models.FanSpeedEntry{},
		},
		{
			name: "no components section yields empty map",
			data: map[string]any{"esCan": map[string]any{}},
			want: map[string]models.FanSpeedEntry{},
		},
		{
			name: "msa component reporting both signals",
			data: map[string]any{
				"components": map[string]any{
					"msa": []any{
						map[string]any{
							"partNumber":   "1729100-XX-E",
							"serialNumber": "TG12345",
							"signals": []any{
								map[string]any{"name": "PVAC_Fan_Speed_Actual_RPM", "value": 2500.0},
								map[string]any{"name": "PVAC_Fan_Speed_Target_RPM", "value": 2600.0},
								map[string]any{"name": "MSA_pcbaId", "value": 1.0},
							},
						},
					},
				},
			},
			want: map[string]models.FanSpeedEntry{
				"PVAC--1729100-XX-E--TG12345": {ActualRPM: rpm(2500.0), TargetRPM: rpm(2600.0)},
			},
		},
		{
			name: "msa component reporting only one signal leaves the other nil",
			data: map[string]any{
				"components": map[string]any{
					"msa": []any{
						map[string]any{
							"partNumber":   "PN1",
							"serialNumber": "SN1",
							"signals": []any{
								map[string]any{"name": "PVAC_Fan_Speed_Actual_RPM", "value": 1800.0},
							},
						},
					},
				},
			},
			want: map[string]models.FanSpeedEntry{
				"PVAC--PN1--SN1": {ActualRPM: rpm(1800.0)},
			},
		},
		{
			name: "a null-valued signal is treated as absent, not zero",
			data: map[string]any{
				"components": map[string]any{
					"msa": []any{
						map[string]any{
							"partNumber":   "PN2",
							"serialNumber": "SN2",
							"signals": []any{
								map[string]any{"name": "PVAC_Fan_Speed_Actual_RPM", "value": nil},
								map[string]any{"name": "PVAC_Fan_Speed_Target_RPM", "value": 900.0},
							},
						},
					},
				},
			},
			want: map[string]models.FanSpeedEntry{
				"PVAC--PN2--SN2": {TargetRPM: rpm(900.0)},
			},
		},
		{
			name: "a component reporting neither fan signal is skipped entirely",
			data: map[string]any{
				"components": map[string]any{
					"msa": []any{
						map[string]any{
							"partNumber":   "PN3",
							"serialNumber": "SN3",
							"signals": []any{
								map[string]any{"name": "MSA_pcbaId", "value": 5.0},
							},
						},
					},
				},
			},
			want: map[string]models.FanSpeedEntry{},
		},
		{
			name: "fan signals under esCan.bus.PVAC.PVAC_Logging are not found (upstream's own ambiguity)",
			data: map[string]any{
				"esCan": map[string]any{
					"bus": map[string]any{
						"PVAC": map[string]any{
							"PVAC_Logging": map[string]any{
								"PVAC_Fan_Speed_Actual_RPM": 3000.0,
								"PVAC_Fan_Speed_Target_RPM": 3000.0,
							},
						},
					},
				},
				"components": map[string]any{
					"msa": []any{
						map[string]any{
							"partNumber":   "PN4",
							"serialNumber": "SN4",
							"signals": []any{
								map[string]any{"name": "MSA_pcbaId", "value": 1.0},
							},
						},
					},
				},
			},
			want: map[string]models.FanSpeedEntry{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tedapi.ExtractFanSpeeds(tc.data)
			require.Len(t, got, len(tc.want))
			for key, wantEntry := range tc.want {
				gotEntry, ok := got[key]
				require.True(t, ok, "missing key %q in %v", key, got)

				if wantEntry.ActualRPM == nil {
					assert.Nil(t, gotEntry.ActualRPM)
				} else {
					require.NotNil(t, gotEntry.ActualRPM)
					assert.InDelta(t, *wantEntry.ActualRPM, *gotEntry.ActualRPM, 0.001)
				}

				if wantEntry.TargetRPM == nil {
					assert.Nil(t, gotEntry.TargetRPM)
				} else {
					require.NotNil(t, gotEntry.TargetRPM)
					assert.InDelta(t, *wantEntry.TargetRPM, *gotEntry.TargetRPM, 0.001)
				}
			}
		})
	}
}

// TestBackendGetFanSpeeds exercises PyPowerwallTEDAPI.GetFanSpeeds end to
// end against a mocked GraphQL response, proving the DeviceControllerFull
// query wiring (Client.GetDeviceController) and ExtractFanSpeeds compose
// correctly.
func TestBackendGetFanSpeeds(t *testing.T) {
	t.Parallel()

	queryJSON := `{
		"components": {
			"msa": [
				{
					"partNumber": "1729100-XX-E",
					"serialNumber": "TG12345",
					"signals": [
						{"name": "PVAC_Fan_Speed_Actual_RPM", "value": 2200.0},
						{"name": "PVAC_Fan_Speed_Target_RPM", "value": 2400.0}
					]
				}
			]
		}
	}`
	host, _ := newLegacyTEDAPIServer(t, `{"vin":"VIN-FAN"}`, queryJSON)
	p := newLegacyBackend(host)

	speeds := p.GetFanSpeeds(t.Context(), false)

	entry, ok := speeds["PVAC--1729100-XX-E--TG12345"]
	require.True(t, ok, "expected a fan speed entry, got %v", speeds)
	require.NotNil(t, entry.ActualRPM)
	require.NotNil(t, entry.TargetRPM)
	assert.InDelta(t, 2200.0, *entry.ActualRPM, 0.001)
	assert.InDelta(t, 2400.0, *entry.TargetRPM, 0.001)
}

func TestBackendDispatchAndResumeBattery(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantErrIs       error
		name            string
		action          string
		powerWatts      float64
		durationSeconds int
		useV1r          bool
		hasDin          bool
		serverErr       bool
	}

	for _, tc := range []testCase{
		{
			name:            "dispatch validation runs before checking v1r client",
			action:          "dispatch",
			powerWatts:      1000.0,
			durationSeconds: 0,
			useV1r:          false,
			wantErrIs:       models.ErrInvalidBatteryDispatch,
		},
		{
			name:            "dispatch without v1r returns ErrUnsupported",
			action:          "dispatch",
			powerWatts:      1000.0,
			durationSeconds: 60,
			useV1r:          false,
			wantErrIs:       models.ErrUnsupported,
		},
		{
			name:      "resume without v1r returns ErrUnsupported",
			action:    "resume",
			useV1r:    false,
			wantErrIs: models.ErrUnsupported,
		},
		{
			name:            "dispatch without din returns ErrNotFound",
			action:          "dispatch",
			powerWatts:      1000.0,
			durationSeconds: 60,
			useV1r:          true,
			hasDin:          false,
			wantErrIs:       models.ErrNotFound,
		},
		{
			name:      "resume without din returns ErrNotFound",
			action:    "resume",
			useV1r:    true,
			hasDin:    false,
			wantErrIs: models.ErrNotFound,
		},
		{
			name:            "dispatch server error propagates",
			action:          "dispatch",
			powerWatts:      1000.0,
			durationSeconds: 60,
			useV1r:          true,
			hasDin:          true,
			serverErr:       true,
			wantErrIs:       models.ErrUnexpectedStatus,
		},
		{
			name:      "resume server error propagates",
			action:    "resume",
			useV1r:    true,
			hasDin:    true,
			serverErr: true,
			wantErrIs: models.ErrUnexpectedStatus,
		},
		{
			name:            "dispatch succeeds and invalidates cached status",
			action:          "dispatch",
			powerWatts:      2500.0,
			durationSeconds: 180,
			useV1r:          true,
			hasDin:          true,
		},
		{
			name:   "resume succeeds and invalidates cached status",
			action: "resume",
			useV1r: true,
			hasDin: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if !tc.useV1r {
				p := newLegacyBackend("127.0.0.1:1")
				var err error
				if tc.action == "dispatch" {
					_, err = p.DispatchBatteryPower(t.Context(), tc.powerWatts, tc.durationSeconds)
				} else {
					_, err = p.ResumeBatteryOperation(t.Context())
				}
				require.ErrorIs(t, err, tc.wantErrIs)

				return
			}

			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					if tc.hasDin {
						_, _ = w.Write([]byte("din-dispatch"))
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
				case "/tedapi/v1":
					w.WriteHeader(http.StatusNotFound)
				case "/tedapi/v1r":
					if tc.serverErr {
						w.WriteHeader(http.StatusInternalServerError)

						return
					}
					readRoutableEnvelope(t, r)
					writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Teg{
							Teg: &combined.TEGMessages{
								Message: &combined.TEGMessages_DispatchBatteryPowerResponse{
									DispatchBatteryPowerResponse: &combined.TEGAPIDispatchBatteryPowerResponse{},
								},
							},
						},
					})
				}
			}
			srv := newTLSServer(t, handler)
			p := newV1rBackend(t, hostOf(srv))

			if tc.action == "dispatch" {
				res, err := p.DispatchBatteryPower(t.Context(), tc.powerWatts, tc.durationSeconds)
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)

					return
				}
				require.NoError(t, err)
				assert.InDelta(t, tc.powerWatts, res.PowerWatts, 0.001)
				assert.Equal(t, tc.durationSeconds, res.DurationSeconds)
			} else {
				res, err := p.ResumeBatteryOperation(t.Context())
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)

					return
				}
				require.NoError(t, err)
				assert.True(t, res.ResumeBatteryOperation)
			}
		})
	}
}

func TestWiFiV1rFallbackRoutingAndReady(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name            string
		lanAlive        bool
		wifiV1rFallback bool
		wifiHasConfig   bool
		wantConnect     bool
		wantReady       bool
		wantDispatchOK  bool
	}

	for _, tc := range []testCase{
		{
			name:            "primary LAN healthy uses LAN transport directly",
			lanAlive:        true,
			wifiV1rFallback: true,
			wifiHasConfig:   true,
			wantConnect:     true,
			wantReady:       false,
			wantDispatchOK:  true,
		},
		{
			name:            "LAN down with strict WiFiV1rFallback connects and routes reads and writes over WiFi v1r",
			lanAlive:        false,
			wifiV1rFallback: true,
			wifiHasConfig:   true,
			wantConnect:     true,
			wantReady:       true,
			wantDispatchOK:  true,
		},
		{
			name:            "LAN down with strict WiFiV1rFallback but failed config probe blocks writes",
			lanAlive:        false,
			wifiV1rFallback: true,
			wifiHasConfig:   false,
			wantConnect:     true,
			wantReady:       false,
			wantDispatchOK:  false,
		},
		{
			name:            "LAN down without WiFiV1rFallback does not allow v1r writes",
			lanAlive:        false,
			wifiV1rFallback: false,
			wifiHasConfig:   true,
			wantConnect:     false,
			wantReady:       false,
			wantDispatchOK:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v1rHandler := func(hasConfig bool) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/login/Basic":
						_, _ = w.Write([]byte(`{"token":"wifi-tok"}`))
					case "/tedapi/din":
						_, _ = w.Write([]byte("din-wifi"))
					case "/api/meters/aggregates":
						_, _ = w.Write([]byte(`{"site":{"instant_power":42}}`))
					case "/tedapi/v1r":
						env := readRoutableEnvelope(t, r)
						switch {
						case env.GetFilestore() != nil:
							if !hasConfig {
								w.WriteHeader(http.StatusInternalServerError)

								return
							}
							writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
								Payload: &combined.MessageEnvelope_Filestore{
									Filestore: &combined.FileStoreMessages{
										Message: &combined.FileStoreMessages_ReadFileResponse{
											ReadFileResponse: &combined.FileStoreAPIReadFileResponse{
												File: &combined.FileStoreAPIFile{
													Content: &combined.FileStoreAPIFile_Blob{
														Blob: []byte(
															`{"vin":"din-wifi","site_info":{"site_name":"WiFiSite"}}`,
														),
													},
												},
											},
										},
									},
								},
							})
						case env.GetTeg() != nil && env.GetTeg().GetDispatchBatteryPowerRequest() != nil:
							writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
								Payload: &combined.MessageEnvelope_Teg{
									Teg: &combined.TEGMessages{
										Message: &combined.TEGMessages_DispatchBatteryPowerResponse{
											DispatchBatteryPowerResponse: &combined.TEGAPIDispatchBatteryPowerResponse{},
										},
									},
								},
							})
						}
					}
				}
			}

			lanHost := "127.0.0.1:1"
			if tc.lanAlive {
				lanSrv := newTLSServer(t, v1rHandler(true))
				lanHost = hostOf(lanSrv)
			}
			wifiSrv := newTLSServer(t, v1rHandler(tc.wifiHasConfig))
			wifiHost := hostOf(wifiSrv)

			lanV1r := newV1r(t, lanHost)
			c := newLegacyClient(lanHost)
			c.SetV1rTransport(lanV1r)
			c.SetFailover(true, tc.wifiV1rFallback)
			if tc.wifiV1rFallback {
				wifiV1r := newV1r(t, wifiHost)
				c.SetWiFiV1rTransport(wifiV1r)
			}
			backend := tedapi.NewBackend(c, lanV1r)

			connected := c.Connect(t.Context())
			assert.Equal(t, tc.wantConnect, connected)
			if !tc.lanAlive && !tc.wifiV1rFallback {
				c.SetLANFailed(true)
			}

			ready := backend.WiFiV1rReady(t.Context())
			assert.Equal(t, tc.wantReady, ready)
			if ready {
				// Second call exercises the 60s cached probe path.
				assert.True(t, backend.WiFiV1rReady(t.Context()))
			}

			_, dispErr := backend.DispatchBatteryPower(t.Context(), 1500.0, 120)
			if tc.wantDispatchOK {
				require.NoError(t, dispErr)
				res, apiErr := c.APIGet(t.Context(), "/api/meters/aggregates")
				require.NoError(t, apiErr)
				require.NotNil(t, res)
			} else {
				require.ErrorIs(t, dispErr, models.ErrUnsupported)
			}
		})
	}
}

func TestBackendAggregatesGeneratorSection(t *testing.T) {
	t.Parallel()

	statusWithGenerator := `{"system":{"time":"2026-11-09T16:23:18Z"},"control":{"meterAggregates":[` +
		`{"location":"SITE","realPowerW":-15.6},` +
		`{"location":"LOAD","realPowerW":982.4},` +
		`{"location":"SOLAR","realPowerW":2099.5},` +
		`{"location":"BATTERY","realPowerW":-1120.0},` +
		`{"location":"GENERATOR","realPowerW":1.73}` +
		`]}}`

	statusWithoutGenerator := `{"system":{"time":"2026-11-09T16:23:18Z"},"control":{"meterAggregates":[` +
		`{"location":"SITE","realPowerW":-15.6},` +
		`{"location":"LOAD","realPowerW":982.4},` +
		`{"location":"SOLAR","realPowerW":2099.5},` +
		`{"location":"BATTERY","realPowerW":-1120.0}` +
		`]}}`

	type testCase struct {
		check      func(t *testing.T, m map[string]any)
		name       string
		configJSON string
		queryJSON  string
	}

	cases := []testCase{
		{
			name:       "config declaring generator meter populates generator section",
			configJSON: `{"vin":"GW--123","meters":[{"location":"site"},{"location":"generator"}]}`,
			queryJSON:  statusWithGenerator,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				gen, ok := m["generator"].(map[string]any)
				require.True(t, ok, "expected generator section")
				assert.InDelta(t, 1.73, gen["instant_power"], 0.001)
				assert.Equal(t, "2026-11-09T16:23:18Z", gen["last_communication_time"])
				assert.Equal(t, m["site"].(map[string]any)["last_communication_time"], gen["last_communication_time"])
				assert.Equal(t, 1, gen["num_meters_aggregated"])
				assert.InDelta(t, 0.0, gen["energy_exported"], 0.001)
				assert.InDelta(t, 0.0, gen["energy_imported"], 0.001)
				assert.Equal(t, "generator: power from meterAggregates, no voltage/current", gen["disclaimer"])
				assert.InDelta(t, 2099.5, m["solar"].(map[string]any)["instant_power"], 0.001)
			},
		},
		{
			name:       "generator location check is case-insensitive",
			configJSON: `{"vin":"GW--123","meters":[{"location":"GENERATOR"}]}`,
			queryJSON:  statusWithGenerator,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				gen, ok := m["generator"].(map[string]any)
				require.True(t, ok)
				assert.InDelta(t, 1.73, gen["instant_power"], 0.001)
			},
		},
		{
			name:       "config without generator meter omits generator section",
			configJSON: `{"vin":"GW--123","meters":[{"location":"site"},{"location":"solar"}]}`,
			queryJSON:  statusWithGenerator,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.NotContains(t, m, "generator")
			},
		},
		{
			name:       "config with non-map meters entries omits generator section",
			configJSON: `{"vin":"GW--123","meters":["generator",null]}`,
			queryJSON:  statusWithGenerator,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				assert.NotContains(t, m, "generator")
			},
		},
		{
			name:       "missing GENERATOR entry in meterAggregates keeps section with nil instant_power",
			configJSON: `{"vin":"GW--123","meters":[{"location":"generator"}]}`,
			queryJSON:  statusWithoutGenerator,
			check: func(t *testing.T, m map[string]any) {
				t.Helper()
				gen, ok := m["generator"].(map[string]any)
				require.True(t, ok)
				assert.Contains(t, gen, "instant_power")
				assert.Nil(t, gen["instant_power"])
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host, _ := newLegacyTEDAPIServer(t, tc.configJSON, tc.queryJSON)
			p := newLegacyBackend(host)

			res, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			tc.check(t, m)
		})
	}
}

func TestBackendAggregatesNativeEnergyRetention(t *testing.T) {
	t.Parallel()

	nativePayload := `{` +
		`"site":{"instant_power":10,"energy_exported":1469391,"energy_imported":4902666.25},` +
		`"battery":{"instant_power":20,"energy_exported":4712126,"energy_imported":4803385},` +
		`"load":{"instant_power":30,"energy_exported":0,"energy_imported":11679089},` +
		`"solar":{"instant_power":40,"energy_exported":8337073,"energy_imported":0},` +
		`"generator":{"instant_power":1.67,"energy_exported":271310.88,"energy_imported":6768.85}` +
		`}`

	configWithGen := `{"vin":"GW--123","meters":[{"location":"site"},{"location":"generator"}]}`
	configWithoutGen := `{"vin":"GW--123","meters":[{"location":"site"}]}`
	queryWithGen := `{"system":{"time":"2026-11-09T16:23:18Z"},"control":{"meterAggregates":[` +
		`{"location":"SITE","realPowerW":-15.6},` +
		`{"location":"LOAD","realPowerW":982.4},` +
		`{"location":"SOLAR","realPowerW":2099.5},` +
		`{"location":"BATTERY","realPowerW":-1120.0},` +
		`{"location":"GENERATOR","realPowerW":1.73}` +
		`]}}`

	type testCase struct {
		check      func(t *testing.T, after map[string]any)
		name       string
		configJSON string
	}

	cases := []testCase{
		{
			name:       "failed v1r aggregates fetch retains prior lifetime energy including generator",
			configJSON: configWithGen,
			check: func(t *testing.T, after map[string]any) {
				t.Helper()
				site := after["site"].(map[string]any)
				assert.InDelta(t, 4902666.25, site["energy_imported"], 0.001)
				assert.InDelta(t, 1469391.0, site["energy_exported"], 0.001)
				assert.Equal(t, "energy from gateway local API", site["disclaimer"])

				gen := after["generator"].(map[string]any)
				assert.InDelta(t, 1.73, gen["instant_power"], 0.001)
				assert.InDelta(t, 271310.88, gen["energy_exported"], 0.001)
				assert.InDelta(t, 6768.85, gen["energy_imported"], 0.001)
				assert.Equal(
					t,
					"generator: power from meterAggregates, no voltage/current; energy from gateway local API",
					gen["disclaimer"],
				)
			},
		},
		{
			name:       "native generator energy ignored when config lacks generator meter",
			configJSON: configWithoutGen,
			check: func(t *testing.T, after map[string]any) {
				t.Helper()
				assert.NotContains(t, after, "generator")
				site := after["site"].(map[string]any)
				assert.InDelta(t, 4902666.25, site["energy_imported"], 0.001)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var failAggregates atomic.Bool
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("din-1"))
				case "/api/meters/aggregates":
					if failAggregates.Load() {
						w.WriteHeader(http.StatusInternalServerError)

						return
					}
					_, _ = w.Write([]byte(nativePayload))
				case "/api/system_status":
					w.WriteHeader(http.StatusNotFound)
				case "/tedapi/v1":
					env := readLegacyMessage(t, r)
					if env.GetConfig() != nil {
						_, _ = w.Write(buildLegacyConfigResponse(t, tc.configJSON))

						return
					}
					if env.GetPayload() != nil {
						_, _ = w.Write(buildLegacyQueryResponse(t, queryWithGen))
					}
				}
			}
			srv := newTLSServer(t, handler)
			p := newV1rBackend(t, hostOf(srv))

			before, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
			require.NoError(t, err)
			require.NotNil(t, before)

			failAggregates.Store(true)
			after, err := p.Poll(t.Context(), "/api/meters/aggregates", true, false, false)
			require.NoError(t, err)
			m, ok := after.(map[string]any)
			require.True(t, ok)
			tc.check(t, m)

			// When native /api/meters/aggregates recovers, an ordinary (non-forced)
			// poll immediately resumes serving live native readings rather than
			// staying pinned on the fallback stub during the energy-cache backoff.
			failAggregates.Store(false)
			recovered, err := p.Poll(t.Context(), "/api/meters/aggregates", false, false, false)
			require.NoError(t, err)
			recMap, ok := recovered.(map[string]any)
			require.True(t, ok)
			recSite, ok := recMap["site"].(map[string]any)
			require.True(t, ok)
			assert.InDelta(t, 10.0, recSite["instant_power"], 0.001)
		})
	}
}

func TestClientGetNativeMetersAggregates(t *testing.T) {
	t.Parallel()

	validNative := `{"site":{"energy_exported":10,"energy_imported":20},"battery":{},"load":{},"solar":{}}`

	type testCase struct {
		run  func(t *testing.T, c *tedapi.Client, calls *atomic.Int32, fail *atomic.Bool)
		name string
	}

	cases := []testCase{
		{
			name: "caches valid native response",
			run: func(t *testing.T, c *tedapi.Client, calls *atomic.Int32, _ *atomic.Bool) {
				t.Helper()
				first := c.GetNativeMetersAggregates(t.Context(), false)
				require.NotNil(t, first)
				second := c.GetNativeMetersAggregates(t.Context(), false)
				require.Equal(t, first, second)
				assert.Equal(t, int32(1), calls.Load())
			},
		},
		{
			name: "unavailable endpoint backs off and returns nil",
			run: func(t *testing.T, c *tedapi.Client, calls *atomic.Int32, fail *atomic.Bool) {
				t.Helper()
				fail.Store(true)
				assert.Nil(t, c.GetNativeMetersAggregates(t.Context(), false))
				assert.Nil(t, c.GetNativeMetersAggregates(t.Context(), false))
				assert.Equal(t, int32(1), calls.Load())
			},
		},
		{
			name: "failed fetch after success serves last good payload and backs off",
			run: func(t *testing.T, c *tedapi.Client, calls *atomic.Int32, fail *atomic.Bool) {
				t.Helper()
				first := c.GetNativeMetersAggregates(t.Context(), false)
				require.NotNil(t, first)
				time.Sleep(35 * time.Millisecond)

				fail.Store(true)
				second := c.GetNativeMetersAggregates(t.Context(), false)
				require.Equal(t, first, second)
				assert.Equal(t, int32(2), calls.Load())

				third := c.GetNativeMetersAggregates(t.Context(), false)
				require.Equal(t, first, third)
				assert.Equal(t, int32(2), calls.Load())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			var fail atomic.Bool
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("din-1"))
				case "/api/meters/aggregates":
					calls.Add(1)
					if fail.Load() {
						w.WriteHeader(http.StatusInternalServerError)

						return
					}
					_, _ = w.Write([]byte(validNative))
				}
			}
			srv := newTLSServer(t, handler)
			host := hostOf(srv)
			v1r := newV1r(t, host)
			c := tedapi.NewClient(
				host, testGWPassword, clientTimeout, 20*time.Millisecond, clientPoolSize,
				models.TEDAPIVersion2024_06, models.AuthModeCookie,
			)
			c.SetV1rTransport(v1r)
			t.Cleanup(c.Close)

			tc.run(t, c, &calls, &fail)
		})
	}
}

func TestBackendStatusNativeUptimeFallback(t *testing.T) {
	t.Parallel()

	nativeStatus := `{"din":"GW--123","start_time":"2026-10-29 01:50:22 +0800",` +
		`"up_time_seconds":"279h50m53.630302849s","device_type":"hec","sync_type":"v1"}`
	syncUptimeQuery := `{"esCan":{"bus":{"SYNC":{"packageSerialNumber":"SN-SYNC-1"}}},` +
		`"components":{"msa":[{"serialNumber":"SN-SYNC-1","signals":[{"name":"SYNC_Uptime","value":3600000}]}]},` +
		`"system":{"time":"2026-09-24T21:28:16-07:00"}}`
	nullUptimeQuery := `{"esCan":{"bus":{"SYNC":{"packageSerialNumber":"SN-SYNC-1"}}},` +
		`"components":{"msa":[{"serialNumber":"SN-SYNC-1","signals":[{"name":"SYNC_Uptime","value":null}]}]},` +
		`"system":{"time":"2026-09-24T21:28:16-07:00"}}`

	type testCase struct {
		wantStart       any
		wantUptime      any
		name            string
		sysStatusJSON   string
		nativeStatus    string
		nativeStatusErr bool
		wantStatusCalls int32
	}

	cases := []testCase{
		{
			name:            "SYNC_Uptime usable skips native /api/status",
			sysStatusJSON:   syncUptimeQuery,
			nativeStatus:    nativeStatus,
			wantStart:       "2026-09-24 20:28:16 -0700",
			wantUptime:      "1h0m0s",
			wantStatusCalls: 0,
		},
		{
			name:            "null SYNC_Uptime falls back to native /api/status verbatim",
			sysStatusJSON:   nullUptimeQuery,
			nativeStatus:    nativeStatus,
			wantStart:       "2026-10-29 01:50:22 +0800",
			wantUptime:      "279h50m53.630302849s",
			wantStatusCalls: 1,
		},
		{
			name:            "null SYNC_Uptime and unavailable native /api/status keeps nil",
			sysStatusJSON:   nullUptimeQuery,
			nativeStatusErr: true,
			wantStart:       nil,
			wantUptime:      nil,
			wantStatusCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var statusCalls atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("din-1"))
				case "/api/system_status":
					_, _ = w.Write([]byte(tc.sysStatusJSON))
				case "/api/status":
					statusCalls.Add(1)
					if tc.nativeStatusErr {
						w.WriteHeader(http.StatusNotFound)

						return
					}
					_, _ = w.Write([]byte(tc.nativeStatus))
				case "/tedapi/v1":
					env := readLegacyMessage(t, r)
					if env.GetConfig() != nil {
						_, _ = w.Write(buildLegacyConfigResponse(t, `{"vin":"GW--123","version":"26.34.2"}`))

						return
					}
					if env.GetPayload() != nil {
						_, _ = w.Write(buildLegacyQueryResponse(t, tc.sysStatusJSON))
					}
				}
			}
			srv := newTLSServer(t, handler)
			p := newV1rBackend(t, hostOf(srv))

			res, err := p.Poll(t.Context(), "/api/status", false, false, false)
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tc.wantStart, m["start_time"])
			assert.Equal(t, tc.wantUptime, m["up_time_seconds"])
			assert.Nil(t, m["device_type"])
			assert.Equal(t, "unknown", m["sync_type"])
			assert.Equal(t, tc.wantStatusCalls, statusCalls.Load())
		})
	}
}

func TestClientGetNativeStatus(t *testing.T) {
	t.Parallel()

	validStatus := `{"start_time":"2026-10-29 01:50:22 +0800","up_time_seconds":"279h50m53s"}`
	validAgg := `{"site":{},"battery":{},"load":{},"solar":{}}`

	type testCase struct {
		run  func(t *testing.T, c *tedapi.Client, statusCalls *atomic.Int32, statusBody *atomic.Value)
		name string
	}

	cases := []testCase{
		{
			name: "caches valid native status",
			run: func(t *testing.T, c *tedapi.Client, statusCalls *atomic.Int32, _ *atomic.Value) {
				t.Helper()
				first := c.GetNativeStatus(t.Context(), false)
				require.NotNil(t, first)
				second := c.GetNativeStatus(t.Context(), false)
				require.Equal(t, first, second)
				assert.Equal(t, int32(1), statusCalls.Load())
			},
		},
		{
			name: "missing or non-string uptime fields count as unavailable and back off",
			run: func(t *testing.T, c *tedapi.Client, statusCalls *atomic.Int32, statusBody *atomic.Value) {
				t.Helper()
				statusBody.Store(`{"start_time":12345,"up_time_seconds":"1h0m0s"}`)
				assert.Nil(t, c.GetNativeStatus(t.Context(), false))
				assert.Nil(t, c.GetNativeStatus(t.Context(), false))
				assert.Equal(t, int32(1), statusCalls.Load())
			},
		},
		{
			name: "failed fetch after success serves last good status and backs off",
			run: func(t *testing.T, c *tedapi.Client, statusCalls *atomic.Int32, statusBody *atomic.Value) {
				t.Helper()
				first := c.GetNativeStatus(t.Context(), false)
				require.NotNil(t, first)
				time.Sleep(35 * time.Millisecond)

				statusBody.Store("ERR")
				second := c.GetNativeStatus(t.Context(), false)
				require.Equal(t, first, second)
				assert.Equal(t, int32(2), statusCalls.Load())

				third := c.GetNativeStatus(t.Context(), false)
				require.Equal(t, first, third)
				assert.Equal(t, int32(2), statusCalls.Load())
			},
		},
		{
			name: "status backoff is independent of meters aggregates backoff",
			run: func(t *testing.T, c *tedapi.Client, _ *atomic.Int32, statusBody *atomic.Value) {
				t.Helper()
				statusBody.Store("ERR")
				assert.Nil(t, c.GetNativeStatus(t.Context(), false))
				agg := c.GetNativeMetersAggregates(t.Context(), false)
				require.NotNil(t, agg)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var statusCalls atomic.Int32
			var statusBody atomic.Value
			statusBody.Store(validStatus)

			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("din-1"))
				case "/api/status":
					statusCalls.Add(1)
					body, _ := statusBody.Load().(string)
					if body == "ERR" {
						w.WriteHeader(http.StatusInternalServerError)

						return
					}
					_, _ = w.Write([]byte(body))
				case "/api/meters/aggregates":
					_, _ = w.Write([]byte(validAgg))
				}
			}
			srv := newTLSServer(t, handler)
			host := hostOf(srv)
			v1r := newV1r(t, host)
			c := tedapi.NewClient(
				host, testGWPassword, clientTimeout, 20*time.Millisecond, clientPoolSize,
				models.TEDAPIVersion2024_06, models.AuthModeCookie,
			)
			c.SetV1rTransport(v1r)
			t.Cleanup(c.Close)

			tc.run(t, c, &statusCalls, &statusBody)
		})
	}
}

func TestV1rLANFailoverRequestFaults(t *testing.T) {
	t.Parallel()

	type testCase struct {
		run  func(t *testing.T, c *tedapi.Client, mode *atomic.Int32)
		name string
	}

	const (
		modeOK           = int32(0)
		modeRequestFault = int32(1)
		modeKeyFault     = int32(2)
	)

	statusEnv := &combined.MessageEnvelope{
		Payload: &combined.MessageEnvelope_Common{
			Common: &combined.CommonMessages{
				Message: &combined.CommonMessages_GetNetworkingStatusResponse{
					GetNetworkingStatusResponse: &combined.CommonAPIGetNetworkingStatusResponse{},
				},
			},
		},
	}

	for _, tc := range []testCase{
		{
			name: "repeated request faults never trip LAN failover",
			run: func(t *testing.T, c *tedapi.Client, mode *atomic.Int32) {
				t.Helper()
				mode.Store(modeRequestFault)
				for range 6 {
					_, err := c.GetNetworkStatus(t.Context(), true, false)
					require.ErrorIs(t, err, models.ErrRequestFault)
				}
				assert.False(t, c.IsLANFailed())
				assert.Equal(t, 0, c.LANFailCount())
			},
		},
		{
			name: "request fault does not reset existing failure count",
			run: func(t *testing.T, c *tedapi.Client, mode *atomic.Int32) {
				t.Helper()
				mode.Store(modeKeyFault)
				for range 2 {
					_, err := c.GetNetworkStatus(t.Context(), true, false)
					require.Error(t, err)
				}
				assert.Equal(t, 2, c.LANFailCount())
				assert.False(t, c.IsLANFailed())

				// A request fault in between must not reset the count back to 0.
				mode.Store(modeRequestFault)
				_, err := c.GetNetworkStatus(t.Context(), true, false)
				require.ErrorIs(t, err, models.ErrRequestFault)
				assert.Equal(t, 2, c.LANFailCount())
				assert.False(t, c.IsLANFailed())

				// One more non-request failure reaches lanTripAfter (3) and trips failover.
				mode.Store(modeKeyFault)
				_, err = c.GetNetworkStatus(t.Context(), true, false)
				require.Error(t, err)
				assert.Equal(t, 3, c.LANFailCount())
				assert.True(t, c.IsLANFailed())
			},
		},
		{
			name: "successful call resets failure count",
			run: func(t *testing.T, c *tedapi.Client, mode *atomic.Int32) {
				t.Helper()
				mode.Store(modeKeyFault)
				for range 2 {
					_, err := c.GetNetworkStatus(t.Context(), true, false)
					require.Error(t, err)
				}
				assert.Equal(t, 2, c.LANFailCount())

				mode.Store(modeOK)
				ns, err := c.GetNetworkStatus(t.Context(), true, false)
				require.NoError(t, err)
				require.NotNil(t, ns)
				assert.Equal(t, 0, c.LANFailCount())
				assert.False(t, c.IsLANFailed())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var mode atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/din":
					_, _ = w.Write([]byte("din-1"))
				case "/tedapi/v1r":
					readRoutableEnvelope(t, r)
					switch mode.Load() {
					case modeRequestFault:
						writeRoutableFault(t, w, combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT)
					case modeKeyFault:
						writeRoutableFault(t, w, combined.MessageFault_E_MESSAGEFAULT_ERROR_INVALID_SIGNATURE)
					default:
						writeRoutableEnvelope(t, w, statusEnv)
					}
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

			tc.run(t, c, &mode)
		})
	}
}
