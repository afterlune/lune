package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func (m *fileMutation) replace(ctx context.Context, write func(io.Writer) error) error {
	root, relative := m.root, m.name
	tempMode := os.FileMode(0644)
	if m.info != nil {
		tempMode = 0600
	}
	tempName, file, err := createWorkspaceTemp(root, filepath.Dir(relative), tempMode)
	if err != nil {
		return fmt.Errorf("create temporary file for %q: %w", relative, err)
	}
	committed := false
	defer func() {
		if file != nil {
			_ = file.Close()
		}
		if !committed {
			_ = root.Remove(tempName)
		}
	}()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write stopped: %w", err)
	}
	digest := sha256.New()
	if err := write(io.MultiWriter(file, digest)); err != nil {
		return err
	}
	sum := digest.Sum(nil)
	if m.info != nil {
		if m.kind == partialEdit && fileRevision(m.path, m.info, sum) == m.version {
			return fmt.Errorf("edits would not change %q", relative)
		}
		if err := file.Chmod(m.info.Mode().Perm()); err != nil {
			return fmt.Errorf("preserve permissions for %q: %w", relative, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write stopped: %w", err)
	}
	staged, err := file.Stat()
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		file = nil
		return fmt.Errorf("close temporary file for %q: %w", relative, err)
	}
	file = nil
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write stopped: %w", err)
	}
	if err := m.publish(ctx, tempName, staged, sum); err != nil {
		return fmt.Errorf("replace %q: %w", relative, err)
	}
	committed = true
	return nil
}

func createWorkspaceTemp(root *os.Root, directory string, mode os.FileMode) (string, *os.File, error) {
	for attempt := 0; attempt < 8; attempt++ {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", nil, err
		}
		name := filepath.Join(directory, ".lune-tmp-"+hex.EncodeToString(random[:]))
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
		if err == nil {
			return name, file, nil
		}
		if !os.IsExist(err) {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("could not allocate a unique temporary name")
}

func writeContextString(ctx context.Context, destination io.Writer, value string) error {
	const chunkSize = 64 * 1024
	for len(value) > 0 {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("write stopped: %w", err)
		}
		chunk := value
		if len(chunk) > chunkSize {
			chunk = chunk[:chunkSize]
		}
		written, err := io.WriteString(destination, chunk)
		if err != nil {
			return fmt.Errorf("write temporary file: %w", err)
		}
		if written != len(chunk) {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}
