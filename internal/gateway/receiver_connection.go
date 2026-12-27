package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"wangshangliao/internal/nativeauth"
	"wangshangliao/internal/nativewire"
)

func (m *ReceiverManager) connection(parent context.Context, w *receiverWorker) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	d, saved, key, cursor, err := m.connectionSession(ctx, w)
	if err != nil {
		return err
	}
	t, err := connectIM(ctx, d, saved.Session, key)
	if err != nil {
		return err
	}
	owned := &ownedTextConnection{transport: t, uid: saved.Session.UID, sender: saved.Session.NIMID,
		version: saved.DeploymentVersion, ctx: ctx}
	w.mu.Lock()
	w.connection = owned
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		if w.connection == owned {
			w.connection = nil
		}
		w.mu.Unlock()
	}()
	return m.receiveConnection(ctx, w, t, cursor)
}

func (m *ReceiverManager) connectionSession(ctx context.Context, w *receiverWorker) (nativeauth.Deployment, savedNativeSession, string, string, error) {
	var d nativeauth.Deployment
	var saved savedNativeSession
	var key, cursor string
	err := m.read(ctx, w.spec.ID, "im_renewal", ReadRenewal, func(work context.Context) error {
		var err error
		d, saved, key, cursor, err = m.renewConnectionSession(work, w)
		return err
	})
	if err != nil {
		return nativeauth.Deployment{}, savedNativeSession{}, "", "", err
	}
	return d, saved, key, cursor, err
}

func (m *ReceiverManager) renewConnectionSession(ctx context.Context, w *receiverWorker) (nativeauth.Deployment, savedNativeSession, string, string, error) {
	var base SettingSnapshot
	d, saved, key, cursor, err := m.loadSnapshot(ctx, w.spec, &base)
	if err != nil {
		return d, saved, "", "", err
	}
	if saved.Session.NIMAuthType != 0 {
		client, restoreErr := nativeauth.Resume(d, saved.Session, m.IDs(saved.DeploymentVersion))
		if restoreErr != nil {
			return d, saved, "", "", restoreErr
		}
		defer client.Close()
		first := saved.freshCallback(time.Now())
		if !first {
			saved.Session, err = client.RenewIM(ctx, saved.Session)
			if err != nil {
				return d, savedNativeSession{}, "", "", err
			}
		}
		if err = m.saveConnectionSession(ctx, w.spec, base, saved); err != nil {
			return d, savedNativeSession{}, "", "", err
		}
		if first && !saved.freshCallback(time.Now()) {
			return d, savedNativeSession{}, "", "", errors.New("receiver_configuration_unavailable")
		}
		saved.FirstIMAt = 0
	}
	return d, saved, key, cursor, nil
}

func (m *ReceiverManager) receiveConnection(parent context.Context, w *receiverWorker, t *IMTransport, cursor string) error {
	ctx, cancel := context.WithCancel(parent)
	connectedAt := time.Now().UTC()
	w.observe(func(s *ReceiverSnapshot) {
		s.State, s.Error, s.ConnectedAt = "synchronizing", "", &connectedAt
		s.SyncedAt, s.HeartbeatAt, s.HeartbeatMS = nil, nil, nil
	})
	consumer := make(chan error, 1)
	synchronized := make(chan struct{})
	go func() {
		err := m.consume(ctx, w, t, synchronized)
		consumer <- err
		t.close(err)
	}()
	defer func() { cancel(); t.close(context.Canceled); <-consumer }()
	// Drain and commit pushes before the first heartbeat or sync request. Login
	// may already have delivered more than the bounded queue can retain.
	duration, err := t.heartbeat(ctx)
	if err != nil {
		return err
	}
	heartbeatAt, ms := time.Now().UTC(), float64(duration.Microseconds())/1000
	w.observe(func(s *ReceiverSnapshot) { s.HeartbeatAt, s.HeartbeatMS = &heartbeatAt, &ms })
	body, _ := nativewire.Properties([]nativewire.Property{
		{Key: 2, Value: []byte(cursor)}, {Key: 7, Value: []byte(cursor)}, {Key: 17, Value: []byte("0")},
	})
	reply, err := t.request(ctx, 5, 1, body)
	if err != nil {
		return err
	}
	if reply.Code != 200 || len(reply.Body) != 8 {
		return nativewire.ErrPushBoundary
	}
	// The reply wakes its waiter before the durable consumer necessarily commits.
	// A socket reply alone must not advertise a synchronized connection.
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	select {
	case <-synchronized:
	case err := <-consumer:
		consumer <- err
		return err
	case <-t.done:
		t.mu.Lock()
		err := t.err
		t.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout.C:
		return errors.New("im_sync_timeout")
	}
	syncedAt := time.Now().UTC()
	w.observe(func(s *ReceiverSnapshot) { s.State, s.SyncedAt = "connected", &syncedAt })
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case err := <-consumer:
			// Preserve completion for the single deferred join.
			consumer <- err
			return err
		case <-t.done:
			t.mu.Lock()
			err := t.err
			t.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-heartbeat.C:
			if err := w.periodicHeartbeat(ctx, t, &syncedAt); err != nil {
				return err
			}
		}
	}
}

func (w *receiverWorker) periodicHeartbeat(ctx context.Context, t *IMTransport, synced *time.Time) error {
	start := time.Now()
	wait := make(chan nativewire.Frame, 1)
	key, err := t.write(ctx, 1, 2, nil, wait)
	if err != nil {
		return err
	}
	defer func() { t.mu.Lock(); delete(t.pending, key); t.mu.Unlock() }()
	return w.waitPeriodicHeartbeat(ctx, t, synced, start, wait)
}

func (w *receiverWorker) waitPeriodicHeartbeat(ctx context.Context, t *IMTransport, synced *time.Time, start time.Time, wait <-chan nativewire.Frame) error {
	// Keep the same waiter and serial. Neither the initial handshake nor any
	// business operation may inherit this extension or submit a second packet.
	soft := time.Now().Add(imReplyTimeout)
	hard := soft.Add(3 * time.Second)
	reply, err := t.waitIMReplyUntil(ctx, wait, soft)
	if errors.Is(err, errIMReplyTimeout) {
		lease, markErr := w.recordHeartbeat(ctx, t, synced, start, hard, true)
		if markErr != nil {
			return markErr
		}
		if lease.Before(hard) {
			hard = lease
		}
		reply, err = t.waitIMReplyUntil(ctx, wait, hard)
	}
	if err != nil {
		return err
	}
	if err = validateHeartbeat(reply); err != nil {
		return err
	}
	_, err = w.recordHeartbeat(ctx, t, synced, start, hard, false)
	return err
}

// Publish the receiver state and socket gate together. Never hold either lock
// while waiting for network I/O, the durable consumer or a control transaction.
func (w *receiverWorker) recordHeartbeat(ctx context.Context, t *IMTransport, synced *time.Time, start, deadline time.Time, pending bool) (time.Time, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	s := &w.snapshot
	if t.err != nil {
		return time.Time{}, t.err
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	if w.connection == nil || w.connection.transport != t || w.connection.ctx.Err() != nil ||
		synced == nil || s.SyncedAt != synced || !now.Before(w.leaseUntil) ||
		(!t.heartbeatPending && s.State != "connected") || (t.heartbeatPending && s.State != "heartbeat_pending") {
		return time.Time{}, ErrTextOwner
	}
	if !now.Before(deadline) {
		return time.Time{}, errIMReplyTimeout
	}
	s.SampledAt = now.UTC()
	if pending {
		s.State = "heartbeat_pending"
		s.HeartbeatDelays++
	} else {
		if t.heartbeatPending {
			s.LateRecovered++
		}
		at, ms := now.UTC(), float64(now.Sub(start).Microseconds())/1000
		s.State, s.HeartbeatAt, s.HeartbeatMS = "connected", &at, &ms
	}
	t.heartbeatPending = pending
	return w.leaseUntil, nil
}

func (m *ReceiverManager) consume(ctx context.Context, w *receiverWorker, t *IMTransport, synchronized chan<- struct{}) error {
	synced := false
	for {
		var first ReceivedFrame
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.done:
			return errors.New("im_disconnected")
		case first = <-t.pushes:
		}
		t.queuedBytes.Add(-int64(len(first.Frame.Body) + 256))
		batch := []ReceivedFrame{first}
		bytes := len(first.Frame.Body)
		timer := time.NewTimer(2 * time.Millisecond)
	collect:
		for len(batch) < 32 && bytes < 4*nativewire.Limit {
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case next := <-t.pushes:
				t.queuedBytes.Add(-int64(len(next.Frame.Body) + 256))
				batch = append(batch, next)
				bytes += len(next.Frame.Body)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		w.observe(func(s *ReceiverSnapshot) { s.QueueDepth = len(t.pushes); s.QueueBytes = t.queuedBytes.Load() })
		if err := m.persistFrames(ctx, w, t, batch); err != nil {
			return err
		}
		if !synced {
			for _, item := range batch {
				if item.Frame.Service == 5 && item.Frame.Command == 1 {
					close(synchronized)
					synced = true
					break
				}
			}
		}
	}
}

type ackCandidate struct {
	Message nativewire.IMMessage
	At      time.Time
}

func (m *ReceiverManager) fence(ctx context.Context, tx pgx.Tx, w *receiverWorker) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT a.id::text FROM accounts a JOIN account_receivers r ON r.account_id=a.id
        WHERE a.id=$1 AND a.epoch=$2 AND a.auth_state='authenticated' AND r.revision=$3
            AND r.enabled AND r.owner=$4 AND r.lease_until>clock_timestamp()
        FOR SHARE OF a,r`, w.spec.ID, w.spec.Epoch, w.spec.Revision, m.owner).Scan(&id)
	if err != nil {
		return errors.New("receiver_database_unavailable")
	}
	return nil
}

func (m *ReceiverManager) persistFrames(ctx context.Context, w *receiverWorker, t *IMTransport, batch []ReceivedFrame) error {
	work, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := m.DB.Begin(work)
	if err != nil {
		return errors.New("receiver_database_unavailable")
	}
	defer tx.Rollback(work)
	if _, err = tx.Exec(work, `SET LOCAL synchronous_commit=on`); err != nil {
		return err
	}
	if err = m.fence(work, tx, w); err != nil {
		return err
	}
	acks := []ackCandidate{}
	freshArrivals := []time.Time{}
	duplicates, total := int64(0), int64(0)
	boundaryUnknown := false
	frames := 0
	for _, item := range batch {
		frames++
		push, decodeErr := nativewire.DecodePush(item.Frame)
		kind := push.Kind
		if decodeErr != nil {
			kind, boundaryUnknown = "quarantined", true
		}
		encoded, err := json.Marshal(item.Frame)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(encoded)
		key := "frame:" + hex.EncodeToString(digest[:])
		if kind == "messages" {
			for _, message := range push.Messages {
				kind := "private"
				if message.Scene == 1 {
					kind = "group"
				}
				key := strconv.Itoa(message.Scene) + ":" + message.Target + ":" + message.ServerID
				plain, err := json.Marshal(message)
				if err != nil {
					return err
				}
				fresh, err := m.insertEvent(work, tx, w.spec.ID, key, kind, item.At, plain)
				clear(plain)
				if err != nil {
					return err
				}
				total++
				if !fresh {
					duplicates++
				} else {
					freshArrivals = append(freshArrivals, item.At)
				}
				acks = append(acks, ackCandidate{message, item.At})
			}
		} else {
			if _, err = m.insertEvent(work, tx, w.spec.ID, key, kind, item.At, encoded); err != nil {
				return err
			}
		}
		clear(encoded)
		if push.Boundary != nil {
			if _, err = tx.Exec(work, `UPDATE account_receivers SET cursor=GREATEST(cursor,$2::numeric)
                WHERE account_id=$1`, w.spec.ID, strconv.FormatUint(*push.Boundary, 10)); err != nil {
				return err
			}
		}
		if boundaryUnknown {
			break
		} // never process a later watermark after poison
	}
	if err = tx.Commit(work); err != nil {
		return errors.New("receiver_database_unavailable")
	}
	if total > duplicates && m.WakeDecoder != nil {
		m.WakeDecoder()
	}
	committed := time.Now()
	committedUTC := committed.UTC()
	w.observe(func(s *ReceiverSnapshot) {
		s.Frames += int64(frames)
		s.Messages += total
		s.Duplicates += duplicates
		s.LastReceived, s.LastCommitted = &batch[frames-1].At, &committedUTC
		if boundaryUnknown {
			s.Quarantined++
			item := batch[frames-1]
			s.BlockedPacket = fmt.Sprintf("%d/%d/%d", item.Frame.Service, item.Frame.Command, len(item.Frame.Body))
		}
		for _, candidate := range acks {
			second := candidate.At.Unix()
			bucket := &w.rate[second%60]
			if bucket.second != second {
				bucket.second, bucket.count, bucket.unique = second, 0, 0
			}
			bucket.count++
			w.durable.add(committed, float64(committed.Sub(candidate.At).Microseconds())/1000)
		}
		for _, at := range freshArrivals {
			w.rate[at.Unix()%60].unique++
		}
	})
	if boundaryUnknown {
		return nativewire.ErrPushBoundary
	}
	// ACK has no business side effect, but still respects stop/removal/session
	// fencing. Each bounded chunk holds the rows through the socket writes.
	for start := 0; start < len(acks); start += 32 {
		if err := m.ackChunk(ctx, w, t, acks[start:min(start+32, len(acks))]); err != nil {
			return err
		}
	}
	return nil
}

func (m *ReceiverManager) insertEvent(ctx context.Context, tx pgx.Tx, account, key, kind string, at time.Time, plain []byte) (bool, error) {
	sealed, err := m.Vault.Seal("native-event:"+account+":"+key, plain)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO native_received_events(account_id,event_key,kind,received_at,payload_sealed)
        VALUES($1,$2,$3,$4,$5) ON CONFLICT(account_id,event_key) DO NOTHING`, account, key, kind, at, sealed)
	return tag.RowsAffected() == 1, err
}

func (m *ReceiverManager) ackChunk(ctx context.Context, w *receiverWorker, t *IMTransport, candidates []ackCandidate) error {
	work, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := m.DB.Begin(work)
	if err != nil {
		return errors.New("receiver_database_unavailable")
	}
	defer tx.Rollback(work)
	if err = m.fence(work, tx, w); err != nil {
		return err
	}
	for _, candidate := range candidates {
		body, err := nativewire.ACKBody(candidate.Message.Scene, candidate.Message.ServerID)
		if err != nil {
			return err
		}
		if _, err = t.write(work, 4, 5, body, nil); err != nil {
			return err
		}
		now := time.Now()
		nowUTC := now.UTC()
		w.observe(func(s *ReceiverSnapshot) {
			s.ACKs++
			s.LastACK = &nowUTC
			w.ack.add(now, float64(now.Sub(candidate.At).Microseconds())/1000)
		})
	}
	return tx.Commit(work)
}

func percentile(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	value := sorted[int(math.Ceil(float64(len(sorted))*0.95))-1]
	return &value
}
