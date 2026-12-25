package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"testing"

	"wangshangliao/internal/nativeauth"
	"wangshangliao/internal/security"
)

func TestPostgresDesktopImportBaseline(t *testing.T) {
	db := integrationDB(t)
	ctx := context.Background()
	password := "synthetic-baseline-password"
	hash, _ := security.Password(password)
	if _, err := db.Platform.Exec(ctx, `INSERT INTO users(username,password_hash,role) VALUES('baseline-admin',$1,'superadmin')`, hash); err != nil {
		t.Fatal(err)
	}
	vault, _ := security.NewVault(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{24}, 32)))
	s := newCaptchaTestServer(db, vault, "http://127.0.0.1:5173", false)
	defer s.Native.Close()
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	admin := testClient{client: &http.Client{Jar: jar}, base: server.URL}
	expect(t, admin, "POST", "/auth/login", map[string]string{"username": "baseline-admin", "password": password}, 200)
	const path = "/native-deployment"
	status := func(protocol string, migration bool, rev int) {
		t.Helper()
		raw := expect(t, admin, "GET", path, nil, 200)
		var state struct {
			Protocol         string `json:"protocol_version"`
			Target           string `json:"import_protocol"`
			Renewal          string `json:"renewal_version"`
			RenewalAvailable *bool  `json:"renewal_available"`
			Version          int    `json:"version"`
			Configured       bool   `json:"configured"`
			Migration        bool   `json:"migration_required"`
		}
		if json.Unmarshal(raw, &state) != nil || state.Protocol != protocol || state.Target != "2.8.5" || state.Migration != migration || state.Version != rev || state.Configured != (rev > 0 && !migration) || bytes.Contains(raw, []byte("signing_seed")) {
			t.Fatal("incorrect desktop deployment status")
		}
		if state.Renewal != "" || state.Configured && (state.RenewalAvailable == nil || !*state.RenewalAvailable) {
			t.Fatal("current verified renewal profile not advertised")
		}
	}
	status("", false, 0)
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	d := nativeauth.Deployment{Origin: "https://old.invalid/", Metadata: make([]uint64, 14), SigningSeed: key, BodyKey: key, ServerKey: key, CaptchaID: "synthetic-captcha", DeviceID: "synthetic-device", ProtocolVersion: "2.8.3", DesktopPlatform: "macos"}
	put := func(rev int, preserve bool, want int, wantCode string) {
		t.Helper()
		raw, _ := json.Marshal(d)
		got, body, code := admin.request("PUT", path, map[string]any{"version": rev, "configuration": string(raw), "preserve_if_unchanged": preserve})
		if got != want || wantCode != "" && code != wantCode || want == 200 && bytes.Contains(body, []byte(`"unchanged":true`)) {
			t.Fatalf("unexpected import: status=%d code=%s", got, code)
		}
	}
	put(0, true, 400, "native_desktop_required")
	status("", false, 0)
	raw, _ := json.Marshal(d)
	sealed, _ := vault.Seal("native-deployment:v1", raw)
	if _, err := db.Platform.Exec(ctx, `INSERT INTO native_deployment(singleton,sealed,version) VALUES(true,$1,2)`, sealed); err != nil {
		t.Fatal(err)
	}
	id := field(t, expect(t, admin, "POST", "/accounts", map[string]string{"name": "baseline-robot"}, 201), "id")
	if _, err := db.Platform.Exec(ctx, `UPDATE accounts SET credential_sealed='\x0102',auth_state='authenticated',connection_enabled=true WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	status("", true, 2)
	expect(t, admin, "POST", "/accounts/"+id+"/native-auth", map[string]int{"version": 1}, 409)
	expect(t, admin, "POST", "/native-deployment/check", map[string]int{"version": 2}, 409)
	d.Origin = "https://old.invalid"
	d.Headers = map[string]string{}
	put(2, true, 400, "native_desktop_required")
	put(2, false, 400, "native_desktop_required")
	d.ProtocolVersion = "2.8.5"
	put(1, true, 409, "version_conflict")
	put(2, true, 400, "native_desktop_version_only")
	put(2, false, 400, "native_desktop_version_only")
	var ok bool
	if err := db.Platform.QueryRow(ctx, `SELECT a.auth_state='authenticated' AND a.connection_enabled AND a.epoch=1 AND a.version=1 AND d.sealed=$2 AND d.version=2
		AND NOT EXISTS(SELECT 1 FROM audit_events WHERE action='native_deployment_updated') FROM accounts a CROSS JOIN native_deployment d WHERE a.id=$1`, id, sealed).Scan(&ok); err != nil || !ok {
		t.Fatal("rejected import changed stored state", err)
	}
	d.Origin = "https://new.invalid"
	put(2, true, 200, "")
	d.ProtocolVersion = "2.8.3"
	put(3, true, 400, "native_desktop_required")
	status("2.8.5", false, 3)
	if err := db.Platform.QueryRow(ctx, `SELECT auth_state='reauth_required' AND epoch=2 AND version=2 AND credential_sealed='\x0102' AND
		(SELECT count(*) FROM audit_events WHERE action='native_deployment_updated')=1 FROM accounts WHERE id=$1`, id).Scan(&ok); err != nil || !ok {
		t.Fatal("expected one fenced replacement", err)
	}
	broken, _ := vault.Seal("native-deployment:v1", []byte(`{"protocol_version":"2.8.3"}`))
	if _, err := db.Platform.Exec(ctx, `UPDATE native_deployment SET sealed=$1 WHERE singleton`, broken); err != nil {
		t.Fatal(err)
	}
	d.ProtocolVersion = nativeauth.DesktopImportVersion
	put(3, false, 503, "native_deployment_invalid")
	if err := db.Platform.QueryRow(ctx, `SELECT sealed=$1 AND version=3 FROM native_deployment WHERE singleton`, broken).Scan(&ok); err != nil || !ok {
		t.Fatal("failed baseline validation overwrote the previous deployment", err)
	}
}

func TestPostgresDesktopOnlyTransition(t *testing.T) {
	db := integrationDB(t)
	ctx := context.Background()
	password := "synthetic-desktop-policy-password"
	hash, _ := security.Password(password)
	if _, err := db.Platform.Exec(ctx, `INSERT INTO users(username,password_hash,role)
        VALUES('desktop-policy-admin',$1,'superadmin')`, hash); err != nil {
		t.Fatal(err)
	}
	vault, _ := security.NewVault(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{23}, 32)))
	s := newCaptchaTestServer(db, vault, "http://127.0.0.1:5173", false)
	defer s.Native.Close()
	s.Native.Factory = func(nativeauth.Deployment) (nativeauth.AuthClient, error) {
		t.Fatal("legacy profile reached a native authentication factory")
		return nil, nil
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	admin := testClient{client: &http.Client{Jar: jar}, base: server.URL}
	expect(t, admin, "POST", "/auth/login", map[string]string{"username": "desktop-policy-admin", "password": password}, 200)
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	d := nativeauth.Deployment{Origin: "https://example.invalid", Metadata: make([]uint64, 14),
		SigningSeed: key, BodyKey: key, ServerKey: key, CaptchaID: "synthetic-captcha",
		DeviceID: "synthetic-device", ProtocolVersion: "3.7.4"}
	raw, _ := json.Marshal(d)
	sealed, _ := vault.Seal("native-deployment:v1", raw)
	if _, err := db.Platform.Exec(ctx, `INSERT INTO native_deployment(singleton,sealed,version) VALUES(true,$1,7)`, sealed); err != nil {
		t.Fatal(err)
	}
	view := expect(t, admin, "GET", "/native-deployment", nil, 200)
	if !bytes.Contains(view, []byte(`"migration_required":true`)) ||
		!bytes.Contains(view, []byte(`"configured":false`)) || !bytes.Contains(view, []byte(`"version":7`)) ||
		bytes.Contains(view, []byte("signing_seed")) || bytes.Contains(view, []byte(d.DeviceID)) {
		t.Fatal("legacy configuration did not expose a safe desktop migration state")
	}
	id := field(t, expect(t, admin, "POST", "/accounts", map[string]string{"name": "desktop-transition"}, 201), "id")
	expect(t, admin, "POST", "/accounts/"+id+"/native-auth", map[string]int{"version": 1}, 409)
	expect(t, admin, "POST", "/native-signup", map[string]any{"account_id": id, "version": 1}, 409)
	for _, protocol := range []string{"", "2.8.3", "2.8.4", "2.8.6", "3.7.1", "3.7.3", "3.7.4"} {
		d.ProtocolVersion = protocol
		rejected, _ := json.Marshal(d)
		status, _, code := admin.request("PUT", "/native-deployment", map[string]any{"version": 7, "configuration": string(rejected)})
		if status != 400 || code != "native_desktop_required" {
			t.Fatal("mobile profile import was not explicitly rejected", status, code)
		}
	}
	if _, err := db.Platform.Exec(ctx, `UPDATE accounts SET credential_sealed='\x0102',auth_state='authenticated' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	d.ProtocolVersion = nativeauth.DesktopImportVersion
	d.DeviceID = "synthetic-current-desktop"
	desktop, _ := json.Marshal(d)
	expect(t, admin, "PUT", "/native-deployment", map[string]any{"version": 7, "configuration": string(desktop)}, 200)
	view = expect(t, admin, "GET", "/native-deployment", nil, 200)
	if !bytes.Contains(view, []byte(`"configured":true`)) ||
		!bytes.Contains(view, []byte(`"login_adapter":"desktop"`)) || bytes.Contains(view, []byte(`"migration_required":true`)) {
		t.Fatal("desktop configuration was not usable after explicit import")
	}
	var preserved bool
	if err := db.Platform.QueryRow(ctx, `SELECT auth_state='reauth_required' AND epoch=2 AND version=2
        AND credential_sealed='\x0102' FROM accounts WHERE id=$1`, id).Scan(&preserved); err != nil || !preserved {
		t.Fatal("profile replacement relabeled a mobile session or erased the account")
	}
	if _, err := db.Platform.Exec(ctx, `UPDATE accounts SET auth_state='authenticated',connection_enabled=true WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Platform.Exec(ctx, `INSERT INTO account_receivers(account_id,enabled) VALUES($1,true)`, id); err != nil {
		t.Fatal(err)
	}
	same := map[string]any{"version": 8, "configuration": "  " + string(desktop), "preserve_if_unchanged": true}
	view = expect(t, admin, "PUT", "/native-deployment", same, 200)
	if !bytes.Contains(view, []byte(`"unchanged":true`)) || !bytes.Contains(view, []byte(`"version":8`)) {
		t.Fatal("same normalized profile invalidated the deployment")
	}
	same["version"] = 7
	expect(t, admin, "PUT", "/native-deployment", same, 409)
	if err := db.Platform.QueryRow(ctx, `SELECT a.auth_state='authenticated' AND a.epoch=2 AND a.version=2
        AND a.connection_enabled AND r.enabled AND r.revision=1 AND a.credential_sealed='\x0102'
        FROM accounts a JOIN account_receivers r ON r.account_id=a.id WHERE a.id=$1`, id).Scan(&preserved); err != nil || !preserved {
		t.Fatal("same deployment stopped an existing connection", err)
	}
	// Reapply only this forward transition inside the isolated wsl_test fixture.
	migration, err := os.ReadFile("../database/migrations/014_desktop_only_auth.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Platform.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	if err = db.Platform.QueryRow(ctx, `SELECT a.auth_state='reauth_required' AND a.epoch=3 AND a.version=3
        AND a.credential_sealed='\x0102' AND NOT a.connection_enabled AND NOT r.enabled
        AND r.revision=2 AND r.snapshot='{}'::jsonb
        FROM accounts a JOIN account_receivers r ON r.account_id=a.id WHERE a.id=$1`, id).Scan(&preserved); err != nil || !preserved {
		t.Fatal("desktop migration did not fence saved sessions and reception")
	}
}
