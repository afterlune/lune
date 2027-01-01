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

	_ "modernc.org/sqlite"
)

// PrivateStore keeps desktop recovery data separate from conversation history.
// Values are encrypted before they reach SQLite, including its journal.
type PrivateStore struct {
	db  *sql.DB
	box cipher.AEAD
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
	ready := false
	defer func() {
		if !ready {
			db.Close()
		}
	}()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS protection (id INTEGER PRIMARY KEY CHECK(id=1), envelope BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS items (bucket TEXT NOT NULL, name BLOB NOT NULL, revision INTEGER NOT NULL, body BLOB NOT NULL, PRIMARY KEY(bucket,name)) WITHOUT ROWID`); err != nil {
		return nil, err
	}
	var env, key []byte
	err = tx.QueryRow("SELECT envelope FROM protection WHERE id=1").Scan(&env)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if tx.QueryRow("SELECT EXISTS(SELECT 1 FROM items)").Scan(&exists) != nil || exists {
			return nil, ErrVault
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
		return nil, ErrVault
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, ErrVault
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, ErrVault
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	ready = true
	return &PrivateStore{db, box}, nil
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
	key := recordName(bucket, id)
	var rev int64
	var data []byte
	err := p.db.QueryRow("SELECT revision,body FROM items WHERE bucket=? AND name=?", bucket, key).Scan(&rev, &data)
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
	key := recordName(bucket, id)
	var res sql.Result
	var err error
	next := rev + 1
	if value == nil {
		if rev == 0 {
			return 0, nil
		}
		res, err = p.db.Exec("DELETE FROM items WHERE bucket=? AND name=? AND revision=?", bucket, key, rev)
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
			res, err = p.db.Exec("INSERT OR IGNORE INTO items VALUES(?,?,?,?)", bucket, key, next, data)
		} else {
			res, err = p.db.Exec("UPDATE items SET revision=?,body=? WHERE bucket=? AND name=? AND revision=?", next, data, bucket, key, rev)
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
