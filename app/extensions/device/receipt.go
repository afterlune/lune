package device

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/internal/host/tool"
)

// Observe signs one operator-selected local file on the target device.
// An exclusive record precedes the read. After a crash an incomplete record
// requires manual review, never another read of a possibly different file.
func Observe(input io.Reader, artifactPath, state string, key ed25519.PrivateKey) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize || !filepath.IsAbs(state) {
		return nil, errors.New("invalid device key or state directory")
	}
	public := key.Public().(ed25519.PublicKey)
	data, err := io.ReadAll(io.LimitReader(input, tool.OutputMaxBytes/2+1))
	if err != nil || len(data) > tool.OutputMaxBytes/2 {
		return nil, errors.New("missing or oversized device request")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	var req request
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || req.Operation != ToolName || req.KeyID != fingerprint(public) || !deviceName.MatchString(req.Device) || req.Nonce == "" || req.Workspace == "" || req.Session == "" || req.Execution == "" || req.Invocation == "" {
		return nil, errors.New("invalid device request or incorrect signing key")
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		return nil, err
	}
	id, _ := json.Marshal([]string{req.KeyID, req.Workspace, req.Session, req.Execution, req.Invocation})
	path := filepath.Join(state, fmt.Sprintf("%x.json", sha256.Sum256(id)))
	lock, err := filelock.AcquireFileLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if st, err := os.Lstat(path); !os.IsNotExist(err) {
		if err == nil && st.Mode().IsRegular() && st.Size() <= tool.OutputMaxBytes {
			old, err := os.ReadFile(path)
			if err == nil {
				if _, err := verify(public, req, old); err == nil {
					return old, nil
				}
			}
		}
		return nil, errors.New("prior observation is incomplete or inconsistent; check the device before continuing")
	}
	info, err := os.Lstat(artifactPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("select a regular artifact file")
	}
	file, err := os.Open(artifactPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !os.SameFile(info, before) || !before.Mode().IsRegular() {
		return nil, errors.New("select a regular artifact file")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err = f.Sync(); err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		dir, err := os.Open(state)
		if err != nil {
			return nil, err
		}
		if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
			return nil, err
		}
	}
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || after.Size() != n || before.Size() != n || !before.ModTime().Equal(after.ModTime()) {
		return nil, errors.New("artifact changed during observation")
	}
	o := observation{Request: req, SHA256: fmt.Sprintf("%x", h.Sum(nil)), Bytes: n}
	message, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(receipt{Observation: o, Signature: ed25519.Sign(key, message)})
	if err != nil || len(raw) > tool.OutputMaxBytes {
		return nil, errors.New("cannot encode device receipt")
	}
	if _, err = f.Write(raw); err != nil {
		return nil, err
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	return raw, nil
}
