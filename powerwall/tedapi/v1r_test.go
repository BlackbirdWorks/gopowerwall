package tedapi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/teslapower"
	"github.com/blackbirdworks/gopowerwall/powerwall/tedapi"
)

const (
	v1rTimeout  = 5 * time.Second
	v1rPoolSize = 2
	rsaKeyBits  = 2048
)

// newTLSServer starts a self-signed TLS test server and registers its cleanup.
func newTLSServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()

	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)

	return srv
}

// hostOf returns the host:port of a test server.
func hostOf(srv *httptest.Server) string {
	return srv.Listener.Addr().String()
}

// generateRSAKeyFile writes an RSA private key PEM to a temp file, PKCS1 or
// PKCS8 encoded per pkcs8, and returns its path.
func generateRSAKeyFile(t *testing.T, dir, name string, pkcs8 bool) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, rsaKeyBits)
	require.NoError(t, err)

	var der []byte
	blockType := "RSA PRIVATE KEY"
	if pkcs8 {
		der, err = x509.MarshalPKCS8PrivateKey(key)
		blockType = "PRIVATE KEY"
	} else {
		der = x509.MarshalPKCS1PrivateKey(key)
	}
	require.NoError(t, err)

	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()

	require.NoError(t, pem.Encode(f, &pem.Block{Type: blockType, Bytes: der}))

	return path
}

func TestNewTEDAPIv1r(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	require.NoError(t, err)
	ecPath := filepath.Join(dir, "ec.pem")
	require.NoError(t, os.WriteFile(ecPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}), 0o600))

	garbagePath := filepath.Join(dir, "garbage.pem")
	require.NoError(t, os.WriteFile(
		garbagePath,
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a key")}),
		0o600,
	))

	notPEMPath := filepath.Join(dir, "notpem.txt")
	require.NoError(t, os.WriteFile(notPEMPath, []byte("this is not PEM data"), 0o600))

	type testCase struct {
		keyPath func() string
		name    string
		wantErr bool
	}

	cases := []testCase{
		{
			name:    "PKCS1 RSA key succeeds",
			keyPath: func() string { return generateRSAKeyFile(t, dir, "pkcs1.pem", false) },
		},
		{
			name:    "PKCS8 RSA key succeeds",
			keyPath: func() string { return generateRSAKeyFile(t, dir, "pkcs8.pem", true) },
		},
		{
			name:    "missing key file",
			keyPath: func() string { return filepath.Join(dir, "does-not-exist.pem") },
			wantErr: true,
		},
		{
			name:    "non-PEM content",
			keyPath: func() string { return notPEMPath },
			wantErr: true,
		},
		{
			name:    "PEM block that is not a valid key",
			keyPath: func() string { return garbagePath },
			wantErr: true,
		},
		{
			name:    "PKCS8 key that is not RSA",
			keyPath: func() string { return ecPath },
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, newErr := tedapi.NewTEDAPIv1r("host", "pwd", tc.keyPath(), v1rTimeout, v1rPoolSize)
			if tc.wantErr {
				require.ErrorIs(t, newErr, models.ErrRSAKeyParse)
				assert.Nil(t, v)

				return
			}
			require.NoError(t, newErr)
			require.NotNil(t, v)
			assert.NotEmpty(t, v.KeyFingerprint)
		})
	}
}

func newV1r(t *testing.T, host string) *tedapi.TEDAPIv1r {
	t.Helper()

	dir := t.TempDir()
	keyPath := generateRSAKeyFile(t, dir, "key.pem", false)
	v, err := tedapi.NewTEDAPIv1r(host, "gwpass", keyPath, v1rTimeout, v1rPoolSize)
	require.NoError(t, err)

	return v
}

func TestV1rLogin(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantErrIs error
		handler   http.HandlerFunc
		name      string
		noServer  bool
		wantErr   bool
	}

	cases := []testCase{
		{
			name: "success",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"token":"abc123"}`))
			},
		},
		{
			name: "non-200 status returns ErrLogin",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
			wantErrIs: models.ErrLogin,
		},
		{
			name: "malformed JSON body returns an error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`not-json`))
			},
			wantErr: true,
		},
		{
			name:     "unreachable host returns an error",
			noServer: true,
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host := "127.0.0.1:1"
			if tc.handler != nil {
				host = hostOf(newTLSServer(t, tc.handler))
			}
			v := newV1r(t, host)
			err := v.Login(t.Context())

			switch {
			case tc.wantErrIs != nil:
				require.ErrorIs(t, err, tc.wantErrIs)
			case tc.wantErr:
				require.Error(t, err)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	return buf.Bytes()
}

func TestV1rGetDin(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantErr error
		handler func(w http.ResponseWriter, r *http.Request)
		name    string
		wantDin string
		preAuth bool
		rawErr  bool
	}

	cases := []testCase{
		{
			name: "success returns the trimmed body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("  1232100-00-E--TG1234567890G1  \n"))
			},
			wantDin: "1232100-00-E--TG1234567890G1",
		},
		{
			name: "success decompresses gzipped body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(gzipBytes(t, []byte("  1232100-00-E--TG9876543210G2  \n")))
			},
			wantDin: "1232100-00-E--TG9876543210G2",
		},
		{
			name:    "sends the bearer token when logged in",
			preAuth: true,
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok-xyz"}`))
				case "/tedapi/din":
					assert.Equal(t, "Bearer tok-xyz", r.Header.Get("Authorization"))
					_, _ = w.Write([]byte("din-value"))
				}
			},
			wantDin: "din-value",
		},
		{
			name: "non-200 status returns ErrUnexpectedStatus",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			wantErr: models.ErrUnexpectedStatus,
		},
		{
			name:   "unreachable host returns an error",
			rawErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host := "127.0.0.1:1"
			if tc.handler != nil {
				srv := newTLSServer(t, tc.handler)
				host = srv.Listener.Addr().String()
			}
			v := newV1r(t, host)
			if tc.preAuth {
				require.NoError(t, v.Login(t.Context()))
			}

			din, err := v.GetDin(t.Context())
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.rawErr:
				require.Error(t, err)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.wantDin, din)
			}
		})
	}
}

func TestV1rBuildTLVPayload(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name    string
		din     string
		wantErr error
		inner   []byte
		want    []byte
	}

	cases := []testCase{
		{
			name:  "a normal din encodes a valid TLV payload",
			din:   "DIN1",
			inner: []byte{0xAA, 0xBB},
			want: []byte{
				0x00, 0x01, 0x07, // signature type = RSA(7)
				0x01, 0x01, 0x07, // domain = ENERGY_DEVICE(7)
				0x02, 0x04, 'D', 'I', 'N', '1', // personalization = din
				0x04, 0x04, 0x01, 0x02, 0x03, 0x04, // expires at, big-endian
				0xFF,       // end tag
				0xAA, 0xBB, // inner payload appended
			},
		},
		{
			name:    "a din over the single-byte length prefix is rejected",
			din:     strings.Repeat("D", 256),
			inner:   []byte{0xAA},
			wantErr: models.ErrDinTooLong,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := newV1r(t, "127.0.0.1:1")
			got, err := v.BuildTLVPayload(tc.din, 0x01020304, tc.inner)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestV1rSignProducesAVerifiableSignature(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := generateRSAKeyFile(t, dir, "key.pem", false)
	v, err := tedapi.NewTEDAPIv1r("host", "pwd", keyPath, v1rTimeout, v1rPoolSize)
	require.NoError(t, err)

	keyBytes, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	block, _ := pem.Decode(keyBytes)
	require.NotNil(t, block)
	privKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	require.NoError(t, err)

	payload := []byte("some tlv payload")
	sig, err := v.Sign(payload)
	require.NoError(t, err)

	hashed := sha512.Sum512(payload)
	assert.NoError(t, rsa.VerifyPKCS1v15(&privKey.PublicKey, crypto.SHA512, hashed[:], sig))
}

// readRoutableEnvelope decodes the request body as a RoutableMessage and
// returns the embedded MessageEnvelope.
func readRoutableEnvelope(t *testing.T, r *http.Request) *combined.MessageEnvelope {
	t.Helper()

	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)

	var routable combined.RoutableMessage
	require.NoError(t, proto.Unmarshal(body, &routable))
	require.NotNil(t, routable.GetSignatureData())

	var env combined.MessageEnvelope
	require.NoError(t, proto.Unmarshal(routable.GetProtobufMessageAsBytes(), &env))

	return &env
}

func writeRoutableEnvelope(t *testing.T, w http.ResponseWriter, env *combined.MessageEnvelope) {
	t.Helper()

	envBytes, err := proto.Marshal(env)
	require.NoError(t, err)
	routable := &combined.RoutableMessage{
		Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{ProtobufMessageAsBytes: envBytes},
	}
	data, err := proto.Marshal(routable)
	require.NoError(t, err)
	_, _ = w.Write(data)
}

func writeRoutableFault(t *testing.T, w http.ResponseWriter, fault combined.MessageFault_E) {
	t.Helper()

	routable := &combined.RoutableMessage{
		SignedMessageStatus: &combined.MessageStatus{MessageFault: fault},
	}
	data, err := proto.Marshal(routable)
	require.NoError(t, err)
	_, _ = w.Write(data)
}

func TestV1rPostV1r(t *testing.T) {
	t.Parallel()

	t.Run("success returns the inner protobuf bytes", func(t *testing.T) {
		t.Parallel()

		respEnv := &combined.MessageEnvelope{Sender: &combined.Participant{Id: &combined.Participant_Din{Din: "abc"}}}
		handler := func(w http.ResponseWriter, r *http.Request) {
			readRoutableEnvelope(t, r)
			writeRoutableEnvelope(t, w, respEnv)
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		reqEnv := &combined.MessageEnvelope{Sender: &combined.Participant{Id: &combined.Participant_Din{Din: "req"}}}
		reqEnvBytes, err := proto.Marshal(reqEnv)
		require.NoError(t, err)

		out, err := v.PostV1r(t.Context(), reqEnvBytes, "din1")
		require.NoError(t, err)

		var gotEnv combined.MessageEnvelope
		require.NoError(t, proto.Unmarshal(out, &gotEnv))
		assert.Equal(t, "abc", gotEnv.GetSender().GetDin())
	})

	t.Run("401 triggers a re-login and retry", func(t *testing.T) {
		t.Parallel()

		var postCalls atomic.Int32
		respEnv := &combined.MessageEnvelope{}
		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				_, _ = w.Write([]byte(`{"token":"new-token"}`))
			case "/tedapi/v1r":
				n := postCalls.Add(1)
				if n == 1 {
					w.WriteHeader(http.StatusUnauthorized)

					return
				}
				writeRoutableEnvelope(t, w, respEnv)
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.PostV1r(t.Context(), []byte("x"), "din1")
		require.NoError(t, err)
		assert.Equal(t, int32(2), postCalls.Load())
	})

	t.Run("unknown key id fault maps to ErrUnknownKeyID", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			writeRoutableFault(t, w, combined.MessageFault_E_MESSAGEFAULT_ERROR_UNKNOWN_KEY_ID)
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.PostV1r(t.Context(), []byte("x"), "din1")
		require.ErrorIs(t, err, models.ErrUnknownKeyID)
	})

	t.Run("other fault maps to ErrMessageFault", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			writeRoutableFault(t, w, combined.MessageFault_E_MESSAGEFAULT_ERROR_BUSY)
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.PostV1r(t.Context(), []byte("x"), "din1")
		require.ErrorIs(t, err, models.ErrMessageFault)
	})

	t.Run("non-200 after failed re-login returns ErrUnexpectedStatus", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/login/Basic":
				w.WriteHeader(http.StatusUnauthorized)
			case "/tedapi/v1r":
				w.WriteHeader(http.StatusForbidden)
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.PostV1r(t.Context(), []byte("x"), "din1")
		require.ErrorIs(t, err, models.ErrUnexpectedStatus)
	})

	t.Run("malformed response body returns an unmarshal error", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.PostV1r(t.Context(), []byte("x"), "din1")
		require.Error(t, err)
	})

	t.Run("context cancellation aborts the request", func(t *testing.T) {
		t.Parallel()

		v := newV1r(t, "127.0.0.1:1")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := v.PostV1r(ctx, []byte("x"), "din1")
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("empty din is rejected without sending request", func(t *testing.T) {
		t.Parallel()

		v := newV1r(t, "127.0.0.1:1")
		_, err := v.PostV1r(t.Context(), []byte("x"), "")
		require.ErrorIs(t, err, tedapi.ErrNoDin)
	})
}

// TestV1rScheduleMaxBackupValidatesDuration is a regression test for a
// go/incorrect-integer-conversion CodeQL finding: ScheduleMaxBackup narrowed
// its int durationSeconds argument into a uint32 wire field with no range
// check, so a negative value would wrap to roughly 4.29 billion seconds and
// a value above math.MaxUint32 would silently truncate - either way
// scheduling a wildly wrong backup event on real hardware.
//
// The host is deliberately unreachable ("127.0.0.1:1"): every case reaches
// the network and fails, so an out-of-range case is distinguished from an
// in-range one only by whether ErrInvalidBackupDuration was the cause. That
// proves validation runs (and rejects, or lets through) before any network
// call or uint32 conversion is attempted.
func TestV1rScheduleMaxBackupValidatesDuration(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name            string
		durationSeconds int
		wantValidateErr bool
	}

	cases := []testCase{
		{
			name:            "negative duration is rejected",
			durationSeconds: -1,
			wantValidateErr: true,
		},
		{
			name:            "zero is within range",
			durationSeconds: 0,
			wantValidateErr: false,
		},
		{
			name:            "a normal duration is within range",
			durationSeconds: 3600,
			wantValidateErr: false,
		},
		{
			name:            "the maximum representable duration is the boundary and is accepted",
			durationSeconds: math.MaxUint32,
			wantValidateErr: false,
		},
		{
			name:            "one past the maximum is rejected",
			durationSeconds: math.MaxUint32 + 1,
			wantValidateErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v := newV1r(t, "127.0.0.1:1")
			_, err := v.ScheduleMaxBackup(t.Context(), tc.durationSeconds)
			require.Error(t, err, "127.0.0.1:1 is unreachable, every case must fail somehow")

			if tc.wantValidateErr {
				assert.ErrorIs(t, err, models.ErrInvalidBackupDuration)

				return
			}
			assert.NotErrorIs(
				t, err, models.ErrInvalidBackupDuration,
				"an in-range duration must not be rejected by validation",
			)
		})
	}
}

func TestV1rScheduleAndCancelMaxBackup(t *testing.T) {
	t.Parallel()

	t.Run("schedules successfully and clamps short durations", func(t *testing.T) {
		t.Parallel()

		var lastDuration atomic.Uint32
		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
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
					duration := teg.GetScheduleManualBackupEventRequest().GetSchedulingInfo().GetDurationSeconds()
					lastDuration.Store(duration)
					writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
						Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
							Message: &combined.TEGMessages_ScheduleManualBackupEventResponse{
								ScheduleManualBackupEventResponse: &combined.TEGAPIScheduleManualBackupEventResponse{},
							},
						}},
					})
				}
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		ok, err := v.ScheduleMaxBackup(t.Context(), 5)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, uint32(60), lastDuration.Load(), "durations under 60s should be clamped")
	})

	t.Run("response missing the expected oneof returns ErrUnexpectedResponse", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{})
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.ScheduleMaxBackup(t.Context(), 120)
		require.ErrorIs(t, err, models.ErrUnexpectedResponse)
	})

	t.Run("GetDin failure short-circuits scheduling", func(t *testing.T) {
		t.Parallel()

		v := newV1r(t, "127.0.0.1:1")
		_, err := v.ScheduleMaxBackup(t.Context(), 120)
		require.Error(t, err)
	})

	t.Run("cancel succeeds", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
					Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
						Message: &combined.TEGMessages_CancelManualBackupEventResponse{
							CancelManualBackupEventResponse: &combined.TEGAPICancelManualBackupEventResponse{},
						},
					}},
				})
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		ok, err := v.CancelMaxBackup(t.Context())
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("cancel with unexpected response returns ErrUnexpectedResponse", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{})
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.CancelMaxBackup(t.Context())
		require.ErrorIs(t, err, models.ErrUnexpectedResponse)
	})
}

func TestV1rGetBackupEvents(t *testing.T) {
	t.Parallel()

	t.Run("success decodes events and the manual backup event", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{
					Payload: &combined.MessageEnvelope_Teg{Teg: &combined.TEGMessages{
						Message: &combined.TEGMessages_GetBackupEventsResponse{
							GetBackupEventsResponse: &combined.TEGAPIGetBackupEventsResponse{
								BackupEvents: []*combined.BackupEvent{
									{
										Id:   "evt-1",
										Name: "storm watch",
										SchedulingInfo: &combined.ControlEventSchedulingInfo{
											DurationSeconds: 3600,
											Priority:        1,
										},
									},
								},
								ManualBackupEvent: &combined.ManualBackupEvent{
									SchedulingInfo: &combined.ControlEventSchedulingInfo{
										DurationSeconds: 7200,
										Priority:        2,
									},
								},
							},
						},
					}},
				})
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		out, err := v.GetBackupEvents(t.Context())
		require.NoError(t, err)

		events, ok := out["backup_events"].([]any)
		require.True(t, ok)
		require.Len(t, events, 1)
		evt, ok := events[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "evt-1", evt["id"])
		assert.Equal(t, "storm watch", evt["name"])
		assert.Equal(t, uint32(3600), evt["duration_seconds"])

		manual, ok := out["manual_backup_event"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, uint32(7200), manual["duration_seconds"])
	})

	t.Run("empty response returns ErrEmptyResponse", func(t *testing.T) {
		t.Parallel()

		handler := func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tedapi/din":
				_, _ = w.Write([]byte("din1"))
			case "/tedapi/v1r":
				writeRoutableEnvelope(t, w, &combined.MessageEnvelope{})
			}
		}
		srv := newTLSServer(t, handler)
		v := newV1r(t, srv.Listener.Addr().String())

		_, err := v.GetBackupEvents(t.Context())
		require.ErrorIs(t, err, models.ErrEmptyResponse)
	})

	t.Run("GetDin failure short-circuits the request", func(t *testing.T) {
		t.Parallel()

		v := newV1r(t, "127.0.0.1:1")
		_, err := v.GetBackupEvents(t.Context())
		require.Error(t, err)
	})
}

func TestV1rAPIGet(t *testing.T) {
	t.Parallel()

	type testCase struct {
		wantErrIs error
		name      string
		body      string
		status    int
		wantIsMap bool
	}

	cases := []testCase{
		{name: "JSON body decodes to a map", body: `{"status":"StatusUp"}`, status: http.StatusOK, wantIsMap: true},
		{name: "non-JSON body falls back to a string", body: "plain", status: http.StatusOK},
		{
			name:      "non-200 status returns ErrUnexpectedStatus",
			status:    http.StatusInternalServerError,
			wantErrIs: models.ErrUnexpectedStatus,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}
			srv := newTLSServer(t, handler)
			v := newV1r(t, srv.Listener.Addr().String())

			res, err := v.APIGet(t.Context(), "/api/sitemaster")
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)

				return
			}
			require.NoError(t, err)
			if tc.wantIsMap {
				_, ok := res.(map[string]any)
				assert.True(t, ok)

				return
			}
			_, ok := res.(string)
			assert.True(t, ok)
		})
	}
}

func TestV1rAPIGetAppliesBearerToken(t *testing.T) {
	t.Parallel()

	var gotAuth string
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/login/Basic":
			_, _ = w.Write([]byte(`{"token":"apitoken"}`))
		default:
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{}`))
		}
	}
	srv := newTLSServer(t, handler)
	v := newV1r(t, srv.Listener.Addr().String())
	require.NoError(t, v.Login(t.Context()))

	_, err := v.APIGet(t.Context(), "/api/status")
	require.NoError(t, err)
	assert.Equal(t, "Bearer apitoken", gotAuth)
}

func TestV1rAPIGetContextCancellation(t *testing.T) {
	t.Parallel()

	v := newV1r(t, "127.0.0.1:1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := v.APIGet(ctx, "/api/status")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestV1rAPIGetReAuthRetry(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name       string
		firstCode  int
		loginCode  int
		retryCode  int
		wantErr    bool
		wantTokens bool
	}

	for _, tc := range []testCase{
		{
			name:       "401 triggers re-login and succeeds on retry",
			firstCode:  http.StatusUnauthorized,
			loginCode:  http.StatusOK,
			retryCode:  http.StatusOK,
			wantTokens: true,
		},
		{
			name:       "403 triggers re-login and succeeds on retry",
			firstCode:  http.StatusForbidden,
			loginCode:  http.StatusOK,
			retryCode:  http.StatusOK,
			wantTokens: true,
		},
		{
			name:      "401 with failing re-login returns login error",
			firstCode: http.StatusUnauthorized,
			loginCode: http.StatusUnauthorized,
			retryCode: http.StatusOK,
			wantErr:   true,
		},
		{
			name:       "401 with retry still unauthorized returns ErrUnexpectedStatus",
			firstCode:  http.StatusUnauthorized,
			loginCode:  http.StatusOK,
			retryCode:  http.StatusUnauthorized,
			wantErr:    true,
			wantTokens: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var getCalls atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					w.WriteHeader(tc.loginCode)
					if tc.loginCode == http.StatusOK {
						_, _ = w.Write([]byte(`{"token":"refreshed-token"}`))
					}
				case "/api/meters/aggregates":
					call := getCalls.Add(1)
					if call == 1 {
						w.WriteHeader(tc.firstCode)

						return
					}
					assert.Equal(t, "Bearer refreshed-token", r.Header.Get("Authorization"))
					w.WriteHeader(tc.retryCode)
					_, _ = w.Write([]byte(`{"site":{"instant_power":123}}`))
				}
			}

			srv := newTLSServer(t, handler)
			v := newV1r(t, hostOf(srv))
			assert.False(t, v.HasToken())

			res, err := v.APIGet(t.Context(), "/api/meters/aggregates")
			assert.Equal(t, tc.wantTokens, v.HasToken())
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			m, ok := res.(map[string]any)
			require.True(t, ok)
			assert.Contains(t, m, "site")
		})
	}
}

func TestV1rDispatchAndResumeBattery(t *testing.T) {
	t.Parallel()

	type dispatchTestCase struct {
		wantErrIs       error
		respEnv         *combined.MessageEnvelope
		name            string
		din             string
		powerWatts      float64
		durationSeconds int
		wantErr         bool
	}

	okDispatchEnv := &combined.MessageEnvelope{
		Payload: &combined.MessageEnvelope_Teg{
			Teg: &combined.TEGMessages{
				Message: &combined.TEGMessages_DispatchBatteryPowerResponse{
					DispatchBatteryPowerResponse: &combined.TEGAPIDispatchBatteryPowerResponse{},
				},
			},
		},
	}
	commonErrEnv := &combined.MessageEnvelope{
		Payload: &combined.MessageEnvelope_Common{
			Common: &combined.CommonMessages{
				Message: &combined.CommonMessages_ErrorResponse{
					ErrorResponse: &combined.CommonAPIErrorResponse{
						Status: &combined.CommandStatus{
							Code:    12,
							Message: "rejected by gateway",
						},
					},
				},
			},
		},
	}

	for _, tc := range []dispatchTestCase{
		{
			name:            "discharge setpoint succeeds",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      5000.0,
			durationSeconds: 300,
			respEnv:         okDispatchEnv,
		},
		{
			name:            "charge setpoint succeeds",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      -3500.0,
			durationSeconds: 600,
			respEnv:         okDispatchEnv,
		},
		{
			name:            "zero hold setpoint succeeds",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      0.0,
			durationSeconds: 60,
			respEnv:         okDispatchEnv,
		},
		{
			name:            "invalid duration rejected before network call",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      1000.0,
			durationSeconds: 0,
			wantErrIs:       models.ErrInvalidBatteryDispatch,
		},
		{
			name:            "common error_response surfaces ErrUnexpectedResponse",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      1000.0,
			durationSeconds: 60,
			respEnv:         commonErrEnv,
			wantErrIs:       models.ErrUnexpectedResponse,
		},
		{
			name:            "missing dispatch response surfaces ErrUnexpectedResponse",
			din:             "1232100-00-E--TG1234567890G1",
			powerWatts:      1000.0,
			durationSeconds: 60,
			respEnv:         &combined.MessageEnvelope{},
			wantErrIs:       models.ErrUnexpectedResponse,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotPower atomic.Int64
			var gotDuration atomic.Uint32
			handler := func(w http.ResponseWriter, r *http.Request) {
				env := readRoutableEnvelope(t, r)
				if req := env.GetTeg().GetDispatchBatteryPowerRequest(); req != nil {
					if rp := req.GetRealPower(); rp != nil {
						gotPower.Store(int64(rp.GetPowerWatts()))
						gotDuration.Store(rp.GetDurationSeconds())
					}
				}
				writeRoutableEnvelope(t, w, tc.respEnv)
			}
			srv := newTLSServer(t, handler)
			v := newV1r(t, hostOf(srv))

			res, err := v.DispatchBatteryPower(t.Context(), tc.din, tc.powerWatts, tc.durationSeconds)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)

				return
			}
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			assert.InDelta(t, tc.powerWatts, res.PowerWatts, 0.001)
			assert.Equal(t, tc.durationSeconds, res.DurationSeconds)
			assert.Equal(t, int64(tc.powerWatts), gotPower.Load())
			assert.Equal(t, uint32(tc.durationSeconds), gotDuration.Load())
		})
	}

	type resumeTestCase struct {
		wantErrIs error
		respEnv   *combined.MessageEnvelope
		name      string
		din       string
	}

	for _, tc := range []resumeTestCase{
		{
			name:    "resume sends ResumeDeviceOperatingMode and returns ResumeBatteryOperation true",
			din:     "1232100-00-E--TG1234567890G1",
			respEnv: okDispatchEnv,
		},
		{
			name:      "resume with common error_response returns ErrUnexpectedResponse",
			din:       "1232100-00-E--TG1234567890G1",
			respEnv:   commonErrEnv,
			wantErrIs: models.ErrUnexpectedResponse,
		},
		{
			name:      "resume with missing response returns ErrUnexpectedResponse",
			din:       "1232100-00-E--TG1234567890G1",
			respEnv:   &combined.MessageEnvelope{},
			wantErrIs: models.ErrUnexpectedResponse,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var sawResume atomic.Bool
			handler := func(w http.ResponseWriter, r *http.Request) {
				env := readRoutableEnvelope(t, r)
				if req := env.GetTeg().GetDispatchBatteryPowerRequest(); req != nil {
					if req.GetResumeDeviceMode() != nil {
						sawResume.Store(true)
					}
				}
				writeRoutableEnvelope(t, w, tc.respEnv)
			}
			srv := newTLSServer(t, handler)
			v := newV1r(t, hostOf(srv))

			res, err := v.ResumeBatteryOperation(t.Context(), tc.din)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)

				return
			}
			require.NoError(t, err)
			assert.True(t, res.ResumeBatteryOperation)
			assert.True(t, sawResume.Load())
		})
	}
}

func TestSendIslandMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		wantResult any
		name       string
		mode       int
		resultVal  int32
		force      bool
		sendResult bool
		wantErr    bool
	}{
		{
			name:    "invalid mode returns error",
			mode:    2,
			wantErr: true,
		},
		{
			name:       "reconnect mode 1 success with result 1",
			mode:       1,
			force:      false,
			resultVal:  1,
			sendResult: true,
			wantResult: int32(1),
		},
		{
			name:       "off-grid mode 6 with force success",
			mode:       6,
			force:      true,
			resultVal:  1,
			sendResult: true,
			wantResult: int32(1),
		},
		{
			name:       "response without result returns nil result",
			mode:       1,
			force:      false,
			sendResult: false,
			wantResult: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login/Basic":
					_, _ = w.Write([]byte(`{"token":"tok"}`))
				case "/tedapi/v1r":
					// Read the incoming signed request
					readRoutableEnvelope(t, r)

					// Build response
					var tegResp *teslapower.TEGMessages
					if tc.sendResult {
						tegResp = &teslapower.TEGMessages{
							Message: &teslapower.TEGMessages_SetIslandModeResponse{
								SetIslandModeResponse: &teslapower.TEGAPISetIslandModeResponse{
									Result: tc.resultVal,
								},
							},
						}
					} else {
						tegResp = &teslapower.TEGMessages{}
					}

					respEnv := &teslapower.MessageEnvelope{
						DeliveryChannel: 1,
						Sender: &teslapower.Participant{
							Id: &teslapower.Participant_Din{Din: "testdin"},
						},
						Payload: &teslapower.MessageEnvelope_Teg{
							Teg: tegResp,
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
			v := newV1r(t, srv.Listener.Addr().String())
			require.NoError(t, v.Login(t.Context()))

			res, err := v.SendIslandMode(t.Context(), "testdin", tc.mode, tc.force)
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.mode, res["mode"])
			assert.Equal(t, tc.force, res["force"])
			assert.Equal(t, tc.wantResult, res["result"])
		})
	}
}

func TestV1rIsRequestFault(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name  string
		fault combined.MessageFault_E
		want  bool
	}

	for _, tc := range []testCase{
		{
			name:  "BUSY is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_BUSY,
			want:  true,
		},
		{
			name:  "TIMEOUT is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT,
			want:  true,
		},
		{
			name:  "INVALID_COMMAND is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_INVALID_COMMAND,
			want:  true,
		},
		{
			name:  "DECODING is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_DECODING,
			want:  true,
		},
		{
			name:  "INTERNAL is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_INTERNAL,
			want:  true,
		},
		{
			name:  "BAD_PARAMETER is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_BAD_PARAMETER,
			want:  true,
		},
		{
			name:  "REMOTE_SERVICE_REQUEST_NOT_SUPPORTED is request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_REMOTE_SERVICE_REQUEST_NOT_SUPPORTED,
			want:  true,
		},
		{
			name:  "NONE is not request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_NONE,
			want:  false,
		},
		{
			name:  "UNKNOWN_KEY_ID is not request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_UNKNOWN_KEY_ID,
			want:  false,
		},
		{
			name:  "INVALID_SIGNATURE is not request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_INVALID_SIGNATURE,
			want:  false,
		},
		{
			name:  "TIME_EXPIRED is not request fault",
			fault: combined.MessageFault_E_MESSAGEFAULT_ERROR_TIME_EXPIRED,
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, tedapi.IsRequestFault(tc.fault))
		})
	}
}

func TestV1rPostV1rReplyHandling(t *testing.T) {
	t.Parallel()

	type testCase struct {
		buildResp func(t *testing.T) []byte
		name      string
		wantErrIs []error
		wantErr   bool
	}

	for _, tc := range []testCase{
		{
			name: "plain-text authorization not verified returns ErrAuthNotVerified",
			buildResp: func(t *testing.T) []byte {
				t.Helper()
				b, err := proto.Marshal(&combined.RoutableMessage{
					Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
						ProtobufMessageAsBytes: []byte("v1r: client authorization not verified"),
					},
				})
				require.NoError(t, err)

				return b
			},
			wantErr:   true,
			wantErrIs: []error{models.ErrLogin, models.ErrAuthNotVerified},
		},
		{
			name: "valid protobuf payload whose WiFi SSID contains authorization not verified succeeds",
			buildResp: func(t *testing.T) []byte {
				t.Helper()
				envBytes, err := proto.Marshal(&combined.MessageEnvelope{
					Payload: &combined.MessageEnvelope_Common{
						Common: &combined.CommonMessages{
							Message: &combined.CommonMessages_GetNetworkingStatusResponse{
								GetNetworkingStatusResponse: &combined.CommonAPIGetNetworkingStatusResponse{
									WifiConfig: &combined.WifiConfig{
										Ssid:         "authorization not verified",
										SecurityType: combined.WifiNetworkSecurityType_WIFI_NETWORK_SECURITY_TYPE_WPA2_PERSONAL,
									},
								},
							},
						},
					},
				})
				require.NoError(t, err)
				b, err := proto.Marshal(&combined.RoutableMessage{
					Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
						ProtobufMessageAsBytes: envBytes,
					},
				})
				require.NoError(t, err)

				return b
			},
			wantErr: false,
		},
		{
			name: "authorization not verified in envelope outside payload returns ErrAuthNotVerified",
			buildResp: func(t *testing.T) []byte {
				t.Helper()
				envBytes, err := proto.Marshal(&combined.MessageEnvelope{})
				require.NoError(t, err)
				b, err := proto.Marshal(&combined.RoutableMessage{
					Uuid: []byte("authorization not verified"),
					Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
						ProtobufMessageAsBytes: envBytes,
					},
				})
				require.NoError(t, err)

				return b
			},
			wantErr:   true,
			wantErrIs: []error{models.ErrLogin, models.ErrAuthNotVerified},
		},
		{
			name: "request fault matches both ErrMessageFault and ErrRequestFault",
			buildResp: func(t *testing.T) []byte {
				t.Helper()
				b, err := proto.Marshal(&combined.RoutableMessage{
					SignedMessageStatus: &combined.MessageStatus{
						MessageFault: combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT,
					},
				})
				require.NoError(t, err)

				return b
			},
			wantErr:   true,
			wantErrIs: []error{models.ErrMessageFault, models.ErrRequestFault},
		},
		{
			name: "signature fault matches ErrMessageFault and not ErrRequestFault",
			buildResp: func(t *testing.T) []byte {
				t.Helper()
				b, err := proto.Marshal(&combined.RoutableMessage{
					SignedMessageStatus: &combined.MessageStatus{
						MessageFault: combined.MessageFault_E_MESSAGEFAULT_ERROR_INVALID_SIGNATURE,
					},
				})
				require.NoError(t, err)

				return b
			},
			wantErr:   true,
			wantErrIs: []error{models.ErrMessageFault},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			respBytes := tc.buildResp(t)
			srv := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
				readRoutableEnvelope(t, r)
				_, _ = w.Write(respBytes)
			})
			v := newV1r(t, srv.Listener.Addr().String())
			reqBytes, marshalErr := proto.Marshal(&combined.MessageEnvelope{
				Sender: &combined.Participant{Id: &combined.Participant_Din{Din: "req"}},
			})
			require.NoError(t, marshalErr)

			out, err := v.PostV1r(t.Context(), reqBytes, "din1")
			if !tc.wantErr {
				require.NoError(t, err)
				assert.NotEmpty(t, out)

				return
			}
			require.Error(t, err)
			for _, target := range tc.wantErrIs {
				require.ErrorIs(t, err, target)
			}
			if tc.name == "signature fault matches ErrMessageFault and not ErrRequestFault" {
				assert.NotErrorIs(t, err, models.ErrRequestFault)
			}
		})
	}
}
