package nativeauth

import (
	"encoding/json"
	"testing"
)

func syntheticRenewalProfile() desktopRenewalClient {
	profile, _ := reviewedDesktopClient("windows")
	return profile
}

func syntheticMacRenewalProfile() desktopRenewalClient {
	profile, _ := reviewedDesktopClient("macos")
	return profile
}

func TestDesktopRenewalRequiresCurrentProfile(t *testing.T) {
	for _, test := range []struct {
		platform string
		profile  desktopRenewalClient
	}{
		{"windows", syntheticRenewalProfile()},
		{"macos", syntheticMacRenewalProfile()},
	} {
		t.Run(test.platform, func(t *testing.T) {
			d := Deployment{ProtocolVersion: DesktopProtocolVersion, DesktopPlatform: test.platform,
				DeviceID: "synthetic-existing-device",
				Headers:  map[string]string{"client": "untrusted", "x-client": "11", "x-version": "fake"}}
			c := &Client{config: d}
			if _, err := c.desktopRenewalParams(); err == nil {
				t.Fatal("missing profile was inferred from the deployment")
			}
			c.renewal = test.profile
			c.renewal.Version = "2.8.4"
			if _, err := c.desktopRenewalParams(); err == nil {
				t.Fatal("obsolete renewal profile accepted")
			}
			c.renewal = test.profile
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
				body.Client != test.profile ||
				len(first) != 4 || first["uid"] != uint64(0) || first["loginToken"] != "" {
				t.Fatal("renewal did not serialize the verified complete artifact tuple")
			}
			first["client"] = desktopRenewalClient{Kind: "CLIENT_KIND_DESKTOP_WIN"}
			next, err := c.desktopRenewalParams()
			if err != nil || next["client"].(desktopRenewalClient) != test.profile {
				t.Fatal("one request mutated the pinned profile for another request")
			}
			other := test.profile
			if test.platform == "windows" {
				other = syntheticMacRenewalProfile()
			} else {
				other = syntheticRenewalProfile()
			}
			c.renewal = other
			if _, err := c.desktopRenewalParams(); err == nil {
				t.Fatal("cross-platform profile accepted")
			}
		})
	}
	for _, platform := range []string{"android", "MACOS", "unknown"} {
		c := &Client{config: Deployment{ProtocolVersion: DesktopProtocolVersion, DesktopPlatform: platform, DeviceID: "x"}, renewal: syntheticRenewalProfile()}
		if _, err := c.desktopRenewalParams(); err == nil {
			t.Fatal("unverified platform acquired the desktop profile", platform)
		}
	}
	for _, version := range []string{"", "2.8.3", "2.8.4", MobileProtocolVersion, "unknown"} {
		c := &Client{config: Deployment{ProtocolVersion: version, DesktopPlatform: "windows", DeviceID: "x"}, renewal: syntheticRenewalProfile()}
		if _, err := c.desktopRenewalParams(); err == nil {
			t.Fatal("an unreviewed saved codec acquired renewal compatibility", version)
		}
	}
}

func TestDesktopRenewalAvailabilityIsPlatformSpecific(t *testing.T) {
	for _, platform := range []string{"", "windows", "macos"} {
		if !DesktopRenewalAvailable(platform) {
			t.Fatal("verified desktop platform reported unavailable", platform)
		}
	}
	for _, platform := range []string{"android", "ios", "MACOS", "unknown"} {
		if DesktopRenewalAvailable(platform) {
			t.Fatal("unverified platform reported available", platform)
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
