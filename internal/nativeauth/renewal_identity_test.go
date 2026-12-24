package nativeauth

import (
	"encoding/json"
	"testing"
)

func syntheticRenewalProfile() desktopRenewalClient { return reviewedDesktopClient() }

func TestDesktopRenewalRequiresCurrentProfile(t *testing.T) {
	d := Deployment{ProtocolVersion: DesktopProtocolVersion, DesktopPlatform: "windows",
		DeviceID: "synthetic-existing-device",
		Headers:  map[string]string{"client": "untrusted", "x-client": "11", "x-version": "fake"}}
	c := &Client{config: d}
	c.renewal = desktopRenewalClient{}
	if _, err := c.desktopRenewalParams(); err == nil {
		t.Fatal("missing profile was inferred from the deployment")
	}
	c.renewal = syntheticRenewalProfile()
	c.renewal.Version = "2.8.4"
	if _, err := c.desktopRenewalParams(); err == nil {
		t.Fatal("obsolete renewal profile accepted")
	}
	c.renewal = syntheticRenewalProfile()
	first, err := c.desktopRenewalParams()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Device string               `json:"nimDeviceId"`
		Client desktopRenewalClient `json:"client"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Device != d.DeviceID ||
		body.Client != syntheticRenewalProfile() ||
		len(first) != 4 || first["uid"] != uint64(0) || first["loginToken"] != "" {
		t.Fatal("renewal did not serialize the verified complete artifact tuple")
	}
	first["client"] = desktopRenewalClient{Kind: "CLIENT_KIND_DESKTOP_MAC_ARM64"}
	next, err := c.desktopRenewalParams()
	if err != nil || next["client"].(desktopRenewalClient) != syntheticRenewalProfile() {
		t.Fatal("one request mutated the pinned profile for another request")
	}
	for _, platform := range []string{"android", "macos", "MACOS", "unknown"} {
		c.config.DesktopPlatform = platform
		if _, err := c.desktopRenewalParams(); err == nil {
			t.Fatal("unverified platform acquired the desktop profile", platform)
		}
	}
	for _, platform := range []string{"", "windows"} {
		c.config.DesktopPlatform = platform
		if _, err := c.desktopRenewalParams(); err != nil {
			t.Fatal("verified Windows profile rejected", platform, err)
		}
	}
	c.config.DesktopPlatform = "windows"
	for _, version := range []string{"", "2.8.3", "2.8.4", MobileProtocolVersion, "unknown"} {
		c.config.ProtocolVersion = version
		if _, err := c.desktopRenewalParams(); err == nil {
			t.Fatal("an unreviewed saved codec acquired renewal compatibility", version)
		}
	}
}

func TestDesktopRenewalCallbackContract(t *testing.T) {
	for _, kind := range []string{"", `"NIM_LOGIN_KIND_CALLBACK"`} {
		result := map[string]json.RawMessage{"nimToken": json.RawMessage(`"synthetic-new-token"`)}
		if kind != "" {
			result["kind"] = json.RawMessage(kind)
		}
		token, err := decodeRenewedCallback(result)
		if err != nil || token != "synthetic-new-token" {
			t.Fatal("reviewed callback response was rejected")
		}
		if _, exists := result["kind"]; exists != (kind != "") {
			t.Fatal("decoding mutated the provider response")
		}
	}
	for _, kind := range []string{`"NIM_LOGIN_KIND_STATIC"`, `"NIM_LOGIN_KIND_DYNC"`,
		`"NIM_LOGIN_KIND_DYNAMIC"`, `"NIM_LOGIN_KIND_THIRD"`, `null`, `2`, `""`, `"unknown"`} {
		if _, err := decodeRenewedCallback(map[string]json.RawMessage{
			"nimToken": json.RawMessage(`"synthetic-new-token"`), "kind": json.RawMessage(kind),
		}); err == nil {
			t.Fatal("a conflicting or unverified callback kind was accepted", kind)
		}
	}
	for _, token := range []string{`""`, `null`, `42`, `"has whitespace"`} {
		if _, err := decodeRenewedCallback(map[string]json.RawMessage{"nimToken": json.RawMessage(token)}); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
}
