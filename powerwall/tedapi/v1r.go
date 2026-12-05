package tedapi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/pkgs/logger"
	"github.com/blackbirdworks/gopowerwall/pkgs/validation"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/teslapower"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tagSignatureType   = 0
	tagDomain          = 1
	tagPersonalization = 2
	tagExpiresAt       = 4
	tagEnd             = 0xFF

	tagLenOne        = 1
	tagLenFour       = 4
	rsaSignatureType = 7
	domainEnergyDev  = 7
	expirationOffset = 12
	minBackupSeconds = 60
	tzChicago        = "America/Chicago"
	keyTimezone      = "timezone"

	// maxBackupSeconds is the upper bound accepted by ScheduleMaxBackup,
	// enforced before the value is narrowed into the protobuf
	// DurationSeconds field, which is uint32. This is the type's own
	// limit (math.MaxUint32), not a documented upstream limit: neither
	// pypowerwall's schedule_max_backup nor docs/parity-matrix.md states a
	// tighter maximum, so rather than inventing a "sane" cutoff (e.g. 24
	// hours) that could reject a legitimate request we don't have grounds
	// for rejecting, this uses the widest value that can round-trip
	// through the wire field and lets the gateway itself be the authority
	// on what backup duration makes physical sense.
	maxBackupSeconds = math.MaxUint32

	// IslandModeReconnect is mode 1: close the contactor to reconnect to the grid.
	IslandModeReconnect = 1
	// IslandModeOffGrid is mode 6: open the contactor to physically island off-grid.
	IslandModeOffGrid = 6

	statusCodeUnimplemented = 12

	authNotVerifiedPhrase = "authorization not verified"
	plainTextMaxLen       = 512
	asciiPrintMin         = 32
	asciiPrintMax         = 127
	asciiTab              = 9
	asciiLF               = 10
	asciiCR               = 13
	previewMaxBytes       = 200
)

// ErrNoDin is returned when a signed v1r request is attempted without a known DIN.
var ErrNoDin = errors.New("v1r: no DIN (not connected) - unable to sign request")

// TEDAPIv1r implements RSA-signed transport for Powerwall 3 LAN TEDAPI (/tedapi/v1r).
type TEDAPIv1r struct {
	privateKey     *rsa.PrivateKey
	client         *http.Client
	host           string
	password       string
	token          string
	din            string
	KeyFingerprint string
	publicKeyDER   []byte
	timeout        time.Duration
	poolMaxSize    int
	mu             sync.Mutex
}

// NewTEDAPIv1r initializes a new TEDAPIv1r instance.
func NewTEDAPIv1r(host, password, rsaKeyPath string, timeout time.Duration, poolMaxSize int) (*TEDAPIv1r, error) {
	keyBytes, err := os.ReadFile(rsaKeyPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%s)", models.ErrRSAKeyParse, rsaKeyPath, err.Error())
	}

	block, _ := pem.Decode(keyBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: failed to parse PEM block from %s", models.ErrRSAKeyParse, rsaKeyPath)
	}

	var privKey *rsa.PrivateKey
	if key, parseErr := x509.ParsePKCS1PrivateKey(block.Bytes); parseErr == nil {
		privKey = key
	} else if key, parseErr8 := x509.ParsePKCS8PrivateKey(block.Bytes); parseErr8 == nil {
		var ok bool
		privKey, ok = key.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: key in %s is not an RSA private key", models.ErrRSAKeyParse, rsaKeyPath)
		}
	} else {
		return nil, fmt.Errorf(
			"%w: unable to parse key from %s: %s",
			models.ErrRSAKeyParse,
			rsaKeyPath,
			parseErr.Error(),
		)
	}

	pubDER := x509.MarshalPKCS1PublicKey(&privKey.PublicKey)
	fp := sha256.Sum256(pubDER)
	keyFP := hex.EncodeToString(fp[:])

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

	return &TEDAPIv1r{
		host:           host,
		password:       password,
		timeout:        timeout,
		poolMaxSize:    poolMaxSize,
		privateKey:     privKey,
		publicKeyDER:   pubDER,
		KeyFingerprint: keyFP,
		client:         client,
	}, nil
}

// Close releases idle HTTP connections held by the v1r transport.
func (v *TEDAPIv1r) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.client != nil {
		v.client.CloseIdleConnections()
	}
}

// HasToken reports whether the v1r transport currently holds a Bearer token.
func (v *TEDAPIv1r) HasToken() bool {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.token != ""
}

// Login authenticates with the gateway via /api/login/Basic to obtain a Bearer token.
func (v *TEDAPIv1r) Login(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	url := fmt.Sprintf("https://%s/api/login/Basic", v.host)
	payload := map[string]any{
		"username": "customer",
		"password": v.password,
		"email":    "customer@customer.domain",
		"clientInfo": map[string]string{
			keyTimezone: tzChicago,
		},
	}
	body, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("v1r login error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)

		return fmt.Errorf("%w: login failed (HTTP %d): %s", models.ErrLogin, resp.StatusCode, string(b))
	}

	var res models.LoginResponse
	if decodeErr := json.NewDecoder(resp.Body).Decode(&res); decodeErr != nil {
		return fmt.Errorf("v1r login parse error: %w", decodeErr)
	}

	v.token = res.Token
	logger.Load(ctx).DebugContext(ctx, "v1r login successful, token acquired")

	return nil
}

// GetDin queries the gateway DIN via /tedapi/din.
func (v *TEDAPIv1r) GetDin(ctx context.Context) (string, error) {
	v.mu.Lock()
	if v.din != "" {
		din := v.din
		v.mu.Unlock()

		return din, nil
	}
	v.mu.Unlock()

	url := fmt.Sprintf("https://%s/tedapi/din", v.host)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	v.mu.Lock()
	if v.token != "" {
		req.Header.Set("Authorization", "Bearer "+v.token)
	}
	v.mu.Unlock()

	resp, err := v.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("v1r get_din error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: get_din failed (HTTP %d)", models.ErrUnexpectedStatus, resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	din := strings.TrimSpace(string(decompressResponse(b)))

	v.mu.Lock()
	v.din = din
	v.mu.Unlock()

	return din, nil
}

// BuildTLVPayload builds the binary TLV payload for RSA signing. It returns
// models.ErrDinTooLong if din is too long for the single-byte length prefix
// used by tag 2 (TAG_PERSONALIZATION): din is not a compile-time constant,
// it comes from GetDin, which reads it verbatim off the network (over a
// connection that skips certificate verification, see
// docs/tls-verification.md), so its length is not something this function
// can assume rather than check.
func (v *TEDAPIv1r) BuildTLVPayload(din string, expiresAt uint32, innerBytes []byte) ([]byte, error) {
	dinLen := len(din)
	if dinLen > math.MaxUint8 {
		return nil, fmt.Errorf("%w: din is %d bytes, maximum is %d", models.ErrDinTooLong, dinLen, math.MaxUint8)
	}

	var buf bytes.Buffer

	// Tag 0: TAG_SIGNATURE_TYPE = RSA (7)
	buf.WriteByte(tagSignatureType)
	buf.WriteByte(tagLenOne)
	buf.WriteByte(rsaSignatureType)

	// Tag 1: TAG_DOMAIN = ENERGY_DEVICE (7)
	buf.WriteByte(tagDomain)
	buf.WriteByte(tagLenOne)
	buf.WriteByte(domainEnergyDev)

	// Tag 2: TAG_PERSONALIZATION = din
	buf.WriteByte(tagPersonalization)
	buf.WriteByte(uint8(dinLen))
	buf.WriteString(din)

	// Tag 4: TAG_EXPIRES_AT = 4-byte big-endian uint32
	buf.WriteByte(tagExpiresAt)
	buf.WriteByte(tagLenFour)
	var expBytes [tagLenFour]byte
	binary.BigEndian.PutUint32(expBytes[:], expiresAt)
	buf.Write(expBytes[:])

	// Tag 255: TAG_END (0xFF)
	buf.WriteByte(tagEnd)

	// Append inner payload
	buf.Write(innerBytes)

	return buf.Bytes(), nil
}

// Sign signs the TLV payload using RSA PKCS#1 v1.5 with SHA-512.
func (v *TEDAPIv1r) Sign(tlvPayload []byte) ([]byte, error) {
	hashed := sha512.Sum512(tlvPayload)

	return rsa.SignPKCS1v15(rand.Reader, v.privateKey, crypto.SHA512, hashed[:])
}

func (v *TEDAPIv1r) signPayload(din string, envelopeBytes []byte) ([]byte, error) {
	routable := &combined.RoutableMessage{
		ToDestination: &combined.Destination{
			SubDestination: &combined.Destination_Domain{
				Domain: combined.Domain_DOMAIN_ENERGY_DEVICE,
			},
		},
		Payload: &combined.RoutableMessage_ProtobufMessageAsBytes{
			ProtobufMessageAsBytes: envelopeBytes,
		},
		Uuid: []byte(strconv.FormatInt(time.Now().UnixNano(), 10)),
	}

	// Reviewed narrowing conversion (not a CodeQL finding, checked as part
	// of hardening the sibling conversion below): time.Now().Unix() is not
	// user input, and uint32 cannot hold a value this large until the
	// Unix epoch itself overflows uint32 in the year 2106. This waiver
	// stays legitimate for the working life of this code.
	//nolint:gosec // Unix timestamp is within 32-bit uint expiration range until year 2106.
	expiresAt := uint32(time.Now().Unix()) + expirationOffset

	tlvPayload, err := v.BuildTLVPayload(din, expiresAt, envelopeBytes)
	if err != nil {
		return nil, err
	}

	sig, err := v.Sign(tlvPayload)
	if err != nil {
		return nil, fmt.Errorf("v1r sign error: %w", err)
	}

	routable.SignatureData = &combined.SignatureData{
		SignerIdentity: &combined.KeyIdentity{
			IdentityType: &combined.KeyIdentity_PublicKey{
				PublicKey: v.publicKeyDER,
			},
		},
		SigType: &combined.SignatureData_RsaData{
			RsaData: &combined.RsaSignatureData{
				ExpiresAt: expiresAt,
				Signature: sig,
			},
		},
	}

	wireBytes, err := proto.Marshal(routable)
	if err != nil {
		return nil, fmt.Errorf("v1r marshal error: %w", err)
	}

	return wireBytes, nil
}

// PostV1r wraps envelopeBytes in an RSA-signed RoutableMessage and POSTs to /tedapi/v1r.
func (v *TEDAPIv1r) PostV1r(ctx context.Context, envelopeBytes []byte, din string) ([]byte, error) {
	if din == "" {
		return nil, ErrNoDin
	}

	wireBytes, err := v.signPayload(din, envelopeBytes)
	if err != nil {
		return nil, err
	}

	url := fmt.Sprintf("https://%s/tedapi/v1r", v.host)
	resp, err := v.doPost(ctx, url, wireBytes)
	if err != nil {
		return nil, fmt.Errorf("v1r post error: %w", err)
	}
	defer resp.Body.Close()

	if retryResp := v.retryAfterReAuth(ctx, resp, url, din, envelopeBytes); retryResp != nil {
		defer retryResp.Body.Close()
		resp = retryResp
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: POST failed with HTTP %d", models.ErrUnexpectedStatus, resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var respMsg combined.RoutableMessage
	if unmarshalErr := proto.Unmarshal(respBytes, &respMsg); unmarshalErr != nil {
		return nil, fmt.Errorf("v1r unmarshal response error: %w", unmarshalErr)
	}

	return v.checkV1rResponse(ctx, respBytes, &respMsg)
}

// IsRequestFault reports whether fault is a request-level fault (busy, timeout,
// invalid/unsupported command, decoding, internal, or bad parameter) where the
// gateway answered and refused a single request, as opposed to a key, signature,
// or clock fault affecting all signed requests.
func IsRequestFault(fault combined.MessageFault_E) bool {
	switch fault {
	case combined.MessageFault_E_MESSAGEFAULT_ERROR_BUSY,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_INVALID_COMMAND,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_DECODING,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_INTERNAL,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_BAD_PARAMETER,
		combined.MessageFault_E_MESSAGEFAULT_ERROR_REMOTE_SERVICE_REQUEST_NOT_SUPPORTED:
		return true
	default:
		return false
	}
}

func plainText(payload []byte) (string, bool) {
	if len(payload) == 0 || len(payload) > plainTextMaxLen {
		return "", false
	}
	for _, b := range payload {
		if (b < asciiPrintMin || b >= asciiPrintMax) && b != asciiTab && b != asciiLF && b != asciiCR {
			return "", false
		}
	}

	return strings.TrimSpace(string(payload)), true
}

func envelopePreview(respMsg *combined.RoutableMessage) string {
	if respMsg == nil {
		return "(unavailable)"
	}
	size := len(respMsg.GetProtobufMessageAsBytes())
	envelope := proto.CloneOf(respMsg)
	envelope.Payload = nil
	b, err := proto.Marshal(envelope)
	if err != nil {
		return "(unavailable)"
	}
	limit := min(len(b), previewMaxBytes)
	preview := hex.EncodeToString(b[:limit])
	if size > 0 {
		return fmt.Sprintf("%s (inner payload: %d bytes, not shown)", preview, size)
	}

	return preview
}

func (v *TEDAPIv1r) handleV1rMessageFault(
	ctx context.Context,
	respBytes []byte,
	respMsg *combined.RoutableMessage,
	fault combined.MessageFault_E,
) error {
	if fault == combined.MessageFault_E_MESSAGEFAULT_ERROR_UNKNOWN_KEY_ID {
		logger.Load(ctx).WarnContext(
			ctx,
			"v1r RSA key is not recognized by gateway (UNKNOWN_KEY_ID)",
			"key_fingerprint", v.KeyFingerprint,
			"response_bytes", len(respBytes),
			"envelope_preview", envelopePreview(respMsg),
		)

		return fmt.Errorf("%w: key fingerprint %s", models.ErrUnknownKeyID, v.KeyFingerprint)
	}
	if !IsRequestFault(fault) {
		logger.Load(ctx).ErrorContext(ctx, "v1r response fault", "fault", fault.String())

		return fmt.Errorf("%w: %s (%d)", models.ErrMessageFault, fault.String(), fault)
	}
	if fault == combined.MessageFault_E_MESSAGEFAULT_ERROR_TIMEOUT {
		logger.Load(ctx).DebugContext(
			ctx,
			"v1r response fault (sub-device may not be routable via v1r)",
			"fault", fault.String(),
		)
	} else {
		logger.Load(ctx).ErrorContext(ctx, "v1r response fault", "fault", fault.String())
	}

	return fmt.Errorf(
		"%w (%w): %s (%d)",
		models.ErrMessageFault,
		models.ErrRequestFault,
		fault.String(),
		fault,
	)
}

func (v *TEDAPIv1r) checkV1rResponse(
	ctx context.Context,
	respBytes []byte,
	respMsg *combined.RoutableMessage,
) ([]byte, error) {
	status := respMsg.GetSignedMessageStatus()
	if status != nil && status.GetMessageFault() != combined.MessageFault_E_MESSAGEFAULT_ERROR_NONE {
		return nil, v.handleV1rMessageFault(ctx, respBytes, respMsg, status.GetMessageFault())
	}

	inner := respMsg.GetProtobufMessageAsBytes()
	if err := checkAuthNotVerified(ctx, respBytes, respMsg, inner); err != nil {
		return nil, err
	}

	return inner, nil
}

func checkAuthNotVerified(
	ctx context.Context,
	respBytes []byte,
	respMsg *combined.RoutableMessage,
	inner []byte,
) error {
	innerText, isText := plainText(inner)
	innerMatched := isText && strings.Contains(strings.ToLower(innerText), authNotVerifiedPhrase)

	outside := proto.CloneOf(respMsg)
	outside.Payload = nil
	outsideBytes, _ := proto.Marshal(outside)
	outsideMatched := bytes.Contains(bytes.ToLower(outsideBytes), []byte(authNotVerifiedPhrase))

	if !innerMatched && !outsideMatched {
		return nil
	}

	preview := envelopePreview(respMsg)
	if isText {
		preview = innerText
	}
	logger.Load(ctx).WarnContext(
		ctx,
		"v1r RSA key is registered but not yet verified by gateway (PENDING_VERIFICATION)",
		"response_bytes", len(respBytes),
		"preview", preview,
	)

	return fmt.Errorf("%w: %w", models.ErrLogin, models.ErrAuthNotVerified)
}

// doPost issues a single signed POST of wireBytes to url.
func (v *TEDAPIv1r) doPost(ctx context.Context, url string, wireBytes []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	return v.client.Do(req)
}

// retryAfterReAuth re-POSTs wireBytes once after a fresh login when resp
// indicates the bearer token was rejected (401/403), returning the new
// response for the caller to use (and close) in place of resp. It returns
// nil - leaving resp as the caller's response to use - when no retry was
// attempted, or when the login or the retry itself failed; PostV1r's own
// status check then reports the (still unauthorized) failure from resp.
func (v *TEDAPIv1r) retryAfterReAuth(
	ctx context.Context,
	resp *http.Response,
	url string,
	din string,
	envelopeBytes []byte,
) *http.Response {
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return nil
	}

	logger.Load(ctx).WarnContext(ctx, "v1r auth error, attempting re-login", "status", resp.StatusCode)
	if err := v.Login(ctx); err != nil {
		return nil
	}

	retryWireBytes, err := v.signPayload(din, envelopeBytes)
	if err != nil {
		return nil
	}

	retryResp, err := v.doPost(ctx, url, retryWireBytes)
	if err != nil {
		return nil
	}

	return retryResp
}

// SendTEGMessage sends a TEGMessages command via v1r and parses the response envelope.
func (v *TEDAPIv1r) SendTEGMessage(
	ctx context.Context,
	din string,
	teg *combined.TEGMessages,
) (*combined.MessageEnvelope, error) {
	msg := &combined.MessageEnvelope{
		DeliveryChannel: combined.DeliveryChannel_DELIVERY_CHANNEL_HERMES_COMMAND,
		Sender: &combined.Participant{
			Id: &combined.Participant_AuthorizedClient{
				AuthorizedClient: 1, // CUSTOMER_MOBILE_APP
			},
		},
		Recipient: &combined.Participant{
			Id: &combined.Participant_Din{
				Din: din,
			},
		},
		Payload: &combined.MessageEnvelope_Teg{
			Teg: teg,
		},
	}

	envelopeBytes, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}

	inner, err := v.PostV1r(ctx, envelopeBytes, din)
	if err != nil {
		return nil, err
	}

	var respEnv combined.MessageEnvelope
	if unmarshalErr := proto.Unmarshal(inner, &respEnv); unmarshalErr != nil {
		return nil, fmt.Errorf("send_teg_message unmarshal error: %w", unmarshalErr)
	}

	return &respEnv, nil
}

// validateBackupDuration rejects a duration that cannot round-trip through
// the wire protocol's uint32 DurationSeconds field: negative values would
// wrap to roughly 4.29 billion seconds when narrowed with uint32(...), and
// values above maxBackupSeconds would silently truncate. Both are rejected
// here, before any conversion is attempted, rather than clamped or masked.
func validateBackupDuration(durationSeconds int) error {
	if durationSeconds < 0 {
		return fmt.Errorf(
			"%w: duration must not be negative, got %d seconds",
			models.ErrInvalidBackupDuration, durationSeconds,
		)
	}
	if int64(durationSeconds) > maxBackupSeconds {
		return fmt.Errorf(
			"%w: duration must not exceed %d seconds, got %d",
			models.ErrInvalidBackupDuration, int64(maxBackupSeconds), durationSeconds,
		)
	}

	return nil
}

// ScheduleMaxBackup schedules a manual backup event (storm watch / max backup) via v1r TEGMessages.
// It returns models.ErrInvalidBackupDuration, wrapped, if durationSeconds is
// negative or larger than [maxBackupSeconds] - this is validated before any
// conversion, so an out-of-range value is rejected rather than silently
// wrapped or truncated when narrowed into the wire protocol's uint32
// DurationSeconds field.
func (v *TEDAPIv1r) ScheduleMaxBackup(ctx context.Context, durationSeconds int) (bool, error) {
	if err := validateBackupDuration(durationSeconds); err != nil {
		return false, err
	}

	din, err := v.GetDin(ctx)
	if err != nil {
		return false, err
	}
	if durationSeconds < minBackupSeconds {
		durationSeconds = minBackupSeconds
	}

	// Gateway requires canceling existing backup event before scheduling new
	_, _ = v.CancelMaxBackup(ctx)

	now := time.Now().Unix()
	teg := &combined.TEGMessages{
		Message: &combined.TEGMessages_ScheduleManualBackupEventRequest{
			ScheduleManualBackupEventRequest: &combined.TEGAPIScheduleManualBackupEventRequest{
				SchedulingInfo: &combined.ControlEventSchedulingInfo{
					StartTime: &timestamppb.Timestamp{
						Seconds: now,
					},
					DurationSeconds: uint32(durationSeconds),
					Priority:        math.MaxUint64,
				},
			},
		},
	}

	resp, err := v.SendTEGMessage(ctx, din, teg)
	if err != nil {
		return false, err
	}

	if resp.GetTeg() != nil && resp.GetTeg().GetScheduleManualBackupEventResponse() != nil {
		logger.Load(ctx).DebugContext(ctx, "max backup scheduled", "duration_seconds", durationSeconds)

		return true, nil
	}

	return false, fmt.Errorf("%w: schedule_max_backup", models.ErrUnexpectedResponse)
}

// CancelMaxBackup cancels the active manual backup event via v1r TEGMessages.
func (v *TEDAPIv1r) CancelMaxBackup(ctx context.Context) (bool, error) {
	din, err := v.GetDin(ctx)
	if err != nil {
		return false, err
	}

	teg := &combined.TEGMessages{
		Message: &combined.TEGMessages_CancelManualBackupEventRequest{
			CancelManualBackupEventRequest: &combined.TEGAPICancelManualBackupEventRequest{},
		},
	}

	resp, err := v.SendTEGMessage(ctx, din, teg)
	if err != nil {
		return false, err
	}

	if resp.GetTeg() != nil && resp.GetTeg().GetCancelManualBackupEventResponse() != nil {
		logger.Load(ctx).DebugContext(ctx, "max backup cancelled")

		return true, nil
	}

	return false, fmt.Errorf("%w: cancel_max_backup", models.ErrUnexpectedResponse)
}

// GetBackupEvents retrieves active backup events via v1r TEGMessages.
func (v *TEDAPIv1r) GetBackupEvents(ctx context.Context) (map[string]any, error) {
	din, err := v.GetDin(ctx)
	if err != nil {
		return nil, err
	}

	teg := &combined.TEGMessages{
		Message: &combined.TEGMessages_GetBackupEventsRequest{
			GetBackupEventsRequest: &combined.TEGAPIGetBackupEventsRequest{},
		},
	}

	resp, err := v.SendTEGMessage(ctx, din, teg)
	if err != nil {
		return nil, err
	}

	res := resp.GetTeg().GetGetBackupEventsResponse()
	if res == nil {
		return nil, fmt.Errorf("%w: get_backup_events", models.ErrEmptyResponse)
	}

	backupEvents := make([]any, 0, len(res.GetBackupEvents()))
	for _, b := range res.GetBackupEvents() {
		bMap := map[string]any{
			"id":   b.GetId(),
			"name": b.GetName(),
		}
		if info := b.GetSchedulingInfo(); info != nil {
			bMap["duration_seconds"] = info.GetDurationSeconds()
			bMap["priority"] = info.GetPriority()
		}
		backupEvents = append(backupEvents, bMap)
	}

	out := map[string]any{
		"backup_events": backupEvents,
	}
	if m := res.GetManualBackupEvent(); m != nil && m.GetSchedulingInfo() != nil {
		out["manual_backup_event"] = map[string]any{
			"duration_seconds": m.GetSchedulingInfo().GetDurationSeconds(),
			"priority":         m.GetSchedulingInfo().GetPriority(),
		}
	}

	return out, nil
}

// APIGet makes an authenticated GET request with the Bearer token to a standard gateway endpoint.
func (v *TEDAPIv1r) APIGet(ctx context.Context, path string) (any, error) {
	url := fmt.Sprintf("https://%s%s", v.host, path)
	resp, err := v.doAPIGet(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		logger.Load(ctx).WarnContext(ctx, "v1r api_get auth error, attempting re-login", "status", resp.StatusCode)
		if loginErr := v.Login(ctx); loginErr != nil {
			return nil, loginErr
		}
		retryResp, retryErr := v.doAPIGet(ctx, url)
		if retryErr != nil {
			return nil, retryErr
		}
		defer retryResp.Body.Close()
		resp = retryResp
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: API GET %s HTTP %d", models.ErrUnexpectedStatus, path, resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var parsed any
	if unmarshalErr := json.Unmarshal(b, &parsed); unmarshalErr == nil {
		return parsed, nil
	}

	return string(b), nil
}

func (v *TEDAPIv1r) doAPIGet(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	if v.token != "" {
		req.Header.Set("Authorization", "Bearer "+v.token)
	}
	v.mu.Unlock()

	return v.client.Do(req)
}

// DispatchBatteryPower sends a timed battery power setpoint over signed v1r:
// positive watts discharge, negative watts charge, and zero requests zero battery power.
//
// Use at your own risk: a dispatch overrides the backup reserve and grid export
// settings and could void your warranty. Each accepted dispatch is logged at WARN.
func (v *TEDAPIv1r) DispatchBatteryPower(
	ctx context.Context,
	din string,
	powerWatts float64,
	durationSeconds int,
) (models.BatteryDispatchResult, error) {
	if err := validation.ValidateBatteryDispatch(powerWatts, durationSeconds); err != nil {
		return models.BatteryDispatchResult{}, fmt.Errorf("%w: %w", models.ErrInvalidBatteryDispatch, err)
	}
	if durationSeconds < validation.MinDispatchDurationSeconds ||
		durationSeconds > validation.MaxDispatchDurationSeconds {
		return models.BatteryDispatchResult{}, models.ErrInvalidBatteryDispatch
	}

	teg := &combined.TEGMessages{
		Message: &combined.TEGMessages_DispatchBatteryPowerRequest{
			DispatchBatteryPowerRequest: &combined.TEGAPIDispatchBatteryPowerRequest{
				RealPower: &combined.TEGAPIDispatchBatteryPowerRequest_RealPowerCommand{
					PowerWatts:      powerWatts,
					DurationSeconds: uint32(durationSeconds),
				},
			},
		},
	}

	if err := v.sendBatteryDispatch(ctx, din, teg); err != nil {
		return models.BatteryDispatchResult{}, err
	}

	action := "hold"
	if powerWatts > 0 {
		action = "discharge"
	} else if powerWatts < 0 {
		action = "charge"
	}
	logger.Load(ctx).WarnContext(
		ctx,
		fmt.Sprintf(
			"Battery dispatch accepted: %s %g W for %d s. A dispatch overrides "+
				"the backup reserve and grid export settings and could void your "+
				"warranty - use at your own risk.",
			action,
			math.Abs(powerWatts),
			durationSeconds,
		),
	)

	return models.BatteryDispatchResult{
		PowerWatts:      powerWatts,
		DurationSeconds: durationSeconds,
	}, nil
}

// ResumeBatteryOperation releases a timed battery dispatch and resumes the configured operating mode.
func (v *TEDAPIv1r) ResumeBatteryOperation(ctx context.Context, din string) (models.BatteryResumeResult, error) {
	teg := &combined.TEGMessages{
		Message: &combined.TEGMessages_DispatchBatteryPowerRequest{
			DispatchBatteryPowerRequest: &combined.TEGAPIDispatchBatteryPowerRequest{
				ResumeDeviceMode: &combined.TEGAPIDispatchBatteryPowerRequest_ResumeDeviceOperatingMode{},
			},
		},
	}

	if err := v.sendBatteryDispatch(ctx, din, teg); err != nil {
		return models.BatteryResumeResult{}, err
	}

	return models.BatteryResumeResult{
		ResumeBatteryOperation: true,
	}, nil
}

func (v *TEDAPIv1r) sendBatteryDispatch(ctx context.Context, din string, teg *combined.TEGMessages) error {
	resp, err := v.SendTEGMessage(ctx, din, teg)
	if err != nil {
		logger.Load(ctx).ErrorContext(ctx, "Battery dispatch failed", "error", err)

		return fmt.Errorf("battery dispatch failed: %w", err)
	}
	if resp == nil {
		logger.Load(ctx).ErrorContext(ctx, "Battery dispatch: no v1r response")

		return fmt.Errorf("%w: battery dispatch: no v1r response", models.ErrEmptyResponse)
	}
	if commonMsg := resp.GetCommon(); commonMsg != nil && commonMsg.GetErrorResponse() != nil {
		status := commonMsg.GetErrorResponse().GetStatus()
		note := ""
		if status.GetCode() == statusCodeUnimplemented {
			note = ", not supported by gateway firmware"
		}
		msg := fmt.Sprintf(
			"Battery dispatch rejected: %s (status code %d%s)",
			status.GetMessage(),
			status.GetCode(),
			note,
		)
		logger.Load(ctx).ErrorContext(ctx, msg)

		return fmt.Errorf("%w: %s", models.ErrUnexpectedResponse, msg)
	}
	if tegMsg := resp.GetTeg(); tegMsg != nil && tegMsg.GetDispatchBatteryPowerResponse() != nil {
		return nil
	}

	logger.Load(ctx).ErrorContext(ctx, "Battery dispatch: response omitted dispatch_battery_power_response")

	return fmt.Errorf(
		"%w: battery dispatch: response omitted dispatch_battery_power_response",
		models.ErrUnexpectedResponse,
	)
}

// SendIslandMode sends Tesla's TEGAPISetIslandModeRequest via the signed v1r path.
// mode 6 + force=true physically opens the grid contactor (intentional islanding);
// mode 1 closes it (grid reconnect).
func (v *TEDAPIv1r) SendIslandMode(ctx context.Context, din string, mode int, force bool) (map[string]any, error) {
	if mode != IslandModeReconnect && mode != IslandModeOffGrid {
		return nil, fmt.Errorf("%w: got %d", models.ErrInvalidIslandMode, mode)
	}

	teg := &teslapower.TEGMessages{
		Message: &teslapower.TEGMessages_SetIslandModeRequest{
			SetIslandModeRequest: &teslapower.TEGAPISetIslandModeRequest{
				Mode:  int32(mode),
				Force: force,
			},
		},
	}

	envelope := &teslapower.MessageEnvelope{
		DeliveryChannel: 1, // DELIVERY_CHANNEL_HERMES_COMMAND
		Sender: &teslapower.Participant{
			Id: &teslapower.Participant_AuthorizedClient{
				AuthorizedClient: 1, // CUSTOMER_MOBILE_APP
			},
		},
		Recipient: &teslapower.Participant{
			Id: &teslapower.Participant_Din{
				Din: din,
			},
		},
		Payload: &teslapower.MessageEnvelope_Teg{
			Teg: teg,
		},
	}

	wireBytes, err := proto.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("marshal island mode request: %w", err)
	}

	respBytes, err := v.PostV1r(ctx, wireBytes, din)
	if err != nil {
		return nil, fmt.Errorf("post island mode request: %w", err)
	}

	var respEnv teslapower.MessageEnvelope
	if unmarshalErr := proto.Unmarshal(respBytes, &respEnv); unmarshalErr != nil {
		return nil, fmt.Errorf("unmarshal island mode response: %w", unmarshalErr)
	}

	var result *int32
	if tegResp := respEnv.GetTeg(); tegResp != nil {
		if islandResp := tegResp.GetSetIslandModeResponse(); islandResp != nil {
			r := islandResp.GetResult()
			result = &r
		}
	}

	res := map[string]any{
		"mode":  mode,
		"force": force,
	}
	if result != nil {
		res["result"] = *result
	} else {
		res["result"] = nil
	}

	return res, nil
}
