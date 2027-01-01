//go:build !windows

package app

import "io"

func prepareTUIInput(in io.Reader, _ io.Writer) (io.Reader, func(), error) { return in, func() {}, nil }
