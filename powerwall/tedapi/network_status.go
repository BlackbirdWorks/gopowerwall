package tedapi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/pkgs/logger"
	"github.com/blackbirdworks/gopowerwall/powerwall/proto/tedapi/combined"
)

const (
	networkStatusCacheKey = "network_status"
	ipv4ByteLen           = 4
)

// FormatIPv4 renders a fixed32 IPv4 value (host byte order, MSB first,
// e.g. 0xC0A80102 -> "192.168.1.2") as a dotted-quad string, or nil when 0.
func FormatIPv4(value uint32) *string {
	if value == 0 {
		return nil
	}

	var b [ipv4ByteLen]byte
	binary.BigEndian.PutUint32(b[:], value)
	s := netip.AddrFrom4(b).String()

	return &s
}

// FormatMAC renders MAC address bytes as lowercase colon-separated hex
// (aa:bb:cc:dd:ee:ff), or nil when empty.
func FormatMAC(value []byte) *string {
	if len(value) == 0 {
		return nil
	}

	var b strings.Builder
	for i, octet := range value {
		if i > 0 {
			b.WriteByte(':')
		}
		fmt.Fprintf(&b, "%02x", octet)
	}
	s := b.String()

	return &s
}

func deviceStateName(v combined.NetworkDeviceState) string {
	if name, ok := combined.NetworkDeviceState_name[int32(v)]; ok {
		return name
	}

	return fmt.Sprintf("UNKNOWN (%d)", int32(v))
}

func deviceStateReasonName(v combined.NetworkDeviceStateReason) string {
	if name, ok := combined.NetworkDeviceStateReason_name[int32(v)]; ok {
		return name
	}

	return fmt.Sprintf("UNKNOWN (%d)", int32(v))
}

func wifiSecurityTypeName(v combined.WifiNetworkSecurityType) string {
	if name, ok := combined.WifiNetworkSecurityType_name[int32(v)]; ok {
		return name
	}

	return fmt.Sprintf("UNKNOWN (%d)", int32(v))
}

// NetworkInterfaceFromProto converts a protobuf NetworkInterface into a models.NetworkInterfaceStatus.
func NetworkInterfaceFromProto(iface *combined.NetworkInterface) *models.NetworkInterfaceStatus {
	if iface == nil {
		return nil
	}

	conn := iface.GetConnectivityStatus()
	rssiMsg := conn.GetRssi()

	var signalPct *uint32
	if rssiMsg != nil && rssiMsg.GetSignalStrengthPercent() != nil {
		val := rssiMsg.GetSignalStrengthPercent().GetValue()
		signalPct = &val
	}

	// Plain sint32: proto3 cannot distinguish unset from 0, and 0 dBm is not
	// a real radio reading, so 0 maps to nil.
	var rssiVal *int32
	if rssiMsg != nil && rssiMsg.GetValue() != 0 {
		val := rssiMsg.GetValue()
		rssiVal = &val
	}

	var snrVal *int32
	if conn != nil && conn.GetSnr() != nil {
		val := conn.GetSnr().GetValue()
		snrVal = &val
	}

	var ipv4 *models.NetworkIPv4Config
	if cfg := iface.GetIpv4Config(); cfg != nil {
		dns := make([]string, 0, len(cfg.GetDns()))
		for _, entry := range cfg.GetDns() {
			if formatted := FormatIPv4(entry); formatted != nil {
				dns = append(dns, *formatted)
			}
		}
		ipv4 = &models.NetworkIPv4Config{
			DHCPEnabled: cfg.GetDhcpEnabled(),
			Address:     FormatIPv4(cfg.GetAddress()),
			SubnetMask:  FormatIPv4(cfg.GetSubnetMask()),
			Gateway:     FormatIPv4(cfg.GetGateway()),
			DNS:         dns,
		}
	}

	return &models.NetworkInterfaceStatus{
		Enabled:               iface.GetEnabled(),
		ActiveRoute:           iface.GetActiveRoute(),
		ConnectedPhysical:     conn.GetConnectedPhysical(),
		ConnectedInternet:     conn.GetConnectedInternet(),
		ConnectedTesla:        conn.GetConnectedTesla(),
		SignalStrengthPercent: signalPct,
		RSSI:                  rssiVal,
		SNR:                   snrVal,
		DeviceState:           deviceStateName(iface.GetDeviceState()),
		DeviceStateReason:     deviceStateReasonName(iface.GetDeviceStateReason()),
		MACAddress:            FormatMAC(iface.GetMacAddress()),
		IPv4:                  ipv4,
	}
}

// NetworkStatusFromProto converts a protobuf CommonAPIGetNetworkingStatusResponse
// into a models.NetworkStatus. Wi-Fi password (field 2) is reserved in the proto
// and never parsed or returned.
func NetworkStatusFromProto(resp *combined.CommonAPIGetNetworkingStatusResponse) *models.NetworkStatus {
	if resp == nil {
		return nil
	}

	var wifiCfg *models.NetworkWifiConfig
	if cfg := resp.GetWifiConfig(); cfg != nil {
		var ssid *string
		if s := cfg.GetSsid(); s != "" {
			ssid = &s
		}
		wifiCfg = &models.NetworkWifiConfig{
			SSID:         ssid,
			SecurityType: wifiSecurityTypeName(cfg.GetSecurityType()),
		}
	}

	return &models.NetworkStatus{
		Wifi:       NetworkInterfaceFromProto(resp.GetWifi()),
		Eth:        NetworkInterfaceFromProto(resp.GetEth()),
		GSM:        NetworkInterfaceFromProto(resp.GetGsm()),
		WifiConfig: wifiCfg,
	}
}

func (c *Client) cachedDinOrVIN() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.din != "" {
		return c.din
	}
	if c.configCache != nil {
		if v, ok := c.configCache["vin"].(string); ok {
			return v
		}
	}

	return ""
}

func buildNetworkStatusRequest(din string) *combined.Message {
	return &combined.Message{
		Message: &combined.MessageEnvelope{
			DeliveryChannel: combined.DeliveryChannel_DELIVERY_CHANNEL_LOCAL_HTTPS,
			Sender: &combined.Participant{
				Id: &combined.Participant_Local{
					Local: int32(combined.LocalParticipant_LOCAL_PARTICIPANT_INSTALLER),
				},
			},
			Recipient: &combined.Participant{
				Id: &combined.Participant_Din{
					Din: din,
				},
			},
			Payload: &combined.MessageEnvelope_Common{
				Common: &combined.CommonMessages{
					Message: &combined.CommonMessages_GetNetworkingStatusRequest{
						GetNetworkingStatusRequest: &combined.CommonAPIGetNetworkingStatusRequest{},
					},
				},
			},
		},
		Tail: &combined.Tail{Value: 1},
	}
}

func (c *Client) sendNetworkStatusV1r(ctx context.Context) (*combined.MessageEnvelope, error) {
	transport := c.v1rReadTransport()
	if transport == nil {
		return nil, models.ErrUnsupported
	}

	din := c.cachedDinOrVIN()
	if din == "" {
		din = signedDin(ctx, transport)
	}
	if din == "" {
		return nil, ErrNoDin
	}

	pb := buildNetworkStatusRequest(din)
	envBytes, err := proto.Marshal(pb.GetMessage())
	if err != nil {
		return nil, fmt.Errorf("marshal network status request: %w", err)
	}

	respBytes, err := transport.PostV1r(ctx, envBytes, din)
	if c.isPrimaryLANTransport(transport) {
		c.recordLANResult(ctx, err)
	}
	if err != nil {
		if !c.IsLANFailed() && errors.Is(err, models.ErrRequestFault) {
			logger.Load(ctx).ErrorContext(
				ctx,
				"Network status: the gateway refused this request over v1r "+
					"(a Powerwall 2 does not answer it over v1r; use Gateway Wi-Fi TEDAPI there)",
			)
		}

		return nil, err
	}

	var envelope combined.MessageEnvelope
	if unmarshalErr := proto.Unmarshal(respBytes, &envelope); unmarshalErr != nil {
		return nil, fmt.Errorf("unmarshal network status envelope: %w", unmarshalErr)
	}

	return &envelope, nil
}

func (c *Client) sendNetworkStatusWiFi(ctx context.Context) (*combined.MessageEnvelope, error) {
	pb := buildNetworkStatusRequest(c.cachedDinOrVIN())
	wireBytes, err := proto.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal network status message: %w", err)
	}

	respBytes, err := c.PostTEDAPI(ctx, wireBytes)
	if err != nil {
		return nil, err
	}

	var msg combined.Message
	if unmarshalErr := proto.Unmarshal(respBytes, &msg); unmarshalErr != nil {
		return nil, fmt.Errorf("unmarshal network status message: %w", unmarshalErr)
	}

	return msg.GetMessage(), nil
}

// GetNetworkStatus fetches and caches the gateway's networking status (Wi-Fi,
// Ethernet, cellular) across the active TEDAPI or v1r transport.
// Deliberately avoids logging the raw response bytes or parsed message, because
// the gateway wire response carries Wi-Fi credentials.
func (c *Client) GetNetworkStatus(ctx context.Context, force, details bool) (*models.NetworkStatus, error) {
	if !force && c.cache != nil {
		if val, found, _ := c.cache.Get(networkStatusCacheKey); found {
			if cached, ok := val.(*models.NetworkStatus); ok && cached != nil {
				return cached.Clone(details), nil
			}
		}
	}

	c.mu.Lock()
	hasV1r := c.v1r != nil
	c.mu.Unlock()

	var (
		envelope *combined.MessageEnvelope
		err      error
	)
	if hasV1r {
		envelope, err = c.sendNetworkStatusV1r(ctx)
	} else {
		envelope, err = c.sendNetworkStatusWiFi(ctx)
	}
	if err != nil {
		return nil, err
	}

	status, err := parseNetworkStatusEnvelope(ctx, envelope)
	if err != nil {
		return nil, err
	}

	if c.cache != nil {
		c.cache.Set(networkStatusCacheKey, status)
	}

	return status.Clone(details), nil
}

func parseNetworkStatusEnvelope(
	ctx context.Context,
	envelope *combined.MessageEnvelope,
) (*models.NetworkStatus, error) {
	if envelope == nil || envelope.GetCommon() == nil {
		logger.Load(ctx).ErrorContext(ctx, "Network status: unexpected response from gateway (no common payload)")

		return nil, fmt.Errorf("%w: network status missing common payload", models.ErrUnexpectedResponse)
	}

	common := envelope.GetCommon()
	if resp := common.GetGetNetworkingStatusResponse(); resp != nil {
		return NetworkStatusFromProto(resp), nil
	}
	if errResp := common.GetErrorResponse(); errResp != nil {
		st := errResp.GetStatus()
		logger.Load(ctx).ErrorContext(
			ctx,
			"Network status: gateway returned error",
			"code", st.GetCode(),
			"message", st.GetMessage(),
		)

		return nil, fmt.Errorf("%w: gateway error %d: %s", models.ErrUnexpectedResponse, st.GetCode(), st.GetMessage())
	}

	logger.Load(ctx).ErrorContext(ctx, "Network status: unexpected response from gateway")

	return nil, fmt.Errorf("%w: unexpected network status response", models.ErrUnexpectedResponse)
}
