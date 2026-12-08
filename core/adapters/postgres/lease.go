package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
)

type pgLease struct {
	store     *Store
	sessionID string
	ownerID   string
	epoch     int64

	mu        sync.Mutex
	expiresAt time.Time

	lost      chan struct{}
	lostOnce  sync.Once
	stop      chan struct{}
	renewDone chan struct{}

	releaseOnce sync.Once
	releaseErr  error
}

// AcquireSession exclusively acquires the session lease in PostgreSQL,
// monotonically incrementing lease_epoch on every new ownership grant.
func (s *Store) AcquireSession(ctx context.Context, sessionID string) (storage.Lease, error) {
	if s == nil || s.pool == nil || sessionID == "" {
		return nil, errors.New("postgres store and session id are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var epoch int64
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx, `
		INSERT INTO session_leases (session_id, owner_id, lease_epoch, expires_at, updated_at)
		VALUES ($1, $2, 1, NOW() + make_interval(secs => $3::double precision), NOW())
		ON CONFLICT (session_id) DO UPDATE SET
			owner_id = EXCLUDED.owner_id,
			lease_epoch = session_leases.lease_epoch + 1,
			expires_at = EXCLUDED.expires_at,
			updated_at = EXCLUDED.updated_at
		WHERE session_leases.owner_id = '' OR session_leases.expires_at <= NOW()
		RETURNING lease_epoch, expires_at
	`, sessionID, s.workerID, s.leaseTTL.Seconds()).Scan(&epoch, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", storage.ErrSessionInUse, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("acquire postgres session lease for %q: %w", sessionID, err)
	}

	lease := &pgLease{
		store:     s,
		sessionID: sessionID,
		ownerID:   s.workerID,
		epoch:     epoch,
		expiresAt: expiresAt,
		lost:      make(chan struct{}),
		stop:      make(chan struct{}),
		renewDone: make(chan struct{}),
	}
	go lease.renewLoop()
	return lease, nil
}

// RevokeLease forcefully clears an active session lease in PostgreSQL (useful for
// fencing recovery tests and operator intervention).
func (s *Store) RevokeLease(ctx context.Context, sessionID string) error {
	if s == nil || s.pool == nil || sessionID == "" {
		return errors.New("postgres store and session id are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE session_leases
		SET owner_id = '', expires_at = to_timestamp(0), updated_at = NOW()
		WHERE session_id = $1
	`, sessionID)
	return err
}

func (l *pgLease) SessionID() string     { return l.sessionID }
func (l *pgLease) Epoch() int64          { return l.epoch }
func (l *pgLease) Lost() <-chan struct{} { return l.lost }

func (l *pgLease) markLost() {
	l.lostOnce.Do(func() {
		close(l.lost)
	})
}

func (l *pgLease) renewLoop() {
	defer close(l.renewDone)
	ticker := time.NewTicker(l.store.renewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			if !l.renewOnce() {
				return
			}
		}
	}
}

func (l *pgLease) renewOnce() bool {
	ctx, cancel := context.WithTimeout(context.Background(), l.store.leaseTTL)
	defer cancel()

	var nextExpiry time.Time
	err := l.store.pool.QueryRow(ctx, `
		UPDATE session_leases
		SET expires_at = NOW() + make_interval(secs => $4::double precision),
			updated_at = NOW()
		WHERE session_id = $1
		  AND owner_id = $2
		  AND lease_epoch = $3
		  AND expires_at > NOW()
		RETURNING expires_at
	`, l.sessionID, l.ownerID, l.epoch, l.store.leaseTTL.Seconds()).Scan(&nextExpiry)
	if err == nil {
		l.mu.Lock()
		l.expiresAt = nextExpiry
		l.mu.Unlock()
		return true
	}
	if errors.Is(err, pgx.ErrNoRows) {
		l.markLost()
		return false
	}
	l.mu.Lock()
	expiredLocally := time.Now().After(l.expiresAt)
	l.mu.Unlock()
	if expiredLocally {
		l.markLost()
		return false
	}
	return true
}

func (l *pgLease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.releaseOnce.Do(func() {
		close(l.stop)
		<-l.renewDone

		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		releaseCtx, cancel := context.WithTimeout(base, 5*time.Second)
		defer cancel()

		_, err := l.store.pool.Exec(releaseCtx, `
			UPDATE session_leases
			SET owner_id = '', expires_at = to_timestamp(0), updated_at = NOW()
			WHERE session_id = $1 AND owner_id = $2 AND lease_epoch = $3
		`, l.sessionID, l.ownerID, l.epoch)
		if err != nil {
			l.releaseErr = fmt.Errorf("release postgres session lease for %q: %w", l.sessionID, err)
		}
	})
	return l.releaseErr
}
