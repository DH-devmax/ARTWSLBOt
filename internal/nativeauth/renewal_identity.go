package nativeauth

import "encoding/json"

// No current macOS renewal profile has been verified. The zero value blocks
// both renewal and dependent requests; deployments cannot supply this field.
type desktopRenewalClient struct {
	Kind    string `json:"kind"`
	Version string `json:"version"`
	V1      string `json:"v1"`
	V2      string `json:"v2"`
}

func reviewedRenewal() desktopRenewalClient { return desktopRenewalClient{} }

func (profile desktopRenewalClient) available() bool {
	return profile.Version == DesktopProtocolVersion && profile.Kind == "CLIENT_KIND_DESKTOP_MAC_ARM64" &&
		profile.V1 != "" && profile.V2 != ""
}

func DesktopRenewalAvailable() bool { return reviewedRenewal().available() }

func (c *Client) desktopRenewalParams() (map[string]any, error) {
	d, profile := c.config, c.renewal
	if !supportedProtocol(d.ProtocolVersion) || d.DesktopPlatform != "macos" || !profile.available() {
		return nil, rejection("native_client_profile_unavailable")
	}
	return map[string]any{"nimDeviceId": d.DeviceID, "client": profile}, nil
}

func decodeRenewedCallback(result map[string]json.RawMessage) (string, error) {
	token, mode, err := decodeIMToken(result)
	if err != nil {
		return "", err
	}
	if _, present := result["kind"]; present && mode != 2 {
		return "", rejection("native_nim_token_invalid")
	}
	return token, nil
}
