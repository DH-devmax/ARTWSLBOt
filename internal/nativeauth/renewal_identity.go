package nativeauth

import "encoding/json"

// desktopRenewalClient is the public client descriptor sent on desktop login
// and get-nim-token. Its values are fixed by the reviewed official releases;
// deployments and callers cannot supply or override them.
type desktopRenewalClient struct {
	Kind    string `json:"kind"`
	Version string `json:"version"`
	V1      string `json:"v1"`
	V2      string `json:"v2"`
}

// Verified official 2.8.5 desktop identities. V1 is SHA-256 of the running
// executable (process.execPath); V2 is SHA-256 of resources/app.asar.
var (
	windows285Client = desktopRenewalClient{
		Kind:    "CLIENT_KIND_DESKTOP_WIN",
		Version: DesktopProtocolVersion,
		V1:      "c724fc33ba4fd4ac4ab392a2c2b4fb8e8cb9df337b1217ea6aa3b7b464213508",
		V2:      "0a4382998ee2681f6b63cf0f1a0f22cb15ac858e8bc29a5e5a65c45f28cc7d34",
	}
	macos285Client = desktopRenewalClient{
		Kind:    "CLIENT_KIND_DESKTOP_MAC_ARM64",
		Version: DesktopProtocolVersion,
		V1:      "e63455b09d20db1ba300b363be567764a903966418a640618d90c246f4f5fd12",
		V2:      "ec23a59ce604ab1ef35f12096b3cd6bd2bc293e64c91955115269c2afae9bb35",
	}
)

// reviewedDesktopClient returns the verified official 2.8.5 identity for a
// supported desktop platform. The empty platform is the legacy Windows default.
func reviewedDesktopClient(platform string) (desktopRenewalClient, bool) {
	switch platform {
	case "", "windows":
		return windows285Client, true
	case "macos":
		return macos285Client, true
	default:
		return desktopRenewalClient{}, false
	}
}

func reviewedRenewal(platform string) (desktopRenewalClient, bool) {
	return reviewedDesktopClient(platform)
}

func (profile desktopRenewalClient) available() bool {
	return profile.Version == DesktopProtocolVersion && (profile == windows285Client || profile == macos285Client)
}

// DesktopRenewalAvailable reports whether the platform has a verified profile.
func DesktopRenewalAvailable(platform string) bool {
	_, ok := reviewedDesktopClient(platform)
	return ok
}

func (c *Client) desktopRenewalParams() (map[string]any, error) {
	d, profile := c.config, c.renewal
	expected, ok := reviewedDesktopClient(d.DesktopPlatform)
	if !supportedProtocol(d.ProtocolVersion) || !ok || !profile.available() || profile != expected {
		return nil, rejection("native_client_profile_unavailable")
	}
	uid := uint64(0)
	if len(c.fields) > 3 {
		uid = c.fields[3]
	}
	return map[string]any{
		"nimDeviceId": d.DeviceID,
		"uid":         uid,
		"loginToken":  c.jwt,
		"client":      profile,
	}, nil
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
