package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestDeviceReceiptCLI(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	save := func(name string, b []byte) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pub, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicPath := save("public.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))
	privatePath := save("private.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}))
	artifact := save("sample", []byte("fixture"))
	if err := run([]string{"stdio", "--device-id", "target", "--device-public-key", publicPath}); err == nil {
		t.Fatal("device attached to stdio")
	}
	if _, err := pairedDevice("target", root, privatePath); err == nil {
		t.Fatal("host accepted private material")
	}
	registration, err := pairedDevice("target", root, publicPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := tool.WithCallIdentity(t.Context(), tool.CallIdentity{SessionID: "s", ExecutionID: "e", InvocationID: "i"})
	var wait *tool.SuspendError
	if !errors.As(registration.Tool.Run(ctx, nil).Err, &wait) {
		t.Fatal("missing wait")
	}
	if err := signObservation([]string{"--private-key", publicPath, "--artifact", artifact}, bytes.NewReader(wait.Metadata), io.Discard); err == nil {
		t.Fatal("signed without private key")
	}
	var receipt bytes.Buffer
	if err := signObservation([]string{"--private-key", privatePath, "--artifact", artifact}, bytes.NewReader(wait.Metadata), &receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := registration.Tool.(tool.DeviceReceiptVerifier).VerifyDeviceReceipt(ctx, wait.WaitID, wait.Metadata, receipt.String()); err != nil {
		t.Fatal(err)
	}
}
