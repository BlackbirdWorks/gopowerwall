package tedapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/pkgs/cache"
	"github.com/blackbirdworks/gopowerwall/pkgs/logger"
	"github.com/blackbirdworks/gopowerwall/pkgs/lookup"
	"github.com/blackbirdworks/gopowerwall/pkgs/validation"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
	"github.com/blackbirdworks/gopowerwall/powerwall/stubs"

	"google.golang.org/protobuf/proto"
)

const (
	// DefaultGWIP is the default Gateway WiFi IP.
	DefaultGWIP = "192.168.91.1"

	gzipMagicByte0           = 0x1f
	gzipMagicByte1           = 0x8b
	defaultReserve           = 20.0
	defaultSiteName          = "Powerwall"
	defaultTimezone          = "America/Los_Angeles"
	statusKey                = "status"
	statusSuccess            = "success"
	siteNameKey              = "site_name"
	unknownStr               = "unknown"
	customerParticipantLocal = 2
	nominalPackEnergy        = 13500.0
	minGzipHeaderLen         = 2

	keyPartNumber            = "partNumber"
	keySerialNumber          = "serialNumber"
	keyAlerts                = "alerts"
	keyComponentParentDin    = "componentParentDin"
	keyFirmwareVersion       = "firmwareVersion"
	keyLastCommunicationTime = "lastCommunicationTime"
	keyManufacturer          = "manufacturer"
	valTesla                 = "TESLA"
	keyTeslaEnergyEcu        = "teslaEnergyEcuAttributes"
	keyEcuType               = "ecuType"

	ecuTypeTHC    = 224
	ecuTypePOD    = 226
	ecuTypePINV   = 253
	ecuTypeSYNC   = 259
	ecuTypeSTSTSM = 207
	ecuTypeTEMSA  = 300

	sigPodAvailableChargePower = "POD_available_charge_power"
	sigPodAvailableDischgPower = "POD_available_dischg_power"

	meterSite      = "site"
	meterSolar     = "solar"
	meterBattery   = "battery"
	meterLoad      = "load"
	meterGenerator = "generator"

	wifiV1rReadyTTL = 60 * time.Second
	nativeFailRetry = 300 * time.Second
	lanTripAfter    = 3
)

// Client connects to the Tesla TEDAPI interface over WiFi or LAN.
type Client struct {
	configTime            time.Time
	wifiV1rReadyUntil     time.Time
	nativeFailUntil       time.Time
	nativeStatusFailUntil time.Time
	v1r                   *TEDAPIv1r
	wifiV1r               *TEDAPIv1r
	cache                 *cache.ResponseCache
	client                *http.Client
	configCache           map[string]any
	lastNativeAggregates  map[string]any
	lastNativeStatus      map[string]any
	host                  string
	gwPwd                 string
	din                   string
	apiVersion            models.TEDAPIApiVersion
	authMode              models.AuthMode
	configHash            []byte
	poolMaxSize           int
	lanFailCount          int
	configTTL             time.Duration
	timeout               time.Duration
	mu                    sync.Mutex
	pw3                   bool
	failover              bool
	wifiV1rFallback       bool
	lanFailed             bool
}

// NewClient creates a new Client instance.
func NewClient(
	host, gwPwd string,
	timeout, cacheTTL time.Duration,
	poolMaxSize int,
	apiVersion models.TEDAPIApiVersion,
	authMode models.AuthMode,
) *Client {
	if host == "" {
		host = DefaultGWIP
	}

	transport := &http.Transport{
		//nolint:gosec // Local Powerwall gateway uses self-signed HTTPS certificate.
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		MaxIdleConns:        poolMaxSize,
		MaxIdleConnsPerHost: poolMaxSize,
		DisableKeepAlives:   poolMaxSize == 0,
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}

	return &Client{
		host:        host,
		gwPwd:       gwPwd,
		timeout:     timeout,
		poolMaxSize: poolMaxSize,
		apiVersion:  apiVersion,
		authMode:    authMode,
		cache:       cache.NewResponseCache(cacheTTL),
		configTTL:   cacheTTL,
		client:      client,
		failover:    true,
	}
}

// SetV1rTransport sets the v1r transport for RSA-signed wired LAN access.
func (c *Client) SetV1rTransport(v1r *TEDAPIv1r) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v1r = v1r
	c.pw3 = true
}

// SetWiFiV1rTransport sets the secondary signed-v1r transport over WiFi for opt-in failover.
func (c *Client) SetWiFiV1rTransport(wifiV1r *TEDAPIv1r) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wifiV1r = wifiV1r
}

// SetFailover configures failover and strict signed WiFi-v1r fallback behavior.
func (c *Client) SetFailover(failover, wifiV1rFallback bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failover = failover
	c.wifiV1rFallback = wifiV1rFallback
}

// SetLANFailed marks whether the wired LAN v1r transport has tripped failover.
// Resetting LAN failure also clears cached WiFi-v1r probe readiness so the next
// failover episode re-probes before writing.
func (c *Client) SetLANFailed(failed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lanFailed = failed
	if !failed {
		c.lanFailCount = 0
		c.wifiV1rReadyUntil = time.Time{}
	}
}

// LANFailCount returns the consecutive non-request-fault LAN v1r failure count.
func (c *Client) LANFailCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lanFailCount
}

func (c *Client) isPrimaryLANTransport(transport *TEDAPIv1r) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return transport != nil && transport == c.v1r
}

// recordLANResult updates the LAN->WiFi failover counter. A nil error resets
// the count; a request-level fault (models.ErrRequestFault) means the gateway
// answered and refused one request, so it neither increments nor resets the
// count. Other errors increment the count and trip failover after lanTripAfter
// consecutive failures when a WiFi v1r fallback is configured.
func (c *Client) recordLANResult(ctx context.Context, err error) {
	if errors.Is(err, models.ErrRequestFault) {
		return
	}

	c.mu.Lock()
	if err == nil {
		c.lanFailCount = 0
		c.mu.Unlock()

		return
	}
	c.lanFailCount++
	tripped := c.failover && c.wifiV1r != nil && !c.lanFailed && c.lanFailCount >= lanTripAfter
	if tripped {
		c.lanFailed = true
	}
	failCount := c.lanFailCount
	c.mu.Unlock()

	if tripped {
		logger.Load(ctx).WarnContext(
			ctx,
			"v1r: LAN failed repeatedly — failing over to signed WiFi v1r",
			"failures", failCount,
		)
	}
}

// IsLANFailed reports whether the wired LAN v1r transport is currently marked failed.
func (c *Client) IsLANFailed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lanFailed
}

func (c *Client) wifiV1rRequestedLocked() bool {
	return c.v1r != nil && c.failover && c.lanFailed && c.wifiV1rFallback
}

func (c *Client) v1rReadTransport() *TEDAPIv1r {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.lanFailed {
		return c.v1r
	}
	if !c.wifiV1rRequestedLocked() {
		return nil
	}

	return c.wifiV1r
}

func (c *Client) v1rWriteTransport(ctx context.Context) *TEDAPIv1r {
	c.mu.Lock()
	if !c.lanFailed {
		v1r := c.v1r
		c.mu.Unlock()

		return v1r
	}
	if !c.wifiV1rRequestedLocked() {
		c.mu.Unlock()

		return nil
	}
	wifiV1r := c.wifiV1r
	readyUntil := c.wifiV1rReadyUntil
	c.mu.Unlock()

	if wifiV1r == nil {
		return nil
	}
	if !time.Now().Before(readyUntil) {
		if !c.WiFiV1rReady(ctx) {
			return nil
		}
	}

	return wifiV1r
}

func signedDin(ctx context.Context, transport *TEDAPIv1r) string {
	if transport == nil {
		return ""
	}
	var din string
	if transport.HasToken() {
		din, _ = transport.GetDin(ctx)
	}
	if din == "" {
		if err := transport.Login(ctx); err == nil {
			din, _ = transport.GetDin(ctx)
		}
	}

	return din
}

// WiFiV1rReady performs a read-only signed config probe over the opt-in WiFi-v1r
// fallback transport and caches a successful probe for 60 seconds to gate writes.
func (c *Client) WiFiV1rReady(ctx context.Context) bool {
	c.mu.Lock()
	c.wifiV1rReadyUntil = time.Time{}
	requested := c.wifiV1rRequestedLocked()
	wifiV1r := c.wifiV1r
	din := c.din
	host := c.host
	c.mu.Unlock()

	if !requested || wifiV1r == nil || wifiV1r.host == "" || wifiV1r.host == host || din == "" {
		return false
	}

	cfg := c.readV1rConfigFrom(ctx, wifiV1r, din)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg == nil {
		c.wifiV1rReadyUntil = time.Time{}

		return false
	}
	c.wifiV1rReadyUntil = time.Now().Add(wifiV1rReadyTTL)

	return true
}

func (c *Client) connectV1r(
	ctx context.Context,
	v1r, wifiV1r *TEDAPIv1r,
	failover, wifiV1rFallback bool,
) bool {
	if err := v1r.Login(ctx); err == nil {
		if din, dinErr := v1r.GetDin(ctx); dinErr == nil && din != "" {
			c.mu.Lock()
			c.din = din
			c.lanFailed = false
			c.lanFailCount = 0
			c.wifiV1rReadyUntil = time.Time{}
			c.mu.Unlock()

			return true
		}
	} else {
		logger.Load(ctx).DebugContext(ctx, "TEDAPI v1r login failed", "error", err)
	}

	if !failover || !wifiV1rFallback {
		return false
	}
	if wifiV1r == nil {
		logger.Load(ctx).ErrorContext(ctx, "v1r: signed WiFi v1r transport is not configured for cold failover")

		return false
	}
	din := signedDin(ctx, wifiV1r)
	if din == "" {
		return false
	}
	c.mu.Lock()
	c.din = din
	c.lanFailed = true
	c.mu.Unlock()
	logger.Load(ctx).WarnContext(
		ctx,
		"v1r: LAN unreachable — using signed WiFi v1r fallback",
		"wifi_host", wifiV1r.host,
	)

	return true
}

// Connect checks connectivity to TEDAPI and initializes session.
func (c *Client) Connect(ctx context.Context) bool {
	c.mu.Lock()
	v1r := c.v1r
	failover := c.failover
	wifiV1rFallback := c.wifiV1rFallback
	wifiV1r := c.wifiV1r
	c.mu.Unlock()

	if v1r != nil {
		return c.connectV1r(ctx, v1r, wifiV1r, failover, wifiV1rFallback)
	}

	// Direct TEDAPI HTTP check
	cfg := c.GetConfig(ctx, false)

	return cfg != nil
}

// PostTEDAPI sends a protobuf message to /tedapi/v1.
func (c *Client) PostTEDAPI(ctx context.Context, pbBytes []byte) ([]byte, error) {
	url := fmt.Sprintf("https://%s/tedapi/v1", c.host)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(pbBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.SetBasicAuth("teg", c.gwPwd)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: TEDAPI HTTP %d", models.ErrUnexpectedStatus, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return decompressResponse(body), nil
}

func decompressResponse(body []byte) []byte {
	if len(body) >= minGzipHeaderLen && body[0] == gzipMagicByte0 && body[1] == gzipMagicByte1 {
		zr, gzipErr := gzip.NewReader(bytes.NewReader(body))
		if gzipErr == nil {
			defer func() { _ = zr.Close() }()
			uncompressed, readErr := io.ReadAll(zr)
			if readErr == nil {
				return uncompressed
			}
		}
	}

	return body
}

func (c *Client) readV1rConfigFrom(ctx context.Context, transport *TEDAPIv1r, din string) map[string]any {
	if transport == nil {
		return nil
	}
	msg := &combined.Message{
		Message: &combined.MessageEnvelope{
			DeliveryChannel: combined.DeliveryChannel_DELIVERY_CHANNEL_HERMES_COMMAND,
			Sender: &combined.Participant{
				Id: &combined.Participant_AuthorizedClient{
					AuthorizedClient: 1,
				},
			},
			Recipient: &combined.Participant{
				Id: &combined.Participant_Din{
					Din: din,
				},
			},
			Payload: &combined.MessageEnvelope_Filestore{
				Filestore: &combined.FileStoreMessages{
					Message: &combined.FileStoreMessages_ReadFileRequest{
						ReadFileRequest: &combined.FileStoreAPIReadFileRequest{
							Domain: combined.FileStoreAPIDomain_FILE_STORE_API_DOMAIN_CONFIG_JSON,
							Name:   "config.json",
						},
					},
				},
			},
		},
	}
	wireBytes, _ := proto.Marshal(msg.GetMessage())
	respBytes, err := transport.PostV1r(ctx, wireBytes, din)
	if c.isPrimaryLANTransport(transport) {
		c.recordLANResult(ctx, err)
	}
	if err != nil || len(respBytes) == 0 {
		return nil
	}

	var env combined.MessageEnvelope
	if unmarshalErr := proto.Unmarshal(respBytes, &env); unmarshalErr != nil || env.GetFilestore() == nil {
		return nil
	}
	readResp := env.GetFilestore().GetReadFileResponse()
	if readResp == nil || readResp.GetFile() == nil {
		return nil
	}

	var parsed map[string]any
	if jsonErr := json.Unmarshal(readResp.GetFile().GetBlob(), &parsed); jsonErr == nil {
		c.mu.Lock()
		c.configCache = parsed
		c.configHash = readResp.GetHash()
		c.configTime = time.Now()
		c.mu.Unlock()

		return parsed
	}

	return nil
}

func (c *Client) readLegacyWiFiConfig(ctx context.Context) map[string]any {
	readReq := &tedapi.Message{
		Message: &tedapi.MessageEnvelope{
			DeliveryChannel: 1, // LOCAL_HTTPS
			Sender: &tedapi.Participant{
				Id: &tedapi.Participant_Local{
					Local: customerParticipantLocal, // Customer
				},
			},
			Recipient: &tedapi.Participant{
				Id: &tedapi.Participant_TeslaService{
					TeslaService: 1,
				},
			},
			Config: &tedapi.ConfigType{
				Config: &tedapi.ConfigType_Send{
					Send: &tedapi.PayloadConfigSend{
						File: "config.json",
					},
				},
			},
		},
		Tail: &tedapi.Tail{Value: 0},
	}

	wireBytes, err := proto.Marshal(readReq)
	if err != nil {
		return nil
	}

	respBytes, err := c.PostTEDAPI(ctx, wireBytes)
	if err != nil {
		return nil
	}

	var resp tedapi.Message
	if unmarshalErr := proto.Unmarshal(respBytes, &resp); unmarshalErr != nil {
		return nil
	}

	if resp.GetMessage() != nil && resp.GetMessage().GetConfig() != nil {
		if recv := resp.GetMessage().GetConfig().GetRecv(); recv != nil && recv.GetFile() != nil {
			var parsed map[string]any
			if jsonErr := json.Unmarshal([]byte(recv.GetFile().GetText()), &parsed); jsonErr == nil {
				c.mu.Lock()
				c.configCache = parsed
				c.configTime = time.Now()
				c.mu.Unlock()

				return parsed
			}
		}
	}

	return nil
}

func (c *Client) getConfigViaV1r(ctx context.Context, din string, wifiV1rFallback bool) (map[string]any, bool) {
	transport := c.v1rReadTransport()
	if wifiV1rFallback {
		if transport == nil {
			return nil, true
		}
		if din == "" {
			din = signedDin(ctx, transport)
		}
		if din == "" {
			return nil, true
		}

		return c.readV1rConfigFrom(ctx, transport, din), true
	}

	if transport == nil {
		return nil, false
	}
	if din == "" {
		din, _ = transport.GetDin(ctx)
	}
	if din == "" {
		return nil, false
	}
	if cfg := c.readV1rConfigFrom(ctx, transport, din); cfg != nil {
		return cfg, true
	}

	return nil, false
}

// GetConfig reads config.json via TEDAPI FileStore messages.
func (c *Client) GetConfig(ctx context.Context, force bool) map[string]any {
	c.mu.Lock()
	if !force && c.configCache != nil && time.Since(c.configTime) < c.configTTL {
		cfg := c.configCache
		c.mu.Unlock()

		return cfg
	}
	v1r := c.v1r
	wifiV1rFallback := c.wifiV1rFallback
	din := c.din
	c.mu.Unlock()

	if v1r != nil {
		if cfg, handled := c.getConfigViaV1r(ctx, din, wifiV1rFallback); handled {
			return cfg
		}
	}

	return c.readLegacyWiFiConfig(ctx)
}

// GetStatus executes the GraphQL status query.
func (c *Client) GetStatus(ctx context.Context, force bool) map[string]any {
	if !force {
		if val, found, _ := c.cache.Get("status"); found {
			if m, ok := val.(map[string]any); ok {
				return m
			}
		}
	}

	query := GetQuery(QueryRoleDeviceControllerBasic, c.apiVersion)
	if query == nil {
		return nil
	}

	res := c.execGraphQL(ctx, query)
	if res != nil {
		c.cache.Set("status", res)
	}

	return res
}

// GetComponents executes the PW3 components GraphQL query (ComponentsQuery /
// PW3Query) whose response carries the raw PCH_Pv* per-string signals used
// to synthesize solar-string vitals - see [synthesizeStringVitals].
func (c *Client) GetComponents(ctx context.Context, force bool) map[string]any {
	if !force {
		if val, found, _ := c.cache.Get("components"); found {
			if m, ok := val.(map[string]any); ok {
				return m
			}
		}
	}

	query := GetQuery(QueryRoleComponents, c.apiVersion)
	if query == nil {
		return nil
	}

	res := c.execGraphQL(ctx, query)
	if res != nil {
		c.cache.Set("components", res)
	}

	return res
}

// GetDeviceController executes the DEVICE_CONTROLLER_FULL GraphQL query,
// mirroring pypowerwall's own get_device_controller
// (pypowerwall/tedapi/__init__.py:738-755, cached under the same
// "controller" name there). Its response is a superset of [Client.GetStatus]
// carrying an additional "components" section - see [ExtractFanSpeeds],
// the only current caller, for what that section is used for.
func (c *Client) GetDeviceController(ctx context.Context, force bool) map[string]any {
	if !force {
		if val, found, _ := c.cache.Get("controller"); found {
			if m, ok := val.(map[string]any); ok {
				return m
			}
		}
	}

	query := GetQuery(QueryRoleDeviceControllerFull, c.apiVersion)
	if query == nil {
		return nil
	}

	res := c.execGraphQL(ctx, query)
	if res != nil {
		c.cache.Set("controller", res)
	}

	return res
}

// APIGet executes a native local API GET through whichever signed v1r transport is active.
func (c *Client) APIGet(ctx context.Context, path string) (any, error) {
	c.mu.Lock()
	requested := c.wifiV1rRequestedLocked()
	c.mu.Unlock()

	transport := c.v1rReadTransport()
	if transport == nil {
		return nil, models.ErrUnsupported
	}
	if requested && !transport.HasToken() {
		if err := transport.Login(ctx); err != nil {
			return nil, err
		}
	}

	return transport.APIGet(ctx, path)
}

func (c *Client) tryV1rSystemStatus(ctx context.Context) (map[string]any, bool) {
	c.mu.Lock()
	v1r := c.v1r
	wifiV1rFallback := c.wifiV1rFallback
	lanFailed := c.lanFailed
	din := c.din
	c.mu.Unlock()

	if v1r == nil {
		return nil, false
	}
	if lanFailed && wifiV1rFallback {
		res, err := c.APIGet(ctx, "/api/system_status")
		if err != nil {
			return nil, true
		}
		if m, ok := res.(map[string]any); ok {
			return m, true
		}

		return nil, true
	}
	if din != "" {
		res, err := c.APIGet(ctx, "/api/system_status")
		if err == nil {
			if m, ok := res.(map[string]any); ok {
				return m, true
			}
		}
	}

	return nil, false
}

func (c *Client) execGraphQL(ctx context.Context, query *Query) map[string]any {
	if status, handled := c.tryV1rSystemStatus(ctx); handled {
		return status
	}

	// Legacy WiFi protobuf query
	numVal := int32(1)
	req := &tedapi.Message{
		Message: &tedapi.MessageEnvelope{
			DeliveryChannel: 1,
			Sender: &tedapi.Participant{
				Id: &tedapi.Participant_Local{Local: customerParticipantLocal},
			},
			Recipient: &tedapi.Participant{
				Id: &tedapi.Participant_TeslaService{TeslaService: 1},
			},
			Payload: &tedapi.QueryType{
				Send: &tedapi.PayloadQuerySend{
					Num: &numVal,
					Payload: &tedapi.PayloadString{
						Text: query.Text,
					},
					Code: query.Code,
					B: &tedapi.StringValue{
						Value: query.BValue,
					},
				},
			},
		},
		Tail: &tedapi.Tail{Value: 0},
	}

	wireBytes, err := proto.Marshal(req)
	if err != nil {
		return nil
	}

	respBytes, err := c.PostTEDAPI(ctx, wireBytes)
	if err != nil {
		return nil
	}

	var resp tedapi.Message
	if unmarshalErr := proto.Unmarshal(respBytes, &resp); unmarshalErr != nil {
		return nil
	}

	if resp.GetMessage() != nil && resp.GetMessage().GetPayload() != nil {
		if recv := resp.GetMessage().GetPayload().GetRecv(); recv != nil {
			var parsed map[string]any
			if jsonErr := json.Unmarshal([]byte(recv.GetText()), &parsed); jsonErr == nil {
				return parsed
			}
		}
	}

	return nil
}

// GetFirmwareVersion returns firmware version string or detailed map.
func (c *Client) GetFirmwareVersion(ctx context.Context, force bool) string {
	cfg := c.GetConfig(ctx, force)
	if cfg != nil {
		if v, ok := cfg["version"].(string); ok && v != "" {
			return v
		}
	}

	return unknownStr
}

func isValidNativeStatus(d map[string]any) bool {
	for _, k := range []string{"start_time", "up_time_seconds"} {
		s, ok := d[k].(string)
		if !ok || s == "" {
			return false
		}
	}

	return true
}

func isValidNativeAggregates(d map[string]any) bool {
	for _, s := range []string{meterSite, meterBattery, meterLoad, meterSolar} {
		if _, ok := d[s].(map[string]any); !ok {
			return false
		}
	}

	return true
}

func (c *Client) checkNativeCache(
	key string,
	failUntil *time.Time,
	lastGood *map[string]any,
	force bool,
) (map[string]any, bool) {
	if !force {
		if val, found, _ := c.cache.Get(key); found {
			if m, ok := val.(map[string]any); ok {
				return m, true
			}
		}
		c.mu.Lock()
		backedOff := time.Now().Before(*failUntil)
		cached := *lastGood
		c.mu.Unlock()
		if backedOff {
			return cached, true
		}
	}

	return nil, false
}

func (c *Client) recordNativeSuccess(
	key string,
	data map[string]any,
	failUntil *time.Time,
	lastGood *map[string]any,
) {
	c.cache.Set(key, data)
	c.mu.Lock()
	*lastGood = data
	*failUntil = time.Time{}
	c.mu.Unlock()
}

func (c *Client) recordNativeFailure(failUntil *time.Time, lastGood *map[string]any) map[string]any {
	c.mu.Lock()
	*failUntil = time.Now().Add(nativeFailRetry)
	cached := *lastGood
	c.mu.Unlock()

	return cached
}

func (c *Client) getNativeCached(
	ctx context.Context,
	key, path string,
	isValid func(map[string]any) bool,
	failUntil *time.Time,
	lastGood *map[string]any,
	force bool,
) map[string]any {
	if cached, ok := c.checkNativeCache(key, failUntil, lastGood, force); ok {
		return cached
	}

	res, err := c.APIGet(ctx, path)
	if err == nil {
		if m, ok := res.(map[string]any); ok && isValid(m) {
			c.recordNativeSuccess(key, m, failUntil, lastGood)

			return m
		}
	}

	return c.recordNativeFailure(failUntil, lastGood)
}

// GetNativeStatus fetches the gateway's native /api/status payload via the
// active signed transport, caching valid responses, backing off for 300s on
// unavailable/invalid payloads, and retaining the last good payload on failure.
func (c *Client) GetNativeStatus(ctx context.Context, force bool) map[string]any {
	return c.getNativeCached(
		ctx,
		"native_status",
		"/api/status",
		isValidNativeStatus,
		&c.nativeStatusFailUntil,
		&c.lastNativeStatus,
		force,
	)
}

// GetNativeMetersAggregates fetches the gateway's native /api/meters/aggregates
// payload via the active signed transport, caching valid responses, backing off
// for 300s on unavailable/invalid payloads, and serving the last good payload on
// failure so lifetime energy counters never drop to zero for a poll.
func (c *Client) GetNativeMetersAggregates(ctx context.Context, force bool) map[string]any {
	return c.getNativeCached(
		ctx,
		"native_meters_aggregates",
		"/api/meters/aggregates",
		isValidNativeAggregates,
		&c.nativeFailUntil,
		&c.lastNativeAggregates,
		force,
	)
}

// ── PyPowerwallTEDAPI Facade Backend ───────────────────────────────────────

type gatewayUptimeInfo struct {
	gatewayTime time.Time
	startTime   time.Time
	uptimeMs    float64
}

// PyPowerwallTEDAPI provides the Backend interface over TEDAPI / v1r.
type PyPowerwallTEDAPI struct {
	client            *Client
	v1r               *TEDAPIv1r
	pollAPIMap        map[string]func(ctx context.Context, force, recursive, raw bool) (any, error)
	postAPIMap        map[string]func(ctx context.Context, payload any, din string, recursive, raw bool) (any, error)
	lastGatewayUptime *gatewayUptimeInfo
	cachedGitHash     string
	uptimeMu          sync.Mutex
}

// Driver is an idiomatic alias for PyPowerwallTEDAPI.
type Driver = PyPowerwallTEDAPI

// NewBackend creates a new PyPowerwallTEDAPI models.
func NewBackend(client *Client, v1r *TEDAPIv1r) *PyPowerwallTEDAPI {
	p := &PyPowerwallTEDAPI{
		client: client,
		v1r:    v1r,
	}
	p.initAPIMaps()

	return p
}

// GetConfig returns config.json via FileStore.
func (p *PyPowerwallTEDAPI) GetConfig(ctx context.Context, force ...bool) map[string]any {
	f := false
	if len(force) > 0 {
		f = force[0]
	}

	return p.client.GetConfig(ctx, f)
}

// GetStatus returns the basic device controller status map.
func (p *PyPowerwallTEDAPI) GetStatus(ctx context.Context, force ...bool) map[string]any {
	f := false
	if len(force) > 0 {
		f = force[0]
	}

	return p.client.GetStatus(ctx, f)
}

// GetComponents returns the raw component signals query response.
func (p *PyPowerwallTEDAPI) GetComponents(ctx context.Context, force ...bool) map[string]any {
	f := false
	if len(force) > 0 {
		f = force[0]
	}

	return p.client.GetComponents(ctx, f)
}

// GetBatteryBlocks returns battery blocks extracted from configuration.
func (p *PyPowerwallTEDAPI) GetBatteryBlocks(ctx context.Context, force ...bool) []any {
	cfg := p.GetConfig(ctx, force...)
	if cfg == nil {
		return []any{}
	}
	blocks, ok := cfg["battery_blocks"].([]any)
	if !ok || blocks == nil {
		return []any{}
	}

	return blocks
}

// GetDeviceController returns the full device controller query response.
func (p *PyPowerwallTEDAPI) GetDeviceController(ctx context.Context, force ...bool) map[string]any {
	f := false
	if len(force) > 0 {
		f = force[0]
	}

	return p.client.GetDeviceController(ctx, f)
}

// GetNetworkStatus fetches and returns the gateway's networking status.
func (p *PyPowerwallTEDAPI) GetNetworkStatus(
	ctx context.Context,
	force, details bool,
) (*models.NetworkStatus, error) {
	if p.client == nil {
		return nil, models.ErrNoClient
	}

	return p.client.GetNetworkStatus(ctx, force, details)
}

func (p *PyPowerwallTEDAPI) initAPIMaps() {
	p.pollAPIMap = map[string]func(ctx context.Context, force, recursive, raw bool) (any, error){
		"/api/devices/vitals": func(ctx context.Context, _, _, _ bool) (any, error) {
			return p.Vitals(ctx)
		},
		"/vitals": func(ctx context.Context, _, _, _ bool) (any, error) {
			return p.Vitals(ctx)
		},
		"/api/meters/aggregates": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPIMetersAggregates(ctx, force)
		},
		"/api/operation": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPIOperation(ctx, force)
		},
		"/api/site_info": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPISiteInfo(ctx, force)
		},
		"/api/site_info/site_name": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPISiteInfoSiteName(ctx, force)
		},
		"/api/status": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPIStatus(ctx, force)
		},
		"/api/system_status": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPISystemStatus(ctx, force)
		},
		"/api/system_status/grid_status": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPIGridStatus(ctx, force)
		},
		"/api/system_status/soe": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPISystemStatusSOE(ctx, force)
		},
		"/api/login/Basic": func(_ context.Context, _, _, _ bool) (any, error) {
			return map[string]any{"token": "tedapi_bearer"}, nil
		},
		"/api/logout": func(_ context.Context, _, _, _ bool) (any, error) {
			return map[string]any{"message": "logged out"}, nil
		},
		"/api/powerwalls": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockPowerwalls), nil
		},
		"/api/meters/site": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockMetersSite), nil
		},
		"/api/meters": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockMeters), nil
		},
		"/api/sitemaster": func(ctx context.Context, force, _, _ bool) (any, error) {
			return p.getAPISiteMaster(ctx, force)
		},
		"/api/customer": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockCustomer), nil
		},
		"/api/installer": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockInstaller), nil
		},
		"/api/networks": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockNetworks), nil
		},
		"/api/auth/toggle/supported": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockAuthToggle), nil
		},
		"/api/system/update/status": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockUpdate), nil
		},
		"/api/solars": func(_ context.Context, _, _, _ bool) (any, error) {
			return stubs.ParseJSON(stubs.MockSolars), nil
		},
		"/api/tesla/tariff_rate": func(_ context.Context, _, _, _ bool) (any, error) {
			return map[string]any{}, nil
		},
	}

	p.postAPIMap = map[string]func(ctx context.Context, payload any, din string, recursive, raw bool) (any, error){
		"/api/operation": p.postAPIOperation,
		"/api/tesla/time_of_use_settings": func(
			_ context.Context, _ any, _ string, _, _ bool,
		) (any, error) {
			return map[string]any{statusKey: statusSuccess}, nil
		},
	}
}

// Authenticate connects to the TEDAPI models.
func (p *PyPowerwallTEDAPI) Authenticate(ctx context.Context) error {
	if !p.client.Connect(ctx) {
		return fmt.Errorf("%w: unable to connect to TEDAPI", models.ErrLogin)
	}

	return nil
}

// Close releases Client resources.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.v1r != nil {
		c.v1r.Close()
	}
	if c.wifiV1r != nil {
		c.wifiV1r.Close()
	}
	if c.cache != nil {
		c.cache.Close()
	}
	if c.client != nil {
		c.client.CloseIdleConnections()
	}
}

// Close closes connections.
func (p *PyPowerwallTEDAPI) Close(_ context.Context) error {
	if p.client != nil {
		p.client.Close()
	}

	return nil
}

// Poll fetches an endpoint through dispatch or returns an unknown API error.
func (p *PyPowerwallTEDAPI) Poll(ctx context.Context, api string, force, recursive, raw bool) (any, error) {
	handler, ok := p.pollAPIMap[api]
	if !ok {
		logger.Load(ctx).ErrorContext(ctx, "unknown TEDAPI poll endpoint", "api", api)

		return map[string]string{"ERROR": "Unknown API: " + api}, nil
	}

	return handler(ctx, force, recursive, raw)
}

// Post sends a command to TEDAPI.
func (p *PyPowerwallTEDAPI) Post(ctx context.Context, api string, payload any, _ string, _, _ bool) (any, error) {
	handler, ok := p.postAPIMap[api]
	if !ok {
		logger.Load(ctx).ErrorContext(ctx, "unknown TEDAPI post endpoint", "api", api)

		return map[string]string{"ERROR": "Unknown API: " + api}, nil
	}

	return handler(ctx, payload, "", false, false)
}

func setInstantPower(stub map[string]any, key string, power any) {
	if power == nil {
		return
	}
	if m, ok := stub[key].(map[string]any); ok {
		m["instant_power"] = power
	}
}

func hasGeneratorMeter(cfg map[string]any) bool {
	meters, ok := cfg["meters"].([]any)
	if !ok {
		return false
	}
	for _, entry := range meters {
		m, okMap := entry.(map[string]any)
		if !okMap {
			continue
		}
		if loc, okLoc := m["location"].(string); okLoc && strings.EqualFold(loc, meterGenerator) {
			return true
		}
	}

	return false
}

func extractStatusPower(status map[string]any, location string) any {
	if status == nil {
		return nil
	}
	if pwr := lookup.Lookup(status, "meters", strings.ToLower(location), "instant_power"); pwr != nil {
		return pwr
	}
	aggList, ok := lookup.Lookup(status, "control", "meterAggregates").([]any)
	if !ok {
		return nil
	}
	for _, item := range aggList {
		m, okMap := item.(map[string]any)
		if !okMap {
			continue
		}
		if loc, okLoc := m["location"].(string); okLoc && strings.EqualFold(loc, location) {
			return m["realPowerW"]
		}
	}

	return nil
}

func toNumericFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func mergeSectionEnergy(stubSec, nativeSec map[string]any) {
	merged := false
	for _, field := range []string{"energy_exported", "energy_imported"} {
		if val, ok := toNumericFloat(nativeSec[field]); ok {
			stubSec[field] = val
			merged = true
		}
	}
	if !merged {
		return
	}
	note := "energy from gateway local API"
	disclaimer := note
	if existing, okE := stubSec["disclaimer"].(string); okE && existing != "" {
		disclaimer = existing + "; " + note
	}
	stubSec["disclaimer"] = disclaimer
}

func mergeNativeAggregatesEnergy(stub, native map[string]any) {
	if native == nil {
		return
	}
	for _, section := range []string{meterSite, meterBattery, meterLoad, meterSolar, meterGenerator} {
		stubSec, okStub := stub[section].(map[string]any)
		nativeSec, okNat := native[section].(map[string]any)
		if !okStub || !okNat {
			continue
		}
		mergeSectionEnergy(stubSec, nativeSec)
	}
}

func (p *PyPowerwallTEDAPI) getAPIMetersAggregates(ctx context.Context, force bool) (any, error) {
	// If v1r is active, attempt native call through the selected v1r read transport
	if p.v1r != nil {
		res, err := p.client.APIGet(ctx, "/api/meters/aggregates")
		if err == nil && res != nil {
			if m, ok := res.(map[string]any); ok && isValidNativeAggregates(m) {
				p.client.recordNativeSuccess(
					"native_meters_aggregates", m,
					&p.client.nativeFailUntil, &p.client.lastNativeAggregates,
				)
			}

			return res, nil
		}
		p.client.recordNativeFailure(&p.client.nativeFailUntil, &p.client.lastNativeAggregates)
	}

	stub := stubs.MetersAggregatesStub()

	// Calculate from status
	status := p.client.GetStatus(ctx, force)
	if status != nil {
		setInstantPower(stub, meterSite, extractStatusPower(status, meterSite))
		setInstantPower(stub, meterSolar, extractStatusPower(status, meterSolar))
		setInstantPower(stub, meterBattery, extractStatusPower(status, meterBattery))
		setInstantPower(stub, meterLoad, extractStatusPower(status, meterLoad))
	}

	cfg := p.client.GetConfig(ctx, force)
	if hasGeneratorMeter(cfg) {
		genStub := stubs.MetersAggregatesGeneratorStub()
		genStub["instant_power"] = extractStatusPower(status, meterGenerator)
		genStub["disclaimer"] = "generator: power from meterAggregates, no voltage/current"
		stub[meterGenerator] = genStub
	}

	if ts, ok := lookup.Lookup(status, "system", "time").(string); ok && ts != "" {
		for _, sec := range stub {
			if secMap, okSec := sec.(map[string]any); okSec {
				secMap["last_communication_time"] = ts
			}
		}
	}

	mergeNativeAggregatesEnergy(stub, p.client.GetNativeMetersAggregates(ctx, false))

	return stub, nil
}

func parseBackupReserve(cfg map[string]any) float64 {
	if r := lookup.Lookup(cfg, "site_info", "backup_reserve_percent"); r != nil {
		if rf, ok := r.(float64); ok {
			return rf
		}
	}

	return defaultReserve
}

func parseRealMode(cfg map[string]any) string {
	if m := lookup.Lookup(cfg, "site_info", "real_mode"); m != nil {
		if ms, ok := m.(string); ok {
			return ms
		}
	}

	return "self_consumption"
}

func (p *PyPowerwallTEDAPI) getAPIOperation(ctx context.Context, force bool) (any, error) {
	cfg := p.client.GetConfig(ctx, force)
	reserve := defaultReserve
	mode := "self_consumption"
	if cfg != nil {
		reserve = parseBackupReserve(cfg)
		mode = parseRealMode(cfg)
	}

	return map[string]any{
		"real_mode":              mode,
		"backup_reserve_percent": reserve,
	}, nil
}

func (p *PyPowerwallTEDAPI) postAPIOperation(ctx context.Context, payload any, _ string, _, _ bool) (any, error) {
	logger.Load(ctx).DebugContext(ctx, "TEDAPI post operation", "payload", payload)
	p.client.cache.Invalidate("/api/operation")

	return map[string]any{statusKey: statusSuccess}, nil
}

const (
	gatewayUptimeResetMs      = 10_000.0
	gatewayStartTimeTolerance = 600 * time.Second
	gatewayStartTimeFormat    = "2006-01-02 15:04:05 -0700"
	wattsPerKilowatt          = 1000.0
)

func findSyncUptimeSignal(msa models.ComponentList, serial string) float64 {
	comp, ok := msa.FindBySerialNumber(serial)
	if !ok {
		return -1
	}
	v, okVal := comp.SignalFloat("SYNC_Uptime")
	if !okVal || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return -1
	}

	return v
}

func parseGatewaySystemTime(timeStr string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, timeStr); err == nil {
		return t, nil
	}

	return time.Parse("2006-01-02T15:04:05-07:00", timeStr)
}

func stabilizeStartTime(last *gatewayUptimeInfo, start time.Time, uptimeMs float64) time.Time {
	if last == nil {
		return start
	}
	if uptimeMs > last.uptimeMs-gatewayUptimeResetMs {
		diff := start.Sub(last.startTime)
		if diff < 0 {
			diff = -diff
		}
		if diff <= gatewayStartTimeTolerance {
			return last.startTime
		}
	}

	return start
}

func (p *PyPowerwallTEDAPI) getGatewayUptime(ctx context.Context, force bool) *gatewayUptimeInfo {
	controller := p.client.GetDeviceController(ctx, force)
	if controller == nil {
		return nil
	}
	serial, _ := lookup.Lookup(controller, "esCan", "bus", "SYNC", "packageSerialNumber").(string)
	if serial == "" {
		return nil
	}
	components := models.ParseComponents(controller)
	uptimeMs := findSyncUptimeSignal(components.MSA, serial)
	if uptimeMs < 0 {
		return nil
	}

	timeStr, _ := lookup.Lookup(controller, "system", "time").(string)
	if timeStr == "" {
		return nil
	}
	now, err := parseGatewaySystemTime(timeStr)
	if err != nil {
		return nil
	}

	start := now.Add(-time.Duration(uptimeMs * float64(time.Millisecond)))

	p.uptimeMu.Lock()
	defer p.uptimeMu.Unlock()

	last := p.lastGatewayUptime
	if last != nil && now.Before(last.gatewayTime) {
		return last
	}
	start = stabilizeStartTime(last, start, uptimeMs)

	p.lastGatewayUptime = &gatewayUptimeInfo{
		uptimeMs:    uptimeMs,
		gatewayTime: now,
		startTime:   start,
	}

	return p.lastGatewayUptime
}

func (p *PyPowerwallTEDAPI) getAPISiteInfo(ctx context.Context, force bool) (any, error) {
	cfg := p.client.GetConfig(ctx, force)
	if cfg == nil {
		return map[string]any{
			siteNameKey: defaultSiteName,
			"timezone":  defaultTimezone,
		}, nil
	}
	siteInfo, _ := lookup.Lookup(cfg, "site_info").(map[string]any)
	if siteInfo == nil {
		siteInfo = map[string]any{}
	}
	siteName := siteInfo["site_name"]
	if siteName == nil || siteName == "" {
		if topName, ok := cfg["site_name"].(string); ok && topName != "" {
			siteName = topName
		}
	}

	return map[string]any{
		"max_system_energy_kWh":     siteInfo["nominal_system_energy_ac"],
		"max_system_power_kW":       siteInfo["nominal_system_power_ac"],
		"site_name":                 siteName,
		"timezone":                  siteInfo["timezone"],
		"max_site_meter_power_kW":   siteInfo["max_site_meter_power_ac"],
		"min_site_meter_power_kW":   siteInfo["min_site_meter_power_ac"],
		"nominal_system_energy_kWh": siteInfo["nominal_system_energy_ac"],
		"nominal_system_power_kW":   siteInfo["nominal_system_power_ac"],
		"panel_max_current":         siteInfo["panel_max_current"],
		"grid_code": map[string]any{
			"grid_code":            siteInfo["grid_code"],
			"grid_voltage_setting": nil,
			"grid_freq_setting":    nil,
			"grid_phase_setting":   nil,
			"country":              siteInfo["country"],
			"state":                siteInfo["state"],
			"utility":              siteInfo["utility"],
		},
	}, nil
}

func (p *PyPowerwallTEDAPI) getAPISiteMaster(ctx context.Context, force bool) (any, error) {
	if p.v1r != nil {
		res, err := p.client.APIGet(ctx, "/api/sitemaster")
		if err == nil && res != nil {
			return res, nil
		}
	}

	status := p.client.GetStatus(ctx, force)
	if status != nil {
		if running, ok := status["running"].(bool); ok {
			return map[string]any{
				statusKey:                       statusSuccess,
				"running":                       running,
				"connected_to_tesla":            true,
				"powerwall_onboarding_complete": true,
			}, nil
		}
	}

	return stubs.ParseJSON(stubs.MockSitemaster), nil
}

func (p *PyPowerwallTEDAPI) getAPISiteInfoSiteName(ctx context.Context, force bool) (any, error) {
	cfg := p.client.GetConfig(ctx, force)
	if cfg != nil {
		if name := lookup.Lookup(cfg, "site_info", siteNameKey); name != nil {
			if s, ok := name.(string); ok && s != "" {
				return map[string]any{siteNameKey: s}, nil
			}
		}
		if siteName, ok := cfg[siteNameKey].(string); ok && siteName != "" {
			return map[string]any{siteNameKey: siteName}, nil
		}
	}

	return map[string]any{siteNameKey: defaultSiteName}, nil
}

func (p *PyPowerwallTEDAPI) getAPIStatus(ctx context.Context, force bool) (any, error) {
	cfg := p.client.GetConfig(ctx, force)
	version := p.client.GetFirmwareVersion(ctx, force)
	din := p.client.din
	if din == "" && cfg != nil {
		if v, ok := cfg["vin"].(string); ok {
			din = v
		}
	}

	var startTime any
	var upTimeSeconds any
	if uptime := p.getGatewayUptime(ctx, force); uptime != nil {
		startTime = uptime.startTime.Format(gatewayStartTimeFormat)
		upTimeSeconds = (time.Duration(uptime.uptimeMs) * time.Millisecond).String()
	}
	if startTime == nil {
		if native := p.client.GetNativeStatus(ctx, force); native != nil {
			startTime = native["start_time"]
			upTimeSeconds = native["up_time_seconds"]
		}
	}

	p.uptimeMu.Lock()
	if hash, _ := lookup.Lookup(cfg, "system", "version", "githash").(string); hash != "" {
		p.cachedGitHash = hash
	}
	gitHash := p.cachedGitHash
	p.uptimeMu.Unlock()

	var gitHashVal any
	if gitHash != "" {
		gitHashVal = gitHash
	}

	return map[string]any{
		"din":                     din,
		"start_time":              startTime,
		"up_time_seconds":         upTimeSeconds,
		"is_new":                  false,
		"version":                 version,
		"git_hash":                gitHashVal,
		"commission_count":        0,
		"device_type":             nil,
		"teg_type":                unknownStr,
		"sync_type":               unknownStr,
		"cellular_disabled":       false,
		"can_reboot":              true,
		"battery_commission_date": lookup.Lookup(cfg, "site_info", "battery_commission_date"),
	}, nil
}

func toPositiveFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, n > 0
	case int:
		return float64(n), n > 0
	case int64:
		return float64(n), n > 0
	default:
		return 0, false
	}
}

func calculateInverterUsablePower(status map[string]any) float64 {
	if status == nil {
		return 0
	}
	pinvList, ok := lookup.Lookup(status, "esCan", "bus", "PINV").([]any)
	if !ok {
		return 0
	}
	var total float64
	for _, pinvAny := range pinvList {
		pinv, okP := pinvAny.(map[string]any)
		if !okP {
			continue
		}
		if isMIA, _ := lookup.Lookup(pinv, "PINV_PowerCapability", "isMIA").(bool); isMIA {
			continue
		}
		if val, okVal := toPositiveFloat(lookup.Lookup(pinv, "PINV_PowerCapability", "PINV_Pnom")); okVal {
			total += val
		}
	}

	return total
}

func calculateSystemPowerLimits(cfg, status map[string]any) (float64, *float64) {
	inverterUsable := calculateInverterUsablePower(status)

	var limits []float64
	if cfg != nil {
		if nominalKW, ok := toPositiveFloat(lookup.Lookup(cfg, "site_info", "nominal_system_power_ac")); ok {
			np := math.Round(nominalKW * wattsPerKilowatt)
			if np > 0 {
				limits = append(limits, np)
			}
		}
	}
	if inverterUsable > 0 {
		limits = append(limits, inverterUsable)
	}

	if len(limits) == 0 {
		return inverterUsable, nil
	}

	minP := limits[0]
	for _, l := range limits[1:] {
		if l < minP {
			minP = l
		}
	}

	return inverterUsable, &minP
}

func extractPodPowerSignals(msa models.ComponentList) map[string]map[string]float64 {
	podPower := make(map[string]map[string]float64)
	for _, c := range msa {
		if c.SerialNumber == "" {
			continue
		}
		for _, s := range c.Signals {
			if s.Name != sigPodAvailableChargePower && s.Name != sigPodAvailableDischgPower {
				continue
			}
			if podPower[c.SerialNumber] == nil {
				podPower[c.SerialNumber] = make(map[string]float64)
			}
			if s.Value != nil && !math.IsNaN(*s.Value) && !math.IsInf(*s.Value, 0) && *s.Value >= 0 {
				podPower[c.SerialNumber][s.Name] = *s.Value
			}
		}
	}

	return podPower
}

func sumPodPowerSignals(podPower map[string]map[string]float64) (float64, float64) {
	if len(podPower) == 0 {
		return 0, 0
	}

	chargeAll := true
	dischargeAll := true
	var totalCharge, totalDischarge float64
	for _, signals := range podPower {
		if chg, hasChg := signals[sigPodAvailableChargePower]; hasChg {
			totalCharge += chg
		} else {
			chargeAll = false
		}
		if dis, hasDis := signals[sigPodAvailableDischgPower]; hasDis {
			totalDischarge += dis
		} else {
			dischargeAll = false
		}
	}

	var instCharge, instDischarge float64
	if chargeAll {
		instCharge = totalCharge
	}
	if dischargeAll {
		instDischarge = totalDischarge
	}

	return instCharge, instDischarge
}

func calculateInstantaneousPower(controller map[string]any) (float64, float64) {
	if controller == nil {
		return 0, 0
	}
	components := models.ParseComponents(controller)

	return sumPodPowerSignals(extractPodPowerSignals(components.MSA))
}

func (p *PyPowerwallTEDAPI) getAPISystemStatus(ctx context.Context, force bool) (any, error) {
	if p.v1r != nil {
		res, err := p.client.APIGet(ctx, "/api/system_status")
		if err == nil && res != nil {
			return res, nil
		}
	}
	stub := stubs.SystemStatusStub()
	cfg := p.client.GetConfig(ctx, force)
	status := p.client.GetStatus(ctx, force)
	controller := p.client.GetDeviceController(ctx, force)

	inverterUsable, maxPower := calculateSystemPowerLimits(cfg, status)
	instCharge, instDischarge := calculateInstantaneousPower(controller)

	stub["inverter_nominal_usable_power"] = inverterUsable
	stub["max_charge_power"] = maxPower
	stub["max_discharge_power"] = maxPower
	stub["max_apparent_power"] = maxPower
	stub["instantaneous_max_charge_power"] = instCharge
	stub["instantaneous_max_discharge_power"] = instDischarge

	if cfg != nil {
		if vin, ok := cfg["vin"].(string); ok {
			stub["battery_blocks"] = []any{
				map[string]any{
					"PackagePartNumber":        "2012170-25-E",
					"PackageSerialNumber":      vin,
					"nominal_energy_remaining": nominalPackEnergy,
					"nominal_full_pack_energy": nominalPackEnergy,
				},
			}
		}
	}

	return stub, nil
}

func checkConnectedAlert(alerts []any) bool {
	for _, a := range alerts {
		if s, ok := a.(string); ok {
			if s == "SystemConnectedToGrid" {
				return true
			}

			continue
		}
		if fmt.Sprint(a) == "SystemConnectedToGrid" {
			return true
		}
	}

	return false
}

func (p *PyPowerwallTEDAPI) getAPIGridStatus(ctx context.Context, force bool) (any, error) {
	if p.v1r != nil {
		res, err := p.client.APIGet(ctx, "/api/system_status/grid_status")
		if err == nil && res != nil {
			return res, nil
		}
	}

	status := p.client.GetStatus(ctx, force)
	gridStatus := "SystemGridConnected"
	if status != nil {
		alerts, _ := lookup.Lookup(status, "control", "alerts", "active").([]any)
		if !checkConnectedAlert(alerts) {
			gridState := lookup.Lookup(
				status,
				"esCan",
				"bus",
				"ISLANDER",
				"ISLAND_GridConnection",
				"ISLAND_GridConnected",
			)
			if gridState != nil && fmt.Sprintf("%v", gridState) != "ISLAND_GridConnected_Connected" {
				gridStatus = "SystemIslandedActive"
			}
		}
	}

	return map[string]any{
		"grid_status":          gridStatus,
		"grid_services_active": nil,
	}, nil
}

func (p *PyPowerwallTEDAPI) getAPISystemStatusSOE(ctx context.Context, force bool) (any, error) {
	if p.v1r != nil {
		res, err := p.client.APIGet(ctx, "/api/system_status/soe")
		if err == nil && res != nil {
			return res, nil
		}
	}

	percentage := 100.0
	status := p.client.GetStatus(ctx, force)
	if status != nil {
		if soe := lookup.Lookup(status, "control", "soe"); soe != nil {
			if f, ok := soe.(float64); ok {
				percentage = f
			}
		}
	}

	return map[string]any{
		"percentage": percentage,
	}, nil
}

// pchStringLetters are the PW3 solar string identifiers found in raw
// PCH_Pv* component signals - "PW3 has 6 strings A-F"
// (pypowerwall/tedapi/__init__.py:1030).
//
//nolint:gochecknoglobals // Read-only constant table, not mutated.
var pchStringLetters = []string{"A", "B", "C", "D", "E", "F"}

// scanPCHStringSignals finds string letter n's PCH_PvState_<n>,
// PCH_PvVoltage<n>, and PCH_PvCurrent<n> signals across every "pch"
// component, returning the raw state text (default "Unknown" if never
// found) and clamped voltage/current readings.
func scanPCHStringSignals(pchList models.ComponentList, n string) (string, float64, float64) {
	pvState := "Unknown"

	var pvVoltage, pvCurrent float64

	for _, comp := range pchList {
		if sig, ok := comp.Signal("PCH_PvState_" + n); ok {
			if s, okS := sig.StringValue(); okS {
				pvState = s
			}
		}
		if sig, ok := comp.Signal("PCH_PvVoltage" + n); ok && sig.Value != nil && *sig.Value > 0 {
			pvVoltage = *sig.Value
		}
		if sig, ok := comp.Signal("PCH_PvCurrent" + n); ok && sig.Value != nil && *sig.Value > 0 {
			pvCurrent = *sig.Value
		}
	}

	return pvState, pvVoltage, pvCurrent
}

// synthesizeStringVitals maps the raw PCH_PvState_<n>/PCH_PvVoltage<n>/
// PCH_PvCurrent<n> component signals the PW3 components GraphQL query
// returns into the PVAC_PvState_<n>/PVAC_PVMeasuredVoltage_<n>/
// PVAC_PVCurrent_<n>/PVAC_PVMeasuredPower_<n> vitals field names that
// pypowerwall's facade (and gopowerwall's own Powerwall.Strings) expect,
// plus a sibling PVS_String<n>_Connected flag - mirroring
// pypowerwall/tedapi/__init__.py:1032-1069 exactly, including the letter
// range (A-F, not a numeric index) and the "Pv_Active" substring test for
// Connected. It returns nil, nil if components carries no "pch" signal
// data at all (e.g. non-PW3 hardware, or a query the gateway did not
// answer), so callers can skip adding synthesized devices entirely rather
// than fabricating an all-"Unknown"/all-zero PVAC/PVS pair.
func synthesizeStringVitals(components models.ComponentsMap) (map[string]any, map[string]any) {
	if len(components.PCH) == 0 {
		return nil, nil
	}

	pvac := make(map[string]any, len(pchStringLetters)*4) //nolint:mnd // 4 vitals keys per string letter
	pvs := make(map[string]any, len(pchStringLetters))

	for _, n := range pchStringLetters {
		pvState, pvVoltage, pvCurrent := scanPCHStringSignals(components.PCH, n)

		pvac["PVAC_PvState_"+n] = pvState
		pvac["PVAC_PVMeasuredVoltage_"+n] = pvVoltage
		pvac["PVAC_PVCurrent_"+n] = pvCurrent
		pvac["PVAC_PVMeasuredPower_"+n] = pvVoltage * pvCurrent
		pvs["PVS_String"+n+"_Connected"] = strings.Contains(pvState, "Pv_Active")
	}

	if f, ok := components.PCH.SignalFloat("PCH_AcFrequency"); ok {
		pvac["PVAC_Fout"] = f
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageAN"); ok {
		pvac["PVAC_VL1Ground"] = v
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageBN"); ok {
		pvac["PVAC_VL2Ground"] = v
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageAB"); ok {
		pvac["PVAC_Vout"] = v
	}
	if p, ok := components.PCH.SignalFloat("PCH_BatteryPower"); ok {
		pvac["PVAC_Pout"] = p
	}
	if state := components.PCH.SignalValue("PCH_AcMode"); state != nil {
		pvac["PVAC_State"] = state
	}

	return pvac, pvs
}

func extractPW3FanSpeeds(components models.ComponentsMap, din string) map[string]models.FanSpeedEntry {
	if len(components.PCH) == 0 {
		return nil
	}
	var entry models.FanSpeedEntry
	hasAny := false

	fanSpeedSignal := func(name string) *float64 {
		if val, ok := components.PCH.SignalFloat(name); ok {
			if !math.IsNaN(val) && !math.IsInf(val, 0) {
				hasAny = true

				return &val
			}
		}

		return nil
	}

	entry.FanSpeedA = fanSpeedSignal("PCH_FanSpeed_A")
	entry.FanSpeedB = fanSpeedSignal("PCH_FanSpeed_B")
	entry.FanDutyA = fanSpeedSignal("PCH_FanDuty_A")
	entry.FanDutyB = fanSpeedSignal("PCH_FanDuty_B")

	if !hasAny {
		return nil
	}

	return map[string]models.FanSpeedEntry{
		"TEPINV--" + din: entry,
	}
}

func synthesizePW3Pods(components models.ComponentsMap, din string, out map[string]any) {
	bmsExtraSignals := []string{
		"BMS_LOG_tempOutOfBounds",
		"BMS_LOG_tempOutOfBoundsCharge",
		"BMS_kwhDischargeTotal",
		"BMS_LOG_ahDischargeTotal",
		"BMS_LOG_cacAvg",
		"BMS_LOG_numFullBattCycles",
		"BMS_LOG_overDischargeCounter",
		"BMS_LOG_selfDischargeRate",
	}
	hvpExtraSignals := []string{
		"HVP_PackTempMax",
		"HVP_PackTempMin",
		"HVP_ShuntTemperature",
		"HVP_SafetyBiDisconnectState",
		"HVP_a061_LockoutOnIsoFaultRetry",
	}

	for idx, bmsComp := range components.BMS {
		var hvpComp models.Component
		if idx < len(components.HVP) {
			hvpComp = components.HVP[idx]
		}
		podDIN := din
		if idx > 0 && hvpComp.SerialNumber != "" {
			podDIN = hvpComp.SerialNumber
		}

		fullPack, _ := bmsComp.SignalFloat("BMS_nominalFullPackEnergy")
		remaining, _ := bmsComp.SignalFloat("BMS_nominalEnergyRemaining")

		pod := map[string]any{
			"POD_nom_energy_remaining":     remaining,
			"POD_nom_full_pack_energy":     fullPack,
			"POD_nom_energy_to_be_charged": fullPack - remaining,
		}

		for _, name := range bmsExtraSignals {
			pod[name] = bmsComp.SignalValue(name)
		}

		for _, name := range hvpExtraSignals {
			pod[name] = hvpComp.SignalValue(name)
		}

		out["TEPOD--"+podDIN] = pod
	}
}

func synthesizePW3Inverter(components models.ComponentsMap, din string, out map[string]any) {
	if len(components.PCH) == 0 && len(components.PWS) == 0 && len(components.BAGGR) == 0 {
		return
	}
	pchExtraSignals := []string{
		"PCH_AmbientTemp",
		"PCH_heatsinkTemp",
		"PCH_FanSpeed_A",
		"PCH_FanSpeed_B",
		"PCH_FanDuty_A",
		"PCH_FanDuty_B",
		"PCH_AcRealPowerSum",
		"PCH_AcVoltageCN",
		"PCH_AcVoltageLL",
		"PCH_pcbaId",
		"PCH_usageId",
	}
	pwsExtraSignals := []string{
		"PWS_ExtSwitch_State",
		"PWS_RSDSelfTest_Result",
		"PWS_RSDSelfTest_State",
		"PWS_RSD_State",
		"PWS_assemblyId",
		"PWS_pcbaId",
		"PWS_reversePolarityStrings",
	}
	baggrExtraSignals := []string{
		"BAGGR_ExpectedEnergyRemaining",
		"BAGGR_ExpectedFullPackEnergy",
		"BAGGR_OperationType",
	}

	tepinv := make(map[string]any)
	for _, name := range pchExtraSignals {
		tepinv[name] = components.PCH.SignalValue(name)
	}
	for _, name := range pwsExtraSignals {
		tepinv[name] = components.PWS.SignalValue(name)
	}
	for _, name := range baggrExtraSignals {
		tepinv[name] = components.BAGGR.SignalValue(name)
	}

	if f, ok := components.PCH.SignalFloat("PCH_AcFrequency"); ok {
		tepinv["PINV_Fout"] = f
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageAN"); ok {
		tepinv["PINV_VSplit1"] = v
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageBN"); ok {
		tepinv["PINV_VSplit2"] = v
	}
	if v, ok := components.PCH.SignalFloat("PCH_AcVoltageAB"); ok {
		tepinv["PINV_Vout"] = v
	}
	if p, ok := components.PCH.SignalFloat("PCH_BatteryPower"); ok {
		tepinv["PINV_Pout"] = p / wattsPerKilowatt
	}
	if state := components.PCH.SignalValue("PCH_AcMode"); state != nil {
		tepinv["PINV_State"] = state
	}

	out["TEPINV--"+din] = tepinv
}

func synthesizePW3Vitals(components models.ComponentsMap, din string, out map[string]any) {
	synthesizePW3Pods(components, din, out)
	synthesizePW3Inverter(components, din, out)
}

func extractPVACBusFans(data map[string]any, result map[string]models.FanSpeedEntry) {
	pvacList, _ := lookup.Lookup(data, "esCan", "bus", "PVAC").([]any)
	for _, pvacAny := range pvacList {
		pvac, ok := pvacAny.(map[string]any)
		if !ok {
			continue
		}
		if isMIA, _ := pvac["isMIA"].(bool); isMIA {
			continue
		}
		serial, _ := pvac["packageSerialNumber"].(string)
		if serial == "" {
			continue
		}
		part, _ := pvac["packagePartNumber"].(string)
		logging, _ := pvac["PVAC_Logging"].(map[string]any)
		if logging == nil {
			continue
		}
		var entry models.FanSpeedEntry
		if v, okV := logging["PVAC_Fan_Speed_Actual_RPM"].(float64); okV {
			entry.ActualRPM = &v
		}
		if v, okV := logging["PVAC_Fan_Speed_Target_RPM"].(float64); okV {
			entry.TargetRPM = &v
		}

		if entry.ActualRPM != nil || entry.TargetRPM != nil {
			result["PVAC--"+part+"--"+serial] = entry
		}
	}
}

func extractMSAFans(components models.ComponentsMap, result map[string]models.FanSpeedEntry) {
	for _, comp := range components.MSA {
		key := "PVAC--" + comp.PartNumber + "--" + comp.SerialNumber
		if _, exists := result[key]; exists {
			continue
		}

		var entry models.FanSpeedEntry
		if actual, ok := comp.SignalFloat("PVAC_Fan_Speed_Actual_RPM"); ok {
			entry.ActualRPM = &actual
		}
		if target, ok := comp.SignalFloat("PVAC_Fan_Speed_Target_RPM"); ok {
			entry.TargetRPM = &target
		}

		if entry.ActualRPM != nil || entry.TargetRPM != nil {
			result[key] = entry
		}
	}
}

// ExtractFanSpeeds scans data's "esCan.bus.PVAC" and "components.msa" lists for
// cooling fan signals, returning one [models.FanSpeedEntry] per component that
// reported at least one of them, matching upstream extract_fan_speeds.
func ExtractFanSpeeds(data map[string]any) map[string]models.FanSpeedEntry {
	result := make(map[string]models.FanSpeedEntry)
	extractPVACBusFans(data, result)
	extractMSAFans(models.ParseComponents(data), result)

	return result
}

// GetFanSpeeds returns the raw cooling-fan speed readings reported by the
// gateway's device controller and inverters, mirroring upstream get_fan_speeds.
func (p *PyPowerwallTEDAPI) GetFanSpeeds(ctx context.Context, force bool) map[string]models.FanSpeedEntry {
	controller := p.client.GetDeviceController(ctx, force)
	result := ExtractFanSpeeds(controller)

	componentsData := p.client.GetComponents(ctx, force)
	components := models.ParseComponents(componentsData)
	din := p.client.din
	if din == "" {
		cfg := p.client.GetConfig(ctx, false)
		if v, ok := cfg["vin"].(string); ok {
			din = v
		}
	}
	if pw3Fans := extractPW3FanSpeeds(components, din); len(pw3Fans) > 0 {
		maps.Copy(result, pw3Fans)
	}

	return result
}

func msaFamily(comp models.Component) string {
	families := make(map[string]struct{})
	for _, s := range comp.Signals {
		name := s.Name
		idx := strings.IndexByte(name, '_')
		if idx > 0 {
			families[name[:idx]] = struct{}{}
		} else if name != "" {
			families[name] = struct{}{}
		}
	}
	if len(families) == 1 {
		for f := range families {
			return f
		}
	}

	return ""
}

func msaSignals(comp models.Component, prefix string) map[string]any {
	res := make(map[string]any)
	for _, s := range comp.Signals {
		if strings.HasPrefix(s.Name, prefix) {
			res[s.Name] = s.AnyValue()
		}
	}

	return res
}

func pairNextComponent(
	comp models.Component,
	known, seen map[string]bool,
	pending *string,
	pairs map[string]models.Component,
) (*string, bool) {
	serial := comp.SerialNumber
	if serial == "" {
		return pending, true
	}
	switch msaFamily(comp) {
	case "THC":
		if pending != nil || seen[serial] || !known[serial] {
			return nil, false
		}
		seen[serial] = true
		s := serial

		return &s, true
	case "PINV":
		if pending == nil || seen[serial] {
			return nil, false
		}
		seen[serial] = true
		pairs[*pending] = comp

		return nil, true
	default:
		if pending != nil {
			return nil, false
		}

		return pending, true
	}
}

func pw2MsaModulePairing(msa models.ComponentList, packageSerials []string) map[string]models.Component {
	known := make(map[string]bool, len(packageSerials))
	for _, s := range packageSerials {
		if s != "" {
			known[s] = true
		}
	}
	pairs := make(map[string]models.Component, len(packageSerials))
	seen := make(map[string]bool)
	var pending *string

	for _, comp := range msa {
		nextPending, ok := pairNextComponent(comp, known, seen, pending, pairs)
		if !ok {
			return nil
		}
		pending = nextPending
	}

	if pending != nil || len(pairs) != len(known) {
		return nil
	}

	return pairs
}

func getActiveAlerts(m map[string]any) []any {
	if a, ok := lookup.Lookup(m, "alerts", "active").([]any); ok && a != nil {
		return a
	}

	return []any{}
}

func buildPW2TETHC(
	din, part, serial string,
	tMap, tempSensors map[string]any,
	msaThc map[string]map[string]any,
) map[string]any {
	var thcState any
	if m, okM := msaThc[serial]; okM {
		thcState = m["THC_State"]
	}

	return map[string]any{
		"THC_AmbientTemp":        tempSensors[serial],
		"THC_State":              thcState,
		keyAlerts:                getActiveAlerts(tMap),
		keyComponentParentDin:    "STSTSM--" + din,
		keyFirmwareVersion:       nil,
		keyLastCommunicationTime: nil,
		keyManufacturer:          valTesla,
		keyPartNumber:            part,
		keySerialNumber:          serial,
		keyTeslaEnergyEcu: map[string]any{
			keyEcuType: ecuTypeTHC,
		},
	}
}

func buildPW2TEPOD(parentName, part, serial string, tMap, pod, podMsa map[string]any) map[string]any {
	energyRemaining, hasRem := toPositiveFloat(lookup.Lookup(pod, "POD_EnergyStatus", "POD_nom_energy_remaining"))
	fullPackEnergy, hasFull := toPositiveFloat(lookup.Lookup(pod, "POD_EnergyStatus", "POD_nom_full_pack_energy"))
	var energyToBeCharged any
	if hasRem && hasFull {
		energyToBeCharged = fullPackEnergy - energyRemaining
	}

	return map[string]any{
		"POD_ActiveHeating":            nil,
		"POD_CCVhold":                  nil,
		"POD_ChargeComplete":           nil,
		"POD_ChargeRequest":            nil,
		"POD_DischargeComplete":        nil,
		"POD_PermanentlyFaulted":       nil,
		"POD_PersistentlyFaulted":      nil,
		"POD_available_charge_power":   podMsa[sigPodAvailableChargePower],
		"POD_available_dischg_power":   podMsa[sigPodAvailableDischgPower],
		"POD_enable_line":              nil,
		"POD_nom_energy_remaining":     lookup.Lookup(pod, "POD_EnergyStatus", "POD_nom_energy_remaining"),
		"POD_nom_energy_to_be_charged": energyToBeCharged,
		"POD_nom_full_pack_energy":     lookup.Lookup(pod, "POD_EnergyStatus", "POD_nom_full_pack_energy"),
		"POD_state":                    nil,
		keyAlerts:                      getActiveAlerts(tMap),
		keyComponentParentDin:          parentName,
		keyFirmwareVersion:             nil,
		keyLastCommunicationTime:       nil,
		keyManufacturer:                valTesla,
		keyPartNumber:                  part,
		keySerialNumber:                serial,
		keyTeslaEnergyEcu: map[string]any{
			keyEcuType: ecuTypePOD,
		},
	}
}

func buildPW2TEPINV(parentName, part, serial string, pinv, pinvMsa map[string]any) map[string]any {
	return map[string]any{
		"PINV_EnergyCharged":            pinvMsa["PINV_EnergyCharged"],
		"PINV_EnergyDischarged":         pinvMsa["PINV_EnergyDischarged"],
		"PINV_Fout":                     lookup.Lookup(pinv, "PINV_Status", "PINV_Fout"),
		"PINV_GridState":                lookup.Lookup(pinv, "PINV_Status", "PINV_GridState"),
		"PINV_HardwareEnableLine":       pinvMsa["PINV_HardwareEnableLine"],
		"PINV_HeatsinkTemp":             pinvMsa["PINV_HeatsinkTemp"],
		"PINV_LifetimeEnergyCharged":    pinvMsa["PINV_LifetimeEnergyCharged"],
		"PINV_LifetimeEnergyDischarged": pinvMsa["PINV_LifetimeEnergyDischarged"],
		"PINV_PllFrequency":             pinvMsa["PINV_PllFrequency"],
		"PINV_PllLocked":                pinvMsa["PINV_PllLocked"],
		"PINV_Pnom":                     lookup.Lookup(pinv, "PINV_PowerCapability", "PINV_Pnom"),
		"PINV_Pout":                     lookup.Lookup(pinv, "PINV_Status", "PINV_Pout"),
		"PINV_PowerLimiter":             pinvMsa["PINV_PowerLimiter"],
		"PINV_Qout":                     pinvMsa["PINV_Qout"],
		"PINV_ReadyForGridForming":      pinvMsa["PINV_ReadyForGridForming"],
		"PINV_State":                    lookup.Lookup(pinv, "PINV_Status", "PINV_State"),
		"PINV_VSplit1":                  lookup.Lookup(pinv, "PINV_AcMeasurements", "PINV_VSplit1"),
		"PINV_VSplit2":                  lookup.Lookup(pinv, "PINV_AcMeasurements", "PINV_VSplit2"),
		"PINV_Vout":                     lookup.Lookup(pinv, "PINV_Status", "PINV_Vout"),
		keyAlerts:                       getActiveAlerts(pinv),
		keyComponentParentDin:           parentName,
		keyFirmwareVersion:              nil,
		keyLastCommunicationTime:        nil,
		keyManufacturer:                 valTesla,
		keyPartNumber:                   part,
		keySerialNumber:                 serial,
		keyTeslaEnergyEcu: map[string]any{
			keyEcuType: ecuTypePINV,
		},
	}
}

func extractMsaThcAndTemps(msa models.ComponentList) (map[string]any, map[string]map[string]any) {
	tempSensors := make(map[string]any)
	msaThc := make(map[string]map[string]any)
	for _, c := range msa {
		if c.SerialNumber == "" {
			continue
		}
		if v := c.SignalValue("THC_AmbientTemp"); v != nil {
			tempSensors[c.SerialNumber] = v
		}
		if msaFamily(c) == "THC" {
			if _, exists := msaThc[c.SerialNumber]; !exists {
				msaThc[c.SerialNumber] = msaSignals(c, "THC_")
			}
		}
	}

	return tempSensors, msaThc
}

func mergeMsaSyncSignals(msa models.ComponentList, syncMap map[string]any) {
	for _, c := range msa {
		for k, v := range msaSignals(c, "SYNC_") {
			if _, exists := syncMap[k]; !exists && v != nil {
				syncMap[k] = v
			}
		}
	}
}

func extractPackageSerials(thcList []any) []string {
	var packageSerials []string
	for _, tAny := range thcList {
		tMap, ok := tAny.(map[string]any)
		if !ok {
			continue
		}
		if sn, okSn := tMap["packageSerialNumber"].(string); okSn && sn != "" {
			packageSerials = append(packageSerials, sn)
		}
	}

	return packageSerials
}

func extractMsaTepods(msa models.ComponentList) map[string]models.Component {
	tepods := make(map[string]models.Component)
	for _, c := range msa {
		if c.SerialNumber != "" && msaFamily(c) == "POD" {
			tepods[c.SerialNumber] = c
		}
	}

	return tepods
}

func synthesizePW2Package(
	din string,
	i int,
	tMap map[string]any,
	tempSensors map[string]any,
	msaThc map[string]map[string]any,
	podList, pinvList []any,
	pairedPinv map[string]models.Component,
	msaTepods map[string]models.Component,
	out map[string]any,
) {
	serial, _ := tMap["packageSerialNumber"].(string)
	if serial == "" {
		return
	}
	part, _ := tMap["packagePartNumber"].(string)
	if part == "" {
		part = strconv.Itoa(i)
	}

	parentName := fmt.Sprintf("TETHC--%s--%s", part, serial)
	out[parentName] = buildPW2TETHC(din, part, serial, tMap, tempSensors, msaThc)

	var pod map[string]any
	if i < len(podList) {
		pod, _ = podList[i].(map[string]any)
	}
	var podMsa map[string]any
	if pairedPinv != nil {
		if comp, okComp := pairedPinv[serial]; okComp {
			if tepod, okTepod := msaTepods[comp.SerialNumber]; okTepod {
				podMsa = msaSignals(tepod, "POD_")
			}
		}
	}
	out[fmt.Sprintf("TEPOD--%s--%s", part, serial)] = buildPW2TEPOD(parentName, part, serial, tMap, pod, podMsa)

	var pinv map[string]any
	if i < len(pinvList) {
		pinv, _ = pinvList[i].(map[string]any)
	}
	var pinvMsa map[string]any
	if pairedPinv != nil {
		if comp, okComp := pairedPinv[serial]; okComp {
			pinvMsa = msaSignals(comp, "PINV_")
		}
	}
	out[fmt.Sprintf("TEPINV--%s--%s", part, serial)] = buildPW2TEPINV(parentName, part, serial, pinv, pinvMsa)
}

func synthesizePW2Vitals(controller map[string]any, din string, out map[string]any, syncMap map[string]any) {
	components := models.ParseComponents(controller)
	mergeMsaSyncSignals(components.MSA, syncMap)

	thcList, _ := lookup.Lookup(controller, "esCan", "bus", "THC").([]any)
	if len(thcList) == 0 {
		return
	}

	packageSerials := extractPackageSerials(thcList)
	pairedPinv := pw2MsaModulePairing(components.MSA, packageSerials)
	tempSensors, msaThc := extractMsaThcAndTemps(components.MSA)
	msaTepods := extractMsaTepods(components.MSA)

	podList, _ := lookup.Lookup(controller, "esCan", "bus", "POD").([]any)
	pinvList, _ := lookup.Lookup(controller, "esCan", "bus", "PINV").([]any)

	for i, tAny := range thcList {
		if tMap, ok := tAny.(map[string]any); ok {
			synthesizePW2Package(din, i, tMap, tempSensors, msaThc, podList, pinvList, pairedPinv, msaTepods, out)
		}
	}
}

// Vitals returns Powerwall vitals in TEDAPI format.
func (p *PyPowerwallTEDAPI) Vitals(ctx context.Context) (map[string]any, error) {
	out := make(map[string]any)

	// Critical invariant (from DESIGN.md):
	// TEDAPI vitals emits TESYNC--None--None and TESLA--None blocks when SYNC bus is absent.
	// TESLA--None componentParentDin (STSTSM--<din>) is where gateway DIN appears in TEDAPI vitals.
	din := p.client.din
	if din == "" {
		cfg := p.client.GetConfig(ctx, false)
		if v, ok := cfg["vin"].(string); ok {
			din = v
		}
	}

	out["TESLA--None"] = map[string]any{
		"componentParentDin": "STSTSM--" + din,
	}
	syncMap := map[string]any{}
	controller := p.client.GetDeviceController(ctx, false)
	if controller != nil {
		if uptime := p.getGatewayUptime(ctx, false); uptime != nil {
			syncMap["SYNC_Uptime"] = uptime.uptimeMs
		}
		synthesizePW2Vitals(controller, din, out, syncMap)
	}
	out["TESYNC--None--None"] = syncMap

	if componentsData := p.client.GetComponents(ctx, false); componentsData != nil {
		components := models.ParseComponents(componentsData)
		if pvac, pvs := synthesizeStringVitals(components); pvac != nil {
			out["PVAC--"+din] = pvac
			out["PVS--"+din] = pvs
		}
		synthesizePW3Vitals(components, din, out)
	}

	return out, nil
}

// GetTimeRemaining is unsupported in TEDAPI mode without local gateway system status.
func (p *PyPowerwallTEDAPI) GetTimeRemaining(_ context.Context) (*float64, error) {
	return nil, models.ErrUnsupported
}

func getMeterPower(s map[string]any, key string) float64 {
	if m, ok := s[key].(map[string]any); ok {
		if v, okVal := m["instant_power"].(float64); okVal {
			return v
		}
	}

	return 0.0
}

// Power returns current aggregate power values across site, solar, battery, and load.
func (p *PyPowerwallTEDAPI) Power(ctx context.Context) (map[string]float64, error) {
	site, solar, battery, load := 0.0, 0.0, 0.0, 0.0
	payload, err := p.Poll(ctx, "/api/meters/aggregates", false, false, false)
	if err == nil && payload != nil {
		if s, ok := payload.(map[string]any); ok {
			site = getMeterPower(s, meterSite)
			solar = getMeterPower(s, meterSolar)
			battery = getMeterPower(s, meterBattery)
			load = getMeterPower(s, meterLoad)
		}
	}

	return map[string]float64{
		meterSite:    site,
		meterSolar:   solar,
		meterBattery: battery,
		meterLoad:    load,
	}, nil
}

// FetchPower returns single sensor power or aggregate structure if verbose is true.
func (p *PyPowerwallTEDAPI) FetchPower(ctx context.Context, sensor string, verbose bool) (any, error) {
	if verbose {
		payload, err := p.Poll(ctx, "/api/meters/aggregates", false, false, false)
		if err != nil {
			return nil, err
		}
		if payload != nil {
			return lookup.Lookup(payload, sensor), nil
		}

		return nil, models.ErrNotFound
	}
	power, err := p.Power(ctx)
	if err != nil {
		return 0.0, err
	}

	return power[sensor], nil
}

// WiFiV1rReady performs a read-only probe for the opt-in WiFi-v1r fallback.
func (p *PyPowerwallTEDAPI) WiFiV1rReady(ctx context.Context) bool {
	if p.client == nil {
		return false
	}

	return p.client.WiFiV1rReady(ctx)
}

func (p *PyPowerwallTEDAPI) resolveDin(ctx context.Context, transport *TEDAPIv1r) string {
	var din string
	if transport != nil {
		din, _ = transport.GetDin(ctx)
	}
	if din == "" {
		p.client.mu.Lock()
		din = p.client.din
		p.client.mu.Unlock()
	}
	if din == "" {
		cfg := p.client.GetConfig(ctx, false)
		if v, ok := cfg["vin"].(string); ok {
			din = v
		}
	}

	return din
}

func (p *PyPowerwallTEDAPI) invalidatePowerSamples() {
	if p.client == nil || p.client.cache == nil {
		return
	}
	p.client.cache.Invalidate("status")
	p.client.cache.Invalidate("controller")
	p.client.cache.Invalidate("components")
}

// DispatchBatteryPower sets battery power temporarily via the signed v1r command.
//
// Use at your own risk: it overrides the backup reserve and grid export
// settings and could void your warranty.
func (p *PyPowerwallTEDAPI) DispatchBatteryPower(
	ctx context.Context,
	powerWatts float64,
	durationSeconds int,
) (models.BatteryDispatchResult, error) {
	if err := validation.ValidateBatteryDispatch(powerWatts, durationSeconds); err != nil {
		return models.BatteryDispatchResult{}, fmt.Errorf("%w: %w", models.ErrInvalidBatteryDispatch, err)
	}
	if p.v1r == nil {
		return models.BatteryDispatchResult{}, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return models.BatteryDispatchResult{}, models.ErrUnsupported
	}
	din := p.resolveDin(ctx, transport)
	if din == "" {
		return models.BatteryDispatchResult{}, models.ErrNotFound
	}
	res, err := transport.DispatchBatteryPower(ctx, din, powerWatts, durationSeconds)
	if err != nil {
		return models.BatteryDispatchResult{}, err
	}
	p.invalidatePowerSamples()

	return res, nil
}

// ResumeBatteryOperation releases a v1r battery power setpoint.
func (p *PyPowerwallTEDAPI) ResumeBatteryOperation(ctx context.Context) (models.BatteryResumeResult, error) {
	if p.v1r == nil {
		return models.BatteryResumeResult{}, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return models.BatteryResumeResult{}, models.ErrUnsupported
	}
	din := p.resolveDin(ctx, transport)
	if din == "" {
		return models.BatteryResumeResult{}, models.ErrNotFound
	}
	res, err := transport.ResumeBatteryOperation(ctx, din)
	if err != nil {
		return models.BatteryResumeResult{}, err
	}
	p.invalidatePowerSamples()

	return res, nil
}

// ScheduleMaxBackup delegates to the active v1r write transport if available.
func (p *PyPowerwallTEDAPI) ScheduleMaxBackup(ctx context.Context, durationSeconds int) (map[string]any, error) {
	if p.v1r == nil {
		return nil, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return nil, models.ErrUnsupported
	}
	ok, err := transport.ScheduleMaxBackup(ctx, durationSeconds)
	if err != nil {
		return nil, err
	}

	return map[string]any{"success": ok}, nil
}

// CancelMaxBackup delegates to the active v1r write transport if available.
func (p *PyPowerwallTEDAPI) CancelMaxBackup(ctx context.Context) (map[string]any, error) {
	if p.v1r == nil {
		return nil, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return nil, models.ErrUnsupported
	}
	ok, err := transport.CancelMaxBackup(ctx)
	if err != nil {
		return nil, err
	}

	return map[string]any{"success": ok}, nil
}

// GetBackupEvents delegates to the active v1r read transport if available.
func (p *PyPowerwallTEDAPI) GetBackupEvents(ctx context.Context) (map[string]any, error) {
	if p.v1r == nil {
		return nil, models.ErrUnsupported
	}
	transport := p.client.v1rReadTransport()
	if transport == nil {
		return nil, models.ErrUnsupported
	}

	return transport.GetBackupEvents(ctx)
}

// GoOffGrid requests intentional islanding through the signed v1r transport.
func (p *PyPowerwallTEDAPI) GoOffGrid(ctx context.Context) (models.Operation, error) {
	if p.v1r == nil {
		return models.Operation{}, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return models.Operation{}, models.ErrUnsupported
	}
	din := p.resolveDin(ctx, transport)
	if din == "" {
		return models.Operation{}, models.ErrNotFound
	}

	_, err := transport.SendIslandMode(ctx, din, IslandModeOffGrid, true)
	if err != nil {
		return models.Operation{}, err
	}

	return models.Operation{}, nil
}

// ReconnectGrid requests grid reconnection through the signed v1r transport.
func (p *PyPowerwallTEDAPI) ReconnectGrid(ctx context.Context) (models.Operation, error) {
	if p.v1r == nil {
		return models.Operation{}, models.ErrUnsupported
	}
	transport := p.client.v1rWriteTransport(ctx)
	if transport == nil {
		return models.Operation{}, models.ErrUnsupported
	}
	din := p.resolveDin(ctx, transport)
	if din == "" {
		return models.Operation{}, models.ErrNotFound
	}

	_, err := transport.SendIslandMode(ctx, din, IslandModeReconnect, false)
	if err != nil {
		return models.Operation{}, err
	}

	return models.Operation{}, nil
}
