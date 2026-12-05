package models

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
)

// NetworkIPv4Config holds IPv4 configuration reported for a gateway network interface.
type NetworkIPv4Config struct {
	Address     *string  `json:"address"`
	SubnetMask  *string  `json:"subnet_mask"`
	Gateway     *string  `json:"gateway"`
	DNS         []string `json:"dns"`
	DHCPEnabled bool     `json:"dhcp_enabled"`
}

// clone returns a deep copy of the IPv4 configuration, preserving a non-nil DNS slice.
func (c *NetworkIPv4Config) clone() *NetworkIPv4Config {
	if c == nil {
		return nil
	}

	dns := make([]string, len(c.DNS))
	copy(dns, c.DNS)

	return &NetworkIPv4Config{
		Address:     cloneStringPtr(c.Address),
		SubnetMask:  cloneStringPtr(c.SubnetMask),
		Gateway:     cloneStringPtr(c.Gateway),
		DNS:         dns,
		DHCPEnabled: c.DHCPEnabled,
	}
}

// NetworkWifiConfig holds configured Wi-Fi SSID and security type (never the password).
type NetworkWifiConfig struct {
	SSID         *string `json:"ssid"`
	SecurityType string  `json:"security_type"`
}

// clone returns a deep copy of the Wi-Fi config.
func (w *NetworkWifiConfig) clone() *NetworkWifiConfig {
	if w == nil {
		return nil
	}

	return &NetworkWifiConfig{
		SSID:         cloneStringPtr(w.SSID),
		SecurityType: w.SecurityType,
	}
}

// NetworkInterfaceStatus holds status for one gateway network interface.
// Identifying fields (MACAddress, IPv4) are excluded from String and LogValue
// so they do not appear in logs.
type NetworkInterfaceStatus struct {
	SignalStrengthPercent *uint32            `json:"signal_strength_percent"`
	RSSI                  *int32             `json:"rssi"`
	SNR                   *int32             `json:"snr"`
	MACAddress            *string            `json:"mac_address,omitempty"`
	IPv4                  *NetworkIPv4Config `json:"ipv4,omitempty"`
	DeviceState           string             `json:"device_state"`
	DeviceStateReason     string             `json:"device_state_reason"`
	Enabled               bool               `json:"enabled"`
	ActiveRoute           bool               `json:"active_route"`
	ConnectedPhysical     bool               `json:"connected_physical"`
	ConnectedInternet     bool               `json:"connected_internet"`
	ConnectedTesla        bool               `json:"connected_tesla"`
}

// String implements fmt.Stringer without exposing identifying fields (MACAddress, IPv4).
func (n *NetworkInterfaceStatus) String() string {
	if n == nil {
		return "<nil>"
	}

	return fmt.Sprintf(
		"NetworkInterfaceStatus{enabled:%t active_route:%t physical:%t internet:%t tesla:%t state:%s reason:%s}",
		n.Enabled,
		n.ActiveRoute,
		n.ConnectedPhysical,
		n.ConnectedInternet,
		n.ConnectedTesla,
		n.DeviceState,
		n.DeviceStateReason,
	)
}

// LogValue implements slog.LogValuer without exposing identifying fields (MACAddress, IPv4).
func (n *NetworkInterfaceStatus) LogValue() slog.Value {
	if n == nil {
		return slog.AnyValue(nil)
	}

	return slog.GroupValue(
		slog.Bool("enabled", n.Enabled),
		slog.Bool("active_route", n.ActiveRoute),
		slog.Bool("connected_physical", n.ConnectedPhysical),
		slog.Bool("connected_internet", n.ConnectedInternet),
		slog.Bool("connected_tesla", n.ConnectedTesla),
		slog.String("device_state", n.DeviceState),
		slog.String("device_state_reason", n.DeviceStateReason),
	)
}

// clone returns a deep copy of the interface status, omitting MACAddress and IPv4
// when details is false.
func (n *NetworkInterfaceStatus) clone(details bool) *NetworkInterfaceStatus {
	if n == nil {
		return nil
	}

	out := &NetworkInterfaceStatus{
		SignalStrengthPercent: cloneUint32Ptr(n.SignalStrengthPercent),
		RSSI:                  cloneInt32Ptr(n.RSSI),
		SNR:                   cloneInt32Ptr(n.SNR),
		DeviceState:           n.DeviceState,
		DeviceStateReason:     n.DeviceStateReason,
		Enabled:               n.Enabled,
		ActiveRoute:           n.ActiveRoute,
		ConnectedPhysical:     n.ConnectedPhysical,
		ConnectedInternet:     n.ConnectedInternet,
		ConnectedTesla:        n.ConnectedTesla,
	}
	if details {
		out.MACAddress = cloneStringPtr(n.MACAddress)
		out.IPv4 = n.IPv4.clone()
	}

	return out
}

// NetworkStatus holds gateway networking status across Wi-Fi, Ethernet, and cellular.
// Identifying fields (MACAddress, IPv4, WifiConfig.SSID) are excluded from String
// and LogValue so they do not appear in logs.
type NetworkStatus struct {
	Wifi           *NetworkInterfaceStatus `json:"wifi"`
	Eth            *NetworkInterfaceStatus `json:"eth"`
	GSM            *NetworkInterfaceStatus `json:"gsm"`
	WifiConfig     *NetworkWifiConfig      `json:"wifi_config,omitempty"`
	includeDetails bool
}

// Interfaces returns the names of the interfaces the gateway reported, in order.
func (s *NetworkStatus) Interfaces() []string {
	if s == nil {
		return nil
	}

	var out []string
	if s.Wifi != nil {
		out = append(out, "wifi")
	}
	if s.Eth != nil {
		out = append(out, "eth")
	}
	if s.GSM != nil {
		out = append(out, "gsm")
	}

	return out
}

// Clone returns a deep copy of NetworkStatus. When details is false, identifying
// fields (MACAddress, IPv4, WifiConfig) are stripped.
func (s *NetworkStatus) Clone(details bool) *NetworkStatus {
	if s == nil {
		return nil
	}

	out := &NetworkStatus{
		Wifi:           s.Wifi.clone(details),
		Eth:            s.Eth.clone(details),
		GSM:            s.GSM.clone(details),
		includeDetails: details,
	}
	if details {
		out.WifiConfig = s.WifiConfig.clone()
	}

	return out
}

// String implements fmt.Stringer without exposing identifying fields.
func (s *NetworkStatus) String() string {
	if s == nil {
		return "<nil>"
	}

	return fmt.Sprintf("NetworkStatus{wifi:%s eth:%s gsm:%s}", s.Wifi, s.Eth, s.GSM)
}

// LogValue implements slog.LogValuer without exposing identifying fields.
func (s *NetworkStatus) LogValue() slog.Value {
	if s == nil {
		return slog.AnyValue(nil)
	}

	return slog.GroupValue(
		slog.Any("wifi", s.Wifi.LogValue()),
		slog.Any("eth", s.Eth.LogValue()),
		slog.Any("gsm", s.GSM.LogValue()),
	)
}

type networkInterfaceJSON struct {
	SignalStrengthPercent *uint32 `json:"signal_strength_percent"`
	RSSI                  *int32  `json:"rssi"`
	SNR                   *int32  `json:"snr"`
	DeviceState           string  `json:"device_state"`
	DeviceStateReason     string  `json:"device_state_reason"`
	Enabled               bool    `json:"enabled"`
	ActiveRoute           bool    `json:"active_route"`
	ConnectedPhysical     bool    `json:"connected_physical"`
	ConnectedInternet     bool    `json:"connected_internet"`
	ConnectedTesla        bool    `json:"connected_tesla"`
}

type networkInterfaceDetailedJSON struct {
	SignalStrengthPercent *uint32            `json:"signal_strength_percent"`
	RSSI                  *int32             `json:"rssi"`
	SNR                   *int32             `json:"snr"`
	MACAddress            *string            `json:"mac_address"`
	IPv4                  *NetworkIPv4Config `json:"ipv4"`
	DeviceState           string             `json:"device_state"`
	DeviceStateReason     string             `json:"device_state_reason"`
	Enabled               bool               `json:"enabled"`
	ActiveRoute           bool               `json:"active_route"`
	ConnectedPhysical     bool               `json:"connected_physical"`
	ConnectedInternet     bool               `json:"connected_internet"`
	ConnectedTesla        bool               `json:"connected_tesla"`
}

type networkStatusJSON struct {
	Wifi *networkInterfaceJSON `json:"wifi"`
	Eth  *networkInterfaceJSON `json:"eth"`
	GSM  *networkInterfaceJSON `json:"gsm"`
}

type networkStatusDetailedJSON struct {
	Wifi       *networkInterfaceDetailedJSON `json:"wifi"`
	Eth        *networkInterfaceDetailedJSON `json:"eth"`
	GSM        *networkInterfaceDetailedJSON `json:"gsm"`
	WifiConfig *NetworkWifiConfig            `json:"wifi_config"`
}

func toInterfaceJSON(n *NetworkInterfaceStatus) *networkInterfaceJSON {
	if n == nil {
		return nil
	}

	return &networkInterfaceJSON{
		SignalStrengthPercent: n.SignalStrengthPercent,
		RSSI:                  n.RSSI,
		SNR:                   n.SNR,
		DeviceState:           n.DeviceState,
		DeviceStateReason:     n.DeviceStateReason,
		Enabled:               n.Enabled,
		ActiveRoute:           n.ActiveRoute,
		ConnectedPhysical:     n.ConnectedPhysical,
		ConnectedInternet:     n.ConnectedInternet,
		ConnectedTesla:        n.ConnectedTesla,
	}
}

func toInterfaceDetailedJSON(n *NetworkInterfaceStatus) *networkInterfaceDetailedJSON {
	if n == nil {
		return nil
	}

	var ipv4 *NetworkIPv4Config
	if n.IPv4 != nil {
		ipv4 = n.IPv4.clone()
		if ipv4.DNS == nil {
			ipv4.DNS = []string{}
		}
	}

	return &networkInterfaceDetailedJSON{
		SignalStrengthPercent: n.SignalStrengthPercent,
		RSSI:                  n.RSSI,
		SNR:                   n.SNR,
		MACAddress:            n.MACAddress,
		IPv4:                  ipv4,
		DeviceState:           n.DeviceState,
		DeviceStateReason:     n.DeviceStateReason,
		Enabled:               n.Enabled,
		ActiveRoute:           n.ActiveRoute,
		ConnectedPhysical:     n.ConnectedPhysical,
		ConnectedInternet:     n.ConnectedInternet,
		ConnectedTesla:        n.ConnectedTesla,
	}
}

// MarshalJSON serializes NetworkStatus matching upstream pypowerwall's shape.
// When details were requested (via Clone(true) or explicit detailed mode),
// mac_address, ipv4, and wifi_config are emitted even when null.
func (s *NetworkStatus) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	if s.includeDetails {
		return json.Marshal(networkStatusDetailedJSON{
			Wifi:       toInterfaceDetailedJSON(s.Wifi),
			Eth:        toInterfaceDetailedJSON(s.Eth),
			GSM:        toInterfaceDetailedJSON(s.GSM),
			WifiConfig: s.WifiConfig,
		})
	}

	return json.Marshal(networkStatusJSON{
		Wifi: toInterfaceJSON(s.Wifi),
		Eth:  toInterfaceJSON(s.Eth),
		GSM:  toInterfaceJSON(s.GSM),
	})
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p

	return &v
}

func cloneUint32Ptr(p *uint32) *uint32 {
	if p == nil {
		return nil
	}
	v := *p

	return &v
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p

	return &v
}

// InterfaceOrder returns the canonical interface key order.
func InterfaceOrder() []string {
	return slices.Clone([]string{"wifi", "eth", "gsm"})
}
