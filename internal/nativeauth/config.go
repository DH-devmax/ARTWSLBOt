// SPDX-License-Identifier: AGPL-3.0-or-later
package nativeauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"wangshangliao/internal/nativewire"
)

type Deployment struct {
	Origin          string            `json:"origin"`
	Headers         map[string]string `json:"headers"`
	Metadata        []uint64          `json:"metadata"`
	SigningSeed     string            `json:"signing_seed"`
	BodyKey         string            `json:"body_key"`
	MessageKey      string            `json:"message_key"`
	ServerKey       string            `json:"server_key"`
	CaptchaID       string            `json:"captcha_id"`
	AppKey          string            `json:"app_key"`
	DeviceID        string            `json:"device_id"`
	ProtocolVersion string            `json:"protocol_version"`
	DesktopPlatform string            `json:"desktop_platform,omitempty"`
	AppVersion      int               `json:"app_version,omitempty"`
	AppHash         string            `json:"app_hash,omitempty"`
}

func ParseDeployment(data []byte) (Deployment, error) {
	return parseDeployment(data, false)
}

func ParseMobileDeployment(data []byte) (Deployment, error) {
	if !MobileProfileAvailable {
		return Deployment{}, rejection("native_mobile_profile_unavailable")
	}
	return parseDeployment(data, true)
}

func parseDeployment(data []byte, mobile bool) (Deployment, error) {
	d, err := decodeDeployment(data, mobile)
	if err != nil {
		return Deployment{}, err
	}
	return validateDeployment(d, mobile)
}

func decodeDeployment(data []byte, mobile bool) (Deployment, error) {
	var d Deployment
	if len(data) == 0 || len(data) > 60000 {
		return d, errors.New("native_deployment_invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&d)
	var extra any
	if err != nil || decoder.Decode(&extra) != io.EOF {
		return Deployment{}, errors.New("native_deployment_invalid")
	}
	if !mobile {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil {
			return Deployment{}, errors.New("native_deployment_invalid")
		}
		for name := range fields {
			if strings.EqualFold(name, "app_version") || strings.EqualFold(name, "app_hash") {
				return Deployment{}, errors.New("native_desktop_required")
			}
		}
	}
	return d, nil
}

func validateDeploymentMode(d Deployment, mobile bool) error {
	if mobile {
		if d.ProtocolVersion != MobileProtocolVersion {
			return rejection("native_mobile_required")
		}
		if d.DesktopPlatform != "" || d.AppVersion != 337 || d.AppHash != android374AppHash {
			return rejection("native_deployment_invalid")
		}
		return nil
	}
	if !supportedProtocol(d.ProtocolVersion) || d.AppVersion != 0 || d.AppHash != "" {
		return rejection("native_desktop_required")
	}
	if !supportedDesktop(d.DesktopPlatform) {
		return rejection("native_deployment_invalid")
	}
	return nil
}

func validateDeployment(d Deployment, mobile bool) (Deployment, error) {
	if err := validateDeploymentMode(d, mobile); err != nil {
		return Deployment{}, err
	}
	return normalizeDeployment(d)
}

func normalizeDeployment(d Deployment) (Deployment, error) {
	u, err := url.Parse(d.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		strings.ContainsAny(d.Origin, "\r\n\\") {
		return Deployment{}, errors.New("native_deployment_invalid")
	}
	d.Origin = strings.TrimRight(d.Origin, "/")
	for _, key := range []string{d.SigningSeed, d.BodyKey, d.ServerKey} {
		if _, err := decodeKey(key); err != nil {
			return Deployment{}, errors.New("native_deployment_invalid")
		}
	}
	if d.MessageKey != "" {
		if _, err := decodeKey(d.MessageKey); err != nil {
			return Deployment{}, errors.New("native_deployment_invalid")
		}
	}
	if _, err = nativewire.Metadata(d.Metadata); err != nil || len(d.CaptchaID) == 0 ||
		len(d.CaptchaID) > 128 || len(d.DeviceID) == 0 || len(d.DeviceID) > 256 ||
		len(d.AppKey) > 256 || len(d.Headers) > 16 {
		return Deployment{}, errors.New("native_deployment_invalid")
	}
	for name, value := range d.Headers {
		if len(name) > 128 || len(value) > 1024 || strings.ContainsAny(name+value, "\r\n") {
			return Deployment{}, errors.New("native_deployment_invalid")
		}
	}
	d.Metadata = append([]uint64(nil), d.Metadata...)
	headers := make(map[string]string, len(d.Headers))
	for name, value := range d.Headers {
		headers[name] = value
	}
	d.Headers = headers
	return d, nil
}

func decodeKey(value string) ([]byte, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, errors.New("native_deployment_invalid")
	}
	return key, nil
}

// The origin is superadmin-provided, but it still cannot reach local/cloud metadata services.
func publicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "64:ff9b::/96"} {
		if netip.MustParsePrefix(prefix).Contains(address) {
			return false
		}
	}
	return true
}

func newHTTP() *http.Client {
	var fallback addressLookup
	if os.Getenv("NATIVE_DNS_OVER_HTTPS") == "true" {
		fallback = encryptedLookup
	}
	return newHTTPWithLookup(func(ctx context.Context, host string) ([]netip.Addr, error) {
		return resolveAddresses(ctx, host, func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}, fallback)
	})
}

// TransportHTTP shares the native client's checked DNS dialer and strict TLS.
// Callers must additionally restrict discovery and WebSocket URL shapes.
func TransportHTTP() *http.Client { return newHTTP() }

func newHTTPWithLookup(lookup addressLookup) *http.Client {
	transport := &http.Transport{
		Proxy: nil, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 1, MaxConnsPerHost: 1, DisableCompression: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, rejection("native_origin_rejected")
			}
			ips, err := lookup(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !publicAddress(ip) {
					return nil, rejection("native_origin_rejected")
				}
			}
			var dialer net.Dialer
			dialer.Timeout = 5 * time.Second
			// Dial only checked addresses, with IPv4 first on hosts without IPv6 routing.
			var last error
			for _, ipv4 := range []bool{true, false} {
				for _, ip := range ips {
					if ip.Unmap().Is4() != ipv4 {
						continue
					}
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					last = err
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
				}
			}
			return nil, last
		},
	}
	return &http.Client{
		Transport: transport, Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
