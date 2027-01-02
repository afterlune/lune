package platform

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	_ "modernc.org/sqlite"
)

type privateDB interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

// PrivateStore encrypts desktop recovery records before they reach SQLite.
type PrivateStore struct {
	db   *sql.DB
	path string
	mu   sync.Mutex
	box  cipher.AEAD
}

var ErrStale = errors.New("saved state changed in another window")

func OpenPrivate(dir string) (*PrivateStore, error) {
	if !filepath.IsAbs(dir) {
		return nil, ErrVault
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "desktop.db")
	name := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name, RawQuery: "_txlock=immediate&_pragma=busy_timeout(3000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	p := &PrivateStore{db: db, path: path}
	// Other platforms must establish availability of their system keyring at startup.
	if _, err = p.initialize(runtime.GOOS != "windows"); err != nil {
		db.Close()
		return nil, err
	}
	return p, nil
}

// A first-time Windows profile has nothing to recover. Avoid writing an empty
// database on startup. Check again on every read until this process opens it,
// since another window can create it first. Only absence means an empty store.
func (p *PrivateStore) initialize(create bool) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.box != nil {
		return true, nil
	}
	if !create {
		if _, err := os.Lstat(p.path); errors.Is(err, os.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	tx, err := p.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = os.Chmod(p.path, 0600); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS protection (id INTEGER PRIMARY KEY CHECK(id=1), envelope BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS items (bucket TEXT NOT NULL, name BLOB NOT NULL, revision INTEGER NOT NULL, body BLOB NOT NULL, PRIMARY KEY(bucket,name)) WITHOUT ROWID`); err != nil {
		return false, err
	}
	var env, key []byte
	err = tx.QueryRow("SELECT envelope FROM protection WHERE id=1").Scan(&env)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if tx.QueryRow("SELECT EXISTS(SELECT 1 FROM items)").Scan(&exists) != nil || exists {
			return false, ErrVault
		}
		key = make([]byte, 32)
		rand.Read(key)
		env, err = wrapPrivateKey(key)
		if err == nil {
			_, err = tx.Exec("INSERT INTO protection VALUES(1,?)", env)
		}
	} else if err == nil {
		key, err = unwrapPrivateKey(env)
	}
	if err != nil || len(key) != 32 {
		return false, ErrVault
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return false, ErrVault
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return false, ErrVault
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	p.box = box
	return true, nil
}

func (p *PrivateStore) Close() error { return p.db.Close() }
func recordName(bucket, id string) []byte {
	v := sha256.Sum256([]byte(bucket + "\x00" + id))
	return v[:]
}
func associated(bucket string, key []byte, revision int64) []byte {
	return []byte(fmt.Sprintf("%s/%x/%d", bucket, key, revision))
}

// Get returns revision zero for an absent record.
func (p *PrivateStore) Get(bucket, id string, out any) (int64, error) {
	if ok, err := p.initialize(false); !ok {
		return 0, err
	}
	return p.get(p.db, bucket, id, out)
}
func (p *PrivateStore) get(db privateDB, bucket, id string, out any) (int64, error) {
	key := recordName(bucket, id)
	var rev int64
	var data []byte
	err := db.QueryRow("SELECT revision,body FROM items WHERE bucket=? AND name=?", bucket, key).Scan(&rev, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	raw, err := p.box.Open(nil, nil, data, associated(bucket, key, rev))
	if err != nil || json.Unmarshal(raw, out) != nil {
		return 0, ErrVault
	}
	return rev, nil
}

// Put compares the revision inside the write transaction. Competing windows
// cannot both claim a deadline or silently replace a newer recovery draft.
func (p *PrivateStore) Put(bucket, id string, rev int64, value any) (int64, error) {
	if _, err := p.initialize(true); err != nil {
		return rev, err
	}
	return p.put(p.db, bucket, id, rev, value)
}
func (p *PrivateStore) put(db privateDB, bucket, id string, rev int64, value any) (int64, error) {
	key := recordName(bucket, id)
	var res sql.Result
	var err error
	next := rev + 1
	if value == nil {
		if rev == 0 {
			return 0, nil
		}
		res, err = db.Exec("DELETE FROM items WHERE bucket=? AND name=? AND revision=?", bucket, key, rev)
		next = 0
	} else {
		raw, e := json.Marshal(value)
		if e != nil {
			return rev, e
		}
		if rev == 0 {
			var n [8]byte
			rand.Read(n[:])
			for _, b := range n[:7] {
				next = next*256 + int64(b)
			}
		}
		data := p.box.Seal(nil, nil, raw, associated(bucket, key, next))
		if rev == 0 {
			res, err = db.Exec("INSERT OR IGNORE INTO items VALUES(?,?,?,?)", bucket, key, next, data)
		} else {
			res, err = db.Exec("UPDATE items SET revision=?,body=? WHERE bucket=? AND name=? AND revision=?", next, data, bucket, key, rev)
		}
	}
	if err != nil {
		return rev, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return rev, err
	}
	if count != 1 {
		return rev, ErrStale
	}
	return next, nil
}

// PrivateTx shares a single SQLite snapshot across a group of protected records.
// Callbacks must not perform network or model operations while holding it.
type PrivateTx struct {
	store *PrivateStore
	tx    *sql.Tx
}

// ReadExisting runs fn on one snapshot only when a private database exists.
func (p *PrivateStore) ReadExisting(fn func(PrivateTx) error) error {
	if ok, err := p.initialize(false); !ok {
		return err
	}
	return p.transaction(fn)
}

func (p *PrivateStore) Atomic(fn func(PrivateTx) error) error {
	if _, err := p.initialize(true); err != nil {
		return err
	}
	return p.transaction(fn)
}

func (p *PrivateStore) transaction(fn func(PrivateTx) error) error {
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(PrivateTx{p, tx}); err != nil {
		return err
	}
	return tx.Commit()
}
func (t PrivateTx) Get(bucket, id string, out any) (int64, error) {
	return t.store.get(t.tx, bucket, id, out)
}
func (t PrivateTx) Put(bucket, id string, rev int64, value any) (int64, error) {
	return t.store.put(t.tx, bucket, id, rev, value)
}

type Record[T any] struct {
	Revision int64
	Value    T
}

// Records opens only the requested collection. Identities and paths stay encrypted.
func Records[T any](p *PrivateStore, bucket string) ([]Record[T], error) {
	if ok, err := p.initialize(false); !ok {
		return nil, err
	}
	rows, err := p.db.Query("SELECT name,revision,body FROM items WHERE bucket=?", bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record[T]
	for rows.Next() {
		var key, data []byte
		var item Record[T]
		if err = rows.Scan(&key, &item.Revision, &data); err != nil {
			return nil, err
		}
		raw, e := p.box.Open(nil, nil, data, associated(bucket, key, item.Revision))
		if e != nil || json.Unmarshal(raw, &item.Value) != nil {
			return nil, ErrVault
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (t PrivateTx) Check(bucket, id string, expected int64) error {
	var actual int64
	err := t.tx.QueryRow("SELECT revision FROM items WHERE bucket=? AND name=?", bucket, recordName(bucket, id)).Scan(&actual)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if actual != expected {
		return ErrStale
	}
	return nil
}
