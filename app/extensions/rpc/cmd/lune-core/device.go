package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/afterlune/lune/app/extensions/device"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func readPEM(path, kind string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open device key file")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	defer clear(data)
	block, rest := pem.Decode(data)
	if err != nil || len(data) > 8192 || block == nil || block.Type != kind || len(rest) != 0 {
		return nil, errors.New("expected one Ed25519 PEM key")
	}
	return block.Bytes, nil
}
func pairedDevice(name, workspace, path string) (tool.Registration, error) {
	data, err := readPEM(path, "PUBLIC KEY")
	if err != nil {
		return tool.Registration{}, err
	}
	k, err := x509.ParsePKIXPublicKey(data)
	public, ok := k.(ed25519.PublicKey)
	if err != nil || !ok {
		return tool.Registration{}, errors.New("invalid Ed25519 public key")
	}
	return device.Registration(name, workspace, public)
}

// The request comes from the waiting task. The operator supplies the file
// locally, and the signing key never travels to the execution host.
func signObservation(args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("lune-core device-receipt", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		io.WriteString(flags.Output(), "Read a Lune device request from stdin. Sign the selected file's size and SHA-256 on this device. Return the JSON receipt to the waiting task.\n")
		flags.PrintDefaults()
	}
	secret := flags.String("private-key", "", "local Ed25519 signing key (PKCS#8 PEM)")
	file := flags.String("artifact", "", "operator-selected artifact file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *secret == "" || *file == "" || flags.NArg() != 0 {
		return errors.New("device-receipt needs --private-key and --artifact; supply request JSON on stdin")
	}
	data, err := readPEM(*secret, "PRIVATE KEY")
	if err != nil {
		return err
	}
	defer clear(data)
	k, err := x509.ParsePKCS8PrivateKey(data)
	key, ok := k.(ed25519.PrivateKey)
	if err != nil || !ok {
		return errors.New("invalid Ed25519 private key")
	}
	defer clear(key)
	home, err := workspacefs.UserDataDir()
	if err != nil {
		return err
	}
	raw, err := device.Observe(input, *file, filepath.Join(home, "device-receipts"), key)
	if err != nil {
		return err
	}
	_, err = output.Write(append(raw, '\n'))
	return err
}
