package settings

import (
	"encoding/hex"
	"errors"
	"os"
	"runtime"

	"github.com/go-keyring/keyring"
)

func (s *Store) openModelCredentialDirectory() (*os.Root, error) {
	if runtime.GOOS == "windows" {
		return nil, ErrModelAccountStorageUnavailable
	}
	info, err := os.Lstat(s.modelAccountDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("model credential directory must be a real directory with permissions 0700")
	}
	root, err := os.OpenRoot(s.modelAccountDir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm() != 0700 {
		_ = root.Close()
		return nil, errors.New("model credential directory changed while opening it")
	}
	return root, nil
}

func credentialFilename(ref string) (string, error) {
	if len(ref) != 32 {
		return "", errors.New("invalid model credential reference")
	}
	if _, err := hex.DecodeString(ref); err != nil {
		return "", errors.New("invalid model credential reference")
	}
	return ref + ".json", nil
}

func (s *Store) readModelCredentialFile(ref string) ([]byte, error) {
	name, err := credentialFilename(ref)
	if err != nil {
		return nil, err
	}
	root, err := s.openModelCredentialDirectory()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("model credential file must be a regular file with permissions 0600")
	}
	return root.ReadFile(name)
}

// Write an immutable owner-only file before SQLite atomically publishes its
// reference. During refresh the old file remains readable until the commit.
func (s *Store) writeModelCredentialFile(ref string, credential []byte) error {
	if runtime.GOOS == "windows" {
		return ErrModelAccountStorageUnavailable
	}
	name, err := credentialFilename(ref)
	if err != nil {
		return err
	}
	if err := os.Mkdir(s.modelAccountDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	root, err := s.openModelCredentialDirectory()
	if err != nil {
		return err
	}
	defer root.Close()

	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = file.Write(credential); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		_ = root.Remove(name)
		return err
	}
	if runtime.GOOS == "linux" {
		dir, err := root.Open(".")
		if err == nil {
			err = errors.Join(dir.Sync(), dir.Close())
		}
		if err != nil {
			_ = root.Remove(name)
			return err
		}
	}
	return nil
}

func (s *Store) removeModelCredential(encoding, ref string) {
	switch encoding {
	case "keyring":
		_ = keyring.Delete(modelAccountKeyringService, ref)
	case "file":
		name, err := credentialFilename(ref)
		if err != nil {
			return
		}
		root, err := s.openModelCredentialDirectory()
		if err != nil {
			return
		}
		defer root.Close()
		_ = root.Remove(name)
	}
}
