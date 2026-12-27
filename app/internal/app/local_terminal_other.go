//go:build !windows

package app

import (
	"os"

	"github.com/muesli/cancelreader"
)

func newTerminalReader() (cancelreader.CancelReader, error) {
	return cancelreader.NewReader(os.Stdin)
}

func prepareTerminalOutput(*os.File) (func(), error) {
	return func() {}, nil
}
