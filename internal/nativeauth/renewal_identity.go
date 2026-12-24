package nativeauth

import "encoding/json"

// desktopRenewalClient is the public client descriptor sent on desktop login
// and get-nim-token. Its values are fixed by the reviewed official release;
// deployments and callers cannot supply or override them.
type desktopRenewalClient struct {
	Kind    string `json:"kind"`
	Version string `json:"version"`
	V1      string `json:"v1"`
	V2      string `json:"v2"`
}

// reviewedDesktopClient returns the verified official 2.8.5 Windows desktop
// identity. V1 is SHA-256 of wangshangliao_win_online.exe (process.execPath);
// V2 is SHA-256 of resources/app.asar.
func reviewedDesktopClient() desktopRenewalClient {
	return desktopRenewalClient{
		Kind:    "CLIENT_KIND_DESKTOP_WIN",
		Version: DesktopProtocolVersion,
		V1:      "c724fc33ba4fd4ac4ab392a2c2b4fb8e8cb9df337b1217ea6aa3b7b464213508",
		V2:      "0a4382998ee2681f6b63cf0f1a0f22cb15ac858e8bc29a5e5a65c45f28cc7d34",
	}
}

func reviewedRenewal() desktopRenewalClient { return reviewedDesktopClient() }

func (profile desktopRenewalClient) available() bool {
	return profile == reviewedDesktopClient() && profile.Version == DesktopProtocolVersion
}

// DesktopRenewalAvailable reports whether a verified desktop renewal profile exists.
func DesktopRenewalAvailable() bool { return reviewedDesktopClient().available() }

func desktopClientProfileAvailable(platform string) bool {
	return platform == "" || platform == "windows"
}

func (c *Client) desktopRenewalParams() (map[string]any, error) {
	d, profile := c.config, c.renewal
	if !supportedProtocol(d.ProtocolVersion) || !desktopClientProfileAvailable(d.DesktopPlatform) || !profile.available() {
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
