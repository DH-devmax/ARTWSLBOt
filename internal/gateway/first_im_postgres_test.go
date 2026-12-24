//go:build sodium && cgo

package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zeebo/xxh3"

	"wangshangliao/internal/nativeauth"
	"wangshangliao/internal/nativewire"
	"wangshangliao/internal/security"
)

func TestPostgresFirstIMCallbackClaim(t *testing.T) {
	db := receiverTestDB(t)
	ctx := t.Context()
	seed := make([]byte, 32)
	key := base64.StdEncoding.EncodeToString(seed)
	vault, err := security.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := nativewire.SigningKeypair(seed)
	clear(private)
	if err != nil {
		t.Fatal(err)
	}
	seal := func(scope string, v any) []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out, err := vault.Seal(scope, raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var renewals atomic.Int32
	m := NewReceiverManager(db, vault, func(int64) nativeauth.RequestIDSource {
		return func(context.Context, uint64) (uint64, error) {
			renewals.Add(1)
			return 0, errors.New("synthetic renewal stopped before transport")
		}
	})
	d := nativeauth.Deployment{Origin: "https://example.invalid", DesktopPlatform: "macos", ProtocolVersion: nativeauth.DesktopProtocolVersion,
		Metadata: make([]uint64, 14), SigningSeed: key, BodyKey: key, ServerKey: key, DeviceID: "synthetic", CaptchaID: "synthetic"}
	for table, data := range map[string][]byte{
		"native_deployment": seal("native-deployment:v1", d),
		"native_im_profile": seal("native-im-profile:v1", map[string]string{"app_key": "synthetic"}),
	} {
		var prior []byte
		var version int64
		err = db.QueryRow(ctx, "SELECT sealed,version FROM "+table+" WHERE singleton").Scan(&prior, &version)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, "INSERT INTO "+table+"(sealed,version) VALUES($1,993) ON CONFLICT(singleton) DO UPDATE SET sealed=$1,version=993", data); err != nil {
			t.Fatal(err)
		}
		defer func() {
			var restoreErr error
			if prior == nil {
				_, restoreErr = db.Exec(ctx, "DELETE FROM "+table+" WHERE version=993")
			} else {
				_, restoreErr = db.Exec(ctx, "UPDATE "+table+" SET sealed=$1,version=$2 WHERE version=993", prior, version)
			}
			if restoreErr != nil {
				t.Error(restoreErr)
			}
		}()
	}
	spec := receiverSpec{UID: "99483", Platform: "wsl", Epoch: 1, Revision: 1}
	if err = db.QueryRow(ctx, `INSERT INTO accounts(name,auth_state,native_uid) VALUES('first-im-synthetic','authenticated',$1) RETURNING id::text`, spec.UID).Scan(&spec.ID); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM accounts WHERE id=$1", spec.ID)
	if _, err = db.Exec(ctx, `INSERT INTO account_receivers(account_id,enabled,owner,lease_until)
		VALUES($1,true,$2,now()+interval '1 minute')`, spec.ID, m.owner); err != nil {
		t.Fatal(err)
	}
	saved := savedNativeSession{DeploymentVersion: 993, FirstIMAt: time.Now().UnixMilli(),
		Session: nativeauth.Session{ProtocolVersion: nativeauth.DesktopProtocolVersion, DesktopPlatform: "macos",
			UID: 99483, Device: xxh3.Hash(public), JWT: "synthetic-jwt", MAC: make([]byte, 16),
			NIMAuthType: 2, NIMID: "synthetic", NIMToken: "synthetic-token", Origin: d.Origin}}
	if _, err = db.Exec(ctx, `UPDATE accounts SET credential_sealed=$2 WHERE id=$1`, spec.ID, seal("native-session:"+spec.ID, saved)); err != nil {
		t.Fatal(err)
	}
	var base SettingSnapshot
	if _, _, _, _, err = m.loadSnapshot(ctx, spec, &base); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []receiverSpec{
		{ID: spec.ID, UID: "other", Epoch: 1, Revision: 1},
		{ID: spec.ID, UID: spec.UID, Epoch: 2, Revision: 1},
		{ID: spec.ID, UID: spec.UID, Epoch: 1, Revision: 2},
	} {
		if m.saveConnectionSession(ctx, stale, base, saved) == nil {
			t.Fatal("stale owner consumed a fresh ticket")
		}
	}
	w := &receiverWorker{spec: spec}
	_, fresh, _, _, err := m.renewConnectionSession(ctx, w)
	if err != nil || fresh.FirstIMAt != 0 || fresh.Session.NIMToken != saved.Session.NIMToken || renewals.Load() != 0 {
		t.Fatal("first connection should not renew", err)
	}
	if m.saveConnectionSession(ctx, spec, base, saved) == nil {
		t.Fatal("second reader reused a consumed ticket")
	}
	if _, again, _, _, err := m.renewConnectionSession(ctx, w); receiverError(err) != "native_client_profile_unavailable" ||
		!receiverBlocked(receiverError(err)) || renewals.Load() != 0 || again.Session.NIMToken != "" {
		t.Fatal("reconnect reused the first ticket or attempted obsolete renewal", err)
	}
	saved.Session.NIMToken = "synthetic-next-login"
	if _, err = db.Exec(ctx, `UPDATE accounts SET credential_sealed=$2 WHERE id=$1`, spec.ID, seal("native-session:"+spec.ID, saved)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err = m.loadSnapshot(ctx, spec, &base); err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if m.saveConnectionSession(ctx, spec, base, saved) == nil {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent first-connection claims succeeded %d times", winners.Load())
	}
}
