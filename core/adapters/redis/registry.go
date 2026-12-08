package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	defaultWorkerTTL = 15 * time.Second
	defaultRouteTTL  = 60 * time.Second
)

// ErrNoAvailableWorker reports that no live worker matches routing constraints.
var ErrNoAvailableWorker = errors.New("no available worker")

// WorkerStatus is the ephemeral heartbeat and load record for one worker node.
type WorkerStatus struct {
	WorkerID          string            `json:"worker_id"`
	Address           string            `json:"address"`
	ActiveSessions    int               `json:"active_sessions"`
	MaxSessions       int               `json:"max_sessions"`
	Draining          bool              `json:"draining"`
	WorkspaceAffinity string            `json:"workspace_affinity,omitempty"`
	Mode              string            `json:"mode,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

// SessionRoute records the hot session -> worker location paired with its lease epoch.
type SessionRoute struct {
	SessionID string    `json:"session_id"`
	WorkerID  string    `json:"worker_id"`
	Address   string    `json:"address"`
	Epoch     int64     `json:"epoch"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SelectOptions constrains gateway worker selection.
type SelectOptions struct {
	WorkspaceAffinity string
	ExcludeWorkerID   string
}

// WorkerRegistry stores reconstructible worker heartbeats and CAS-fenced session routes.
type WorkerRegistry struct {
	client    goredis.UniversalClient
	ownClient bool
	prefix    string
}

var (
	setSessionRouteScript = goredis.NewScript(`
local cur = redis.call('HGET', KEYS[1], 'epoch')
if cur and tonumber(cur) > tonumber(ARGV[3]) then
	return 0
end
redis.call('HSET', KEYS[1],
	'worker_id', ARGV[1],
	'address', ARGV[2],
	'epoch', ARGV[3],
	'updated_at', ARGV[4])
redis.call('PEXPIRE', KEYS[1], ARGV[5])
return 1
`)

	deleteSessionRouteScript = goredis.NewScript(`
local curWorker = redis.call('HGET', KEYS[1], 'worker_id')
local curEpoch = redis.call('HGET', KEYS[1], 'epoch')
if not curWorker or not curEpoch then
	return 0
end
if curWorker ~= ARGV[1] or tonumber(curEpoch) ~= tonumber(ARGV[2]) then
	return 0
end
return redis.call('DEL', KEYS[1])
`)
)

// NewWorkerRegistry constructs a hot worker and session route registry.
func NewWorkerRegistry(cfg Config) (*WorkerRegistry, error) {
	cfg = cfg.normalized()
	client, ownClient, err := openClient(cfg)
	if err != nil {
		return nil, err
	}
	return &WorkerRegistry{
		client:    client,
		ownClient: ownClient,
		prefix:    cfg.Prefix,
	}, nil
}

func (r *WorkerRegistry) workerKey(workerID string) string {
	return r.prefix + ":worker:" + workerID
}

func (r *WorkerRegistry) workersIndexKey() string {
	return r.prefix + ":workers:index"
}

func (r *WorkerRegistry) routeKey(sessionID string) string {
	return r.prefix + ":route:" + sessionID
}

// Close closes the underlying Redis client if owned by this registry.
func (r *WorkerRegistry) Close() error {
	if r == nil || !r.ownClient || r.client == nil {
		return nil
	}
	return r.client.Close()
}

// RegisterWorker publishes or refreshes a worker heartbeat entry with TTL.
func (r *WorkerRegistry) RegisterWorker(ctx context.Context, status WorkerStatus, ttl time.Duration) error {
	if r == nil || r.client == nil || ctx == nil || status.WorkerID == "" {
		return errors.New("worker registry, context, and worker id are required")
	}
	if ttl <= 0 {
		ttl = defaultWorkerTTL
	}
	now := time.Now().UTC()
	status.UpdatedAt = now
	payload, err := json.Marshal(status)
	if err != nil {
		return err
	}
	expireMs := float64(now.Add(ttl).UnixMilli())

	pipe := r.client.TxPipeline()
	pipe.Set(ctx, r.workerKey(status.WorkerID), payload, ttl)
	pipe.ZAdd(ctx, r.workersIndexKey(), goredis.Z{
		Score:  expireMs,
		Member: status.WorkerID,
	})
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("register worker %q: %w", status.WorkerID, err)
	}
	return nil
}

// DeregisterWorker removes a worker from the live registry immediately.
func (r *WorkerRegistry) DeregisterWorker(ctx context.Context, workerID string) error {
	if r == nil || r.client == nil || ctx == nil || workerID == "" {
		return errors.New("worker registry, context, and worker id are required")
	}
	pipe := r.client.TxPipeline()
	pipe.Del(ctx, r.workerKey(workerID))
	pipe.ZRem(ctx, r.workersIndexKey(), workerID)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("deregister worker %q: %w", workerID, err)
	}
	return nil
}

// ListWorkers returns active workers whose heartbeat entries have not expired,
// sorted lexicographically by WorkerID.
func (r *WorkerRegistry) ListWorkers(ctx context.Context) ([]WorkerStatus, error) {
	if r == nil || r.client == nil || ctx == nil {
		return nil, errors.New("worker registry and context are required")
	}
	nowMs := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	if err := r.client.ZRemRangeByScore(ctx, r.workersIndexKey(), "-inf", nowMs).Err(); err != nil {
		return nil, fmt.Errorf("prune expired workers: %w", err)
	}
	ids, err := r.client.ZRange(ctx, r.workersIndexKey(), 0, -1).Result()
	if err != nil {
		return nil, fmt.Errorf("list live worker ids: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = r.workerKey(id)
	}
	vals, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("load live workers: %w", err)
	}
	workers := make([]WorkerStatus, 0, len(vals))
	var staleIDs []any
	for i, raw := range vals {
		if raw == nil {
			staleIDs = append(staleIDs, ids[i])
			continue
		}
		var data []byte
		switch v := raw.(type) {
		case string:
			data = []byte(v)
		case []byte:
			data = v
		default:
			staleIDs = append(staleIDs, ids[i])
			continue
		}
		var status WorkerStatus
		if err := json.Unmarshal(data, &status); err != nil || status.WorkerID == "" {
			staleIDs = append(staleIDs, ids[i])
			continue
		}
		workers = append(workers, status)
	}
	if len(staleIDs) > 0 {
		_ = r.client.ZRem(ctx, r.workersIndexKey(), staleIDs...).Err()
	}
	sort.Slice(workers, func(i, j int) bool {
		return workers[i].WorkerID < workers[j].WorkerID
	})
	return workers, nil
}

// SelectWorker picks the least-loaded eligible worker matching opts.
func (r *WorkerRegistry) SelectWorker(ctx context.Context, opts SelectOptions) (WorkerStatus, error) {
	workers, err := r.ListWorkers(ctx)
	if err != nil {
		return WorkerStatus{}, err
	}
	var best *WorkerStatus
	for i := range workers {
		w := workers[i]
		if w.Draining {
			continue
		}
		if opts.ExcludeWorkerID != "" && w.WorkerID == opts.ExcludeWorkerID {
			continue
		}
		if opts.WorkspaceAffinity != "" && w.WorkspaceAffinity != opts.WorkspaceAffinity {
			continue
		}
		if w.MaxSessions > 0 && w.ActiveSessions >= w.MaxSessions {
			continue
		}
		if best == nil || w.ActiveSessions < best.ActiveSessions || (w.ActiveSessions == best.ActiveSessions && w.WorkerID < best.WorkerID) {
			copyW := w
			best = &copyW
		}
	}
	if best == nil {
		return WorkerStatus{}, ErrNoAvailableWorker
	}
	return *best, nil
}

// SetSessionRoute updates the hot session route only if route.Epoch >= current epoch.
func (r *WorkerRegistry) SetSessionRoute(ctx context.Context, route SessionRoute, ttl time.Duration) (bool, error) {
	if r == nil || r.client == nil || ctx == nil || route.SessionID == "" || route.WorkerID == "" || route.Epoch <= 0 {
		return false, errors.New("worker registry, session id, worker id, and positive epoch are required")
	}
	if ttl <= 0 {
		ttl = defaultRouteTTL
	}
	if route.UpdatedAt.IsZero() {
		route.UpdatedAt = time.Now().UTC()
	}
	res, err := setSessionRouteScript.Run(
		ctx,
		r.client,
		[]string{r.routeKey(route.SessionID)},
		route.WorkerID,
		route.Address,
		strconv.FormatInt(route.Epoch, 10),
		strconv.FormatInt(route.UpdatedAt.UnixNano(), 10),
		strconv.FormatInt(ttl.Milliseconds(), 10),
	).Int()
	if err != nil {
		return false, fmt.Errorf("set session route for %q: %w", route.SessionID, err)
	}
	return res == 1, nil
}

// GetSessionRoute returns the hot route for one session, if cached.
func (r *WorkerRegistry) GetSessionRoute(ctx context.Context, sessionID string) (*SessionRoute, bool, error) {
	if r == nil || r.client == nil || ctx == nil || sessionID == "" {
		return nil, false, errors.New("worker registry, context, and session id are required")
	}
	fields, err := r.client.HGetAll(ctx, r.routeKey(sessionID)).Result()
	if err != nil {
		return nil, false, fmt.Errorf("get session route for %q: %w", sessionID, err)
	}
	if len(fields) == 0 {
		return nil, false, nil
	}
	epoch, err := strconv.ParseInt(fields["epoch"], 10, 64)
	if err != nil {
		return nil, false, fmt.Errorf("parse route epoch for %q: %w", sessionID, err)
	}
	updatedNs, _ := strconv.ParseInt(fields["updated_at"], 10, 64)
	route := &SessionRoute{
		SessionID: sessionID,
		WorkerID:  fields["worker_id"],
		Address:   fields["address"],
		Epoch:     epoch,
	}
	if updatedNs > 0 {
		route.UpdatedAt = time.Unix(0, updatedNs).UTC()
	}
	return route, true, nil
}

// DeleteSessionRoute deletes the cached route only if owner and epoch still match.
func (r *WorkerRegistry) DeleteSessionRoute(ctx context.Context, sessionID, expectedWorkerID string, expectedEpoch int64) (bool, error) {
	if r == nil || r.client == nil || ctx == nil || sessionID == "" || expectedWorkerID == "" || expectedEpoch <= 0 {
		return false, errors.New("worker registry, session id, expected worker id, and positive epoch are required")
	}
	res, err := deleteSessionRouteScript.Run(
		ctx,
		r.client,
		[]string{r.routeKey(sessionID)},
		expectedWorkerID,
		strconv.FormatInt(expectedEpoch, 10),
	).Int()
	if err != nil {
		return false, fmt.Errorf("delete session route for %q: %w", sessionID, err)
	}
	return res == 1, nil
}
